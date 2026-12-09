package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Command struct {
	Dir  string   `json:"dir"`
	Env  []string `json:"env"`
	Args []string `json:"args"`
}

func Quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
func (c Command) String() string {
	a := []string{"cd", Quote(c.Dir), "&&", "env", "-i"}
	for _, v := range c.Env {
		a = append(a, Quote(v))
	}
	for _, v := range c.Args {
		a = append(a, Quote(v))
	}
	return strings.Join(a, " ")
}

type Output struct {
	Stdout, Stderr []byte
	History        []Attempt
	Attempts       int
	Duration       time.Duration
	Cost           float64
}
type Attempt struct{ Stdout, Stderr []byte }
type Execute func(context.Context, Command) (Output, error)

func OSExecute(ctx context.Context, c Command) (Output, error) {
	if len(c.Args) == 0 {
		return Output{}, fmt.Errorf("empty command")
	}
	cmd := exec.CommandContext(ctx, c.Args[0], c.Args[1:]...)
	cmd.Dir = c.Dir
	cmd.Env = c.Env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return Output{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, err
}

// Pool is shared by answer agents and judges. Reservation of the full per-run
// ceiling prevents concurrent sessions from overspending the total budget.
type Pool struct {
	slots               chan struct{}
	mu                  sync.Mutex
	spent, reserved     float64
	MaxPerRun, MaxTotal float64
	Retries             int
	Backoff             time.Duration
	Execute             Execute
	Sleep               func(context.Context, time.Duration) error
}

func NewPool(concurrency int, perRun, total float64) (*Pool, error) {
	if concurrency < 1 || concurrency > 3 || perRun <= 0 || total < perRun || math.IsNaN(perRun) || math.IsNaN(total) || math.IsInf(perRun, 0) || math.IsInf(total, 0) {
		return nil, fmt.Errorf("require concurrency 1..3 and 0 < per-run budget <= total budget")
	}
	return &Pool{slots: make(chan struct{}, concurrency), MaxPerRun: perRun, MaxTotal: total, Retries: 3, Backoff: time.Second, Execute: OSExecute, Sleep: func(ctx context.Context, d time.Duration) error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}}, nil
}
func rateLimited(o Output) bool {
	// A successful answer may discuss rate limits; never retry its prose.
	s := string(o.Stderr)
	for _, line := range bytes.Split(o.Stdout, []byte("\n")) {
		var event struct {
			Type    string          `json:"type"`
			IsError bool            `json:"is_error"`
			Subtype string          `json:"subtype"`
			Error   json.RawMessage `json:"error"`
			Errors  []string        `json:"errors"`
			Result  string          `json:"result"`
		}
		if json.Unmarshal(line, &event) == nil && (event.IsError || event.Type == "error" || strings.HasPrefix(event.Subtype, "error")) {
			s += string(event.Error) + strings.Join(event.Errors, " ") + event.Result
		}
	}
	s = strings.ToLower(s)
	return strings.Contains(s, "rate_limit_error") || strings.Contains(s, "rate limit") || strings.Contains(s, "rate_limit_exceeded") || strings.Contains(s, "too many requests") || strings.Contains(s, "http 429")
}
func outputCost(b []byte) (float64, bool) {
	var v struct {
		Cost *float64 `json:"total_cost_usd"`
	}
	if json.Unmarshal(b, &v) == nil {
		if v.Cost != nil {
			return *v.Cost, true
		}
		return 0, false
	}
	var cost float64
	known := false
	for _, line := range bytes.Split(b, []byte("\n")) {
		v.Cost = nil
		if json.Unmarshal(line, &v) == nil && v.Cost != nil {
			cost += *v.Cost
			known = true
		}
	}
	return cost, known
}
func withBudget(c Command, budget float64) Command {
	c.Args = append([]string(nil), c.Args...)
	for i, a := range c.Args {
		if a == "--max-budget-usd" && i+1 < len(c.Args) {
			c.Args[i+1] = strconv.FormatFloat(budget, 'f', 6, 64)
			return c
		}
	}
	c.Args = append(c.Args, "--max-budget-usd", strconv.FormatFloat(budget, 'f', 6, 64))
	return c
}
func (p *Pool) Run(ctx context.Context, c Command) (out Output, err error) {
	select {
	case p.slots <- struct{}{}:
	case <-ctx.Done():
		return out, ctx.Err()
	}
	defer func() { <-p.slots }()
	if err := ctx.Err(); err != nil {
		return out, err
	}
	p.mu.Lock()
	if p.spent+p.reserved+p.MaxPerRun > p.MaxTotal+1e-9 {
		p.mu.Unlock()
		return out, fmt.Errorf("total budget exhausted (including in-flight reservations)")
	}
	p.reserved += p.MaxPerRun
	p.mu.Unlock()
	start := time.Now()
	cost := 0.0
	var history []Attempt
	defer func() {
		out.History = history
		out.Duration = time.Since(start)
		out.Cost = cost
		p.mu.Lock()
		p.reserved -= p.MaxPerRun
		p.spent += cost
		p.mu.Unlock()
	}()
	for attempt := 0; attempt <= p.Retries; attempt++ {
		out, err = p.Execute(ctx, withBudget(c, p.MaxPerRun-cost))
		out.Attempts = attempt + 1
		attemptCost, known := outputCost(out.Stdout)
		// A rate-limit rejection before any output incurs no observed usage.
		// For other missing cost records, reserve the remaining ceiling rather
		// than treating an interrupted, possibly paid session as free.
		if !known && !(rateLimited(out) && len(bytes.TrimSpace(out.Stdout)) == 0) {
			cost = p.MaxPerRun
			return out, fmt.Errorf("session omitted cost; charged remaining per-run ceiling")
		}
		if attemptCost < 0 || math.IsNaN(attemptCost) || math.IsInf(attemptCost, 0) {
			cost = p.MaxPerRun
			return out, fmt.Errorf("invalid session cost")
		}
		cost += attemptCost
		if cost >= p.MaxPerRun {
			return out, fmt.Errorf("per-run budget reached")
		}
		if !rateLimited(out) || attempt == p.Retries {
			if rateLimited(out) && err == nil {
				err = fmt.Errorf("rate limit retries exhausted")
			}
			return out, err
		}
		if e := p.Sleep(ctx, p.Backoff*time.Duration(1<<attempt)); e != nil {
			return out, e
		}
		history = append(history, Attempt{out.Stdout, out.Stderr})
	}
	return out, err
}
func (p *Pool) Spent() float64      { p.mu.Lock(); defer p.mu.Unlock(); return p.spent }
func (p *Pool) Charge(cost float64) { p.mu.Lock(); defer p.mu.Unlock(); p.spent += cost }
