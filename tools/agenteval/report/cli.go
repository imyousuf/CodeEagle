package report

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/imyousuf/CodeEagle/tools/agenteval/agent"
	"github.com/imyousuf/CodeEagle/tools/agenteval/grade"
)

// CLI owns agent/grade and report --agent, leaving retrieval reporting intact.
func CLI(ctx context.Context, command string, args []string, w io.Writer) error {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(w)
	o := agent.Flags(fs)
	binary := fs.String("binary", "", "prepared CodeEagle binary")
	replay := fs.String("replay", "", "reparse and re-grade an existing run without answer-agent calls")
	calibrate := fs.String("calibrate", "", "JSONL hand scores: qid, arm, rep, items (numbers)")
	graded := fs.String("graded", "", "existing graded.jsonl for calibration/reporting")
	fs.Bool("agent", false, "agent report rather than retrieval report")
	if e := fs.Parse(args); e != nil {
		return e
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	if *calibrate != "" {
		if *graded == "" {
			return fmt.Errorf("--calibrate requires --graded")
		}
		rows, e := readJSONL[grade.Result](*graded)
		if e != nil {
			return e
		}
		hand, e := readJSONL[grade.HandScore](*calibrate)
		if e != nil {
			return e
		}
		c, e := grade.Calibrate(rows, hand)
		if e != nil {
			return e
		}
		return json.NewEncoder(w).Encode(c)
	}
	if command == "report" {
		if *graded == "" || o.Out == "" {
			return fmt.Errorf("report --agent requires --graded and --out")
		}
		rows, e := readJSONL[grade.Result](*graded)
		if e != nil {
			return e
		}
		r, e := Build(rows, 10000, 20261208)
		if e != nil {
			return e
		}
		if e = os.MkdirAll(o.Out, 0700); e != nil {
			return e
		}
		return Write(o.Out, r)
	}
	if command == "grade" && *replay == "" {
		*replay = o.Out
	}
	if *replay != "" {
		m, rows, e := agent.Replay(*replay)
		if e != nil {
			return e
		}
		pool, e := agent.NewPool(m.Config.Concurrency, m.Config.MaxPerRun, m.Config.MaxTotal)
		if e != nil {
			return e
		}
		pool.Retries = m.Config.Retries
		// Regrading counts the original agents and earlier judges against the same
		// run ceiling, so replay cannot silently bypass max_usd_total.
		prior := 0.0
		for _, r := range rows {
			prior += r.Cost
		}
		paths, e := filepath.Glob(filepath.Join(*replay, "grades", "*", "graded.jsonl"))
		if e != nil {
			return e
		}
		for _, p := range paths {
			old, e := readJSONL[grade.Result](p)
			if e != nil {
				return e
			}
			for _, r := range old {
				prior += r.JudgeCost
			}
		}
		pool.Charge(prior)
		return judgeAll(ctx, m, rows, *replay, o.Claude, o.AuthHome, o.Dry, pool, w)
	}
	if command != "agent" {
		return fmt.Errorf("grade requires --replay RUN or --out RUN")
	}
	m, e := agent.Plan(*o)
	if e != nil {
		return e
	}
	if o.Dry {
		for _, j := range m.Jobs {
			fmt.Fprintf(w, "# %s %s rep=%d\n%s\n", j.QID, j.Arm, j.Rep, j.Command.String())
		}
		return nil
	}
	// Validate rubrics before any subscription-backed session starts.
	for _, q := range m.Questions {
		if len(q.Gold.Rubric) < 3 || len(q.Gold.Rubric) > 6 {
			return fmt.Errorf("%s needs 3..6 rubric items before live evaluation", q.ID)
		}
	}
	pool, e := agent.NewPool(m.Config.Concurrency, m.Config.MaxPerRun, m.Config.MaxTotal)
	if e != nil {
		return e
	}
	pool.Retries = m.Config.Retries
	rows, runErr := agent.Run(ctx, m, *binary, pool)
	if len(rows) == 0 {
		return runErr
	}
	stored, e := agent.ReadManifest(m.Options.Out)
	if e != nil {
		return e
	}
	judgeErr := judgeAll(ctx, stored, rows, m.Options.Out, o.Claude, o.AuthHome, false, pool, w)
	if runErr != nil {
		return runErr
	}
	return judgeErr
}
func readJSONL[T any](path string) ([]T, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 4096), 32<<20)
	var rows []T
	for s.Scan() {
		if strings.TrimSpace(s.Text()) == "" {
			continue
		}
		var r T
		if e := json.Unmarshal(s.Bytes(), &r); e != nil {
			return nil, e
		}
		rows = append(rows, r)
	}
	return rows, s.Err()
}
func judgeAll(ctx context.Context, m agent.Manifest, rows []agent.Record, dir, bin, auth string, dry bool, pool *agent.Pool, w io.Writer) error {
	qs := map[string]agent.Question{}
	for _, q := range m.Questions {
		qs[q.ID] = q
	}
	if dry {
		for _, r := range rows {
			p, e := grade.Prompt(m.Prompts["judge"], qs[r.QID], r)
			if e != nil {
				return e
			}
			c := grade.JudgeCommand(bin, filepath.Join(dir, "judge-home-preview", r.QID, r.Arm, fmt.Sprint(r.Rep)), r.Repo, p)
			c.Args = append(c.Args, "--max-budget-usd", fmt.Sprintf("%.6f", pool.MaxPerRun))
			fmt.Fprintln(w, c.String())
		}
		return nil
	}
	resolved, e := exec.LookPath(bin)
	if e != nil {
		return e
	}
	resolved, e = filepath.Abs(resolved)
	if e != nil {
		return e
	}
	if e = agent.CheckVersion(ctx, resolved, m.Config.Version); e != nil {
		return e
	}
	if auth == "" {
		auth, e = os.UserHomeDir()
		if e != nil {
			return e
		}
	}
	auth, e = filepath.Abs(auth)
	if e != nil {
		return e
	}
	// Refuse to judge source drift when re-playing stored episodes.
	for repo, head := range m.RepoHeads {
		cmd := exec.CommandContext(ctx, "git", "rev-parse", "HEAD")
		cmd.Dir = repo
		b, e := cmd.Output()
		if e != nil {
			return e
		}
		if strings.TrimSpace(string(b)) != head {
			return fmt.Errorf("replay repository HEAD changed: %s", repo)
		}
	}
	if e = os.MkdirAll(filepath.Join(dir, "grades"), 0700); e != nil {
		return e
	}
	gradeDir, e := os.MkdirTemp(filepath.Join(dir, "grades"), time.Now().UTC().Format("20060102T150405")+"-")
	if e != nil {
		return e
	}
	results := make([]grade.Result, len(rows))
	queue := make(chan int)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	for i := 0; i < m.Config.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range queue {
				r := rows[idx]
				home := filepath.Join(gradeDir, "homes", r.QID, r.Arm, fmt.Sprint(r.Rep))
				e := agent.InitHome(home, auth)
				result := grade.Result{Record: r}
				if e == nil {
					session, cancel := context.WithTimeout(ctx, m.Options.Timeout)
					result, e = grade.Score(session, qs[r.QID], r, m.Prompts["judge"], resolved, home, filepath.Join(gradeDir, fmt.Sprintf("%s-%s-%d.json", r.QID, r.Arm, r.Rep)), pool)
					cancel()
				}
				if e != nil {
					result.Error = e.Error()
					mu.Lock()
					if first == nil {
						first = e
					}
					mu.Unlock()
				}
				results[idx] = result
			}
		}()
	}
	for i := range rows {
		queue <- i
	}
	close(queue)
	wg.Wait()
	f, e := os.OpenFile(filepath.Join(gradeDir, "graded.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	enc := json.NewEncoder(f)
	for _, r := range results {
		if e = enc.Encode(r); e != nil {
			f.Close()
			return e
		}
	}
	if e = f.Close(); e != nil {
		return e
	}
	report, e := Build(results, 10000, m.Config.Seed)
	if e != nil {
		return e
	}
	if e = Write(gradeDir, report); e != nil {
		return e
	}
	if e = agent.WriteJSON(filepath.Join(gradeDir, "judge-manifest.json"), map[string]any{"model": "opus", "cc_version": m.Config.Version, "prompt_sha256": m.PromptHashes["judge"], "agent_manifest": filepath.Join(dir, "agent-manifest.json"), "spent_usd": pool.Spent()}); e != nil {
		return e
	}
	fmt.Fprintln(w, filepath.Join(gradeDir, "report.md"))
	return first
}
