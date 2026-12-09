package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConcurrencyLimit(t *testing.T) {
	if _, e := NewPool(4, 1, 10); e == nil {
		t.Fatal("accepted four sessions")
	}
	p, _ := NewPool(3, 1, 30)
	var active, peak atomic.Int32
	entered := make(chan struct{}, 12)
	release := make(chan struct{})
	p.Execute = func(ctx context.Context, c Command) (Output, error) {
		n := active.Add(1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		entered <- struct{}{}
		<-release
		active.Add(-1)
		return Output{Stdout: []byte(`{"total_cost_usd":0.1}`)}, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, e := p.Run(context.Background(), Command{Args: []string{"claude"}}); e != nil {
				t.Error(e)
			}
		}()
	}
	for i := 0; i < 3; i++ {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("workers did not start")
		}
	}
	select {
	case <-entered:
		t.Fatal("fourth session started")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	if peak.Load() != 3 {
		t.Fatal(peak.Load())
	}
	if p.Spent() < 1.19 || p.Spent() > 1.21 {
		t.Fatal(p.Spent())
	}
}
func TestRateBackoffAndPerRunBudget(t *testing.T) {
	p, _ := NewPool(1, 1, 10)
	var delays []time.Duration
	calls := 0
	p.Sleep = func(ctx context.Context, d time.Duration) error { delays = append(delays, d); return nil }
	p.Execute = func(ctx context.Context, c Command) (Output, error) {
		calls++
		if calls == 1 {
			return Output{Stdout: []byte(`{"total_cost_usd":0.25}`), Stderr: []byte("rate_limit_error")}, fmt.Errorf("429")
		}
		if calls == 2 {
			return Output{Stderr: []byte("HTTP 429")}, nil
		}
		if !strings.Contains(c.String(), "0.750000") {
			t.Error(c.String())
		}
		return Output{Stdout: []byte(`{"total_cost_usd":0.25}`)}, nil
	}
	out, e := p.Run(context.Background(), Command{Args: []string{"claude"}})
	if e != nil || out.Attempts != 3 || out.Cost != .5 || len(delays) != 2 || delays[0] != time.Second || delays[1] != 2*time.Second {
		t.Fatalf("%+v %v %v", out, e, delays)
	}
	p.Execute = func(context.Context, Command) (Output, error) {
		return Output{Stdout: []byte(`{"total_cost_usd":1}`)}, nil
	}
	if _, e = p.Run(context.Background(), Command{Args: []string{"claude"}}); e == nil {
		t.Fatal("ignored per-run budget")
	}
}
func TestBudgetReservationAndCancellation(t *testing.T) {
	p, _ := NewPool(3, 1, 1)
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	p.Execute = func(context.Context, Command) (Output, error) {
		close(entered)
		<-release
		return Output{Stdout: []byte(`{"total_cost_usd":0.2}`)}, nil
	}
	go func() { _, e := p.Run(context.Background(), Command{Args: []string{"claude"}}); done <- e }()
	<-entered
	if _, e := p.Run(context.Background(), Command{Args: []string{"claude"}}); e == nil {
		t.Fatal("did not reserve concurrent cost")
	}
	close(release)
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p, _ = NewPool(1, 1, 3)
	p.slots <- struct{}{}
	if _, e := p.Run(ctx, Command{}); e != context.Canceled {
		t.Fatal(e)
	}
}
func TestRateLimitRetryBound(t *testing.T) {
	p, _ := NewPool(1, 1, 3)
	p.Retries = 2
	p.Sleep = func(context.Context, time.Duration) error { return nil }
	p.Execute = func(context.Context, Command) (Output, error) {
		return Output{Stderr: []byte("too many requests")}, nil
	}
	out, e := p.Run(context.Background(), Command{Args: []string{"claude"}})
	if e == nil || out.Attempts != 3 {
		t.Fatalf("%+v %v", out, e)
	}
}

func TestSuccessfulAnswerAboutRateLimitsIsNotRetried(t *testing.T) {
	p, _ := NewPool(1, 1, 3)
	calls := 0
	p.Execute = func(context.Context, Command) (Output, error) {
		calls++
		return Output{Stdout: []byte(`{"type":"result","is_error":false,"result":"This handler enforces a rate limit.","total_cost_usd":0.1}`)}, nil
	}
	if _, e := p.Run(context.Background(), Command{Args: []string{"claude"}}); e != nil || calls != 1 {
		t.Fatal(calls, e)
	}
}
func TestMissingCostIsNotFree(t *testing.T) {
	p, _ := NewPool(1, 1, 3)
	p.Execute = func(context.Context, Command) (Output, error) {
		return Output{Stdout: []byte(`{"type":"assistant"}`)}, fmt.Errorf("interrupted")
	}
	if _, e := p.Run(context.Background(), Command{Args: []string{"claude"}}); e == nil || p.Spent() != 1 {
		t.Fatal(p.Spent(), e)
	}
}
