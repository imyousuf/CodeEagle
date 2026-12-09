package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const Allow = "Read,Grep,Glob,Bash(grep:*),Bash(git grep:*),Bash(rg:*),Bash(find:*),Bash(ls:*),Bash(sed -n:*),Bash(head:*),Bash(tail:*),Bash(wc:*),Bash(cat:*),Bash(git show:*),Bash(git log:*)"
const TaskSuffix = "\nAnswer about the repository in the current directory. Cite path:line for each claim. End with FILES: and SYMBOLS: lists."

type Options struct {
	Repo, Set, Out, Config, Prompts, MCP, Claude, AuthHome, Prepared, CECommit, Worktrees, ColdReset string
	Arms                                                                                             string
	Reps                                                                                             int
	Dry                                                                                              bool
	Timeout                                                                                          time.Duration
}

func Flags(fs *flag.FlagSet) *Options {
	o := &Options{}
	fs.StringVar(&o.Repo, "repo", ".", "evaluated repository copy")
	fs.StringVar(&o.Set, "set", "eval/questions/ce-smoke.jsonl", "question JSONL; external sets supported")
	fs.StringVar(&o.Out, "out", "", "new run directory (required for live runs; use external scratch for private data)")
	fs.StringVar(&o.Config, "eval-config", "eval/config.yaml", "harness config")
	fs.StringVar(&o.Prompts, "prompts", "eval/prompts", "prompt directory")
	fs.StringVar(&o.MCP, "mcp-template", "eval/mcp-codeeagle.json", "MCP template")
	fs.StringVar(&o.Claude, "claude", "claude", "Claude Code executable")
	fs.StringVar(&o.AuthHome, "auth-home", "", "subscription login HOME; only credential file is linked")
	fs.StringVar(&o.Prepared, "prepared", "", "prepare manifest.json for the isolated CodeEagle index")
	fs.StringVar(&o.CECommit, "ce-commit", "", "commit used to build the CodeEagle binary")
	fs.StringVar(&o.Worktrees, "worktrees", "", "JSON file mapping question branch to repository copy")
	fs.StringVar(&o.ColdReset, "cold-reset", "", "executable that stops only the eval daemon before each cold session (forces serial execution)")
	fs.StringVar(&o.Arms, "arms", "A,B-cli", "comma-separated A,B-cli,B-mcp")
	fs.IntVar(&o.Reps, "reps", 3, "repetitions per question and arm (dev: 2)")
	fs.BoolVar(&o.Dry, "dry-run", false, "print exact session commands without running or writing")
	fs.DurationVar(&o.Timeout, "timeout", 15*time.Minute, "per-session timeout")
	return o
}

type Prepared struct {
	Repo       string          `json:"repo"`
	HEAD       string          `json:"head"`
	BinarySHA  string          `json:"binary_sha256"`
	Home       string          `json:"home"`
	Config     string          `json:"config"`
	Generation json.RawMessage `json:"index_generation"`
}
type Job struct {
	QID     string  `json:"qid"`
	Arm     string  `json:"arm"`
	Rep     int     `json:"rep"`
	Raw     string  `json:"raw"`
	Command Command `json:"command"`
}
type Manifest struct {
	RunID        string            `json:"run_id"`
	Created      time.Time         `json:"created"`
	Config       Config            `json:"config"`
	Options      Options           `json:"options"`
	Prepared     Prepared          `json:"prepared"`
	Binary       string            `json:"binary"`
	BinarySHA    string            `json:"binary_sha256"`
	CECommit     string            `json:"ce_commit"`
	CCVersion    string            `json:"cc_version"`
	Questions    []Question        `json:"questions"`
	QuestionSHA  string            `json:"question_sha256"`
	PromptHashes map[string]string `json:"prompt_sha256"`
	Prompts      map[string]string `json:"prompts"`
	RepoHeads    map[string]string `json:"repo_heads"`
	Jobs         []Job             `json:"jobs"`
	CacheMode    string            `json:"cache_mode"`
	DaemonMode   string            `json:"daemon_mode,omitempty"`
	DaemonSocket string            `json:"daemon_socket,omitempty"`
}

func Hash(b []byte) string { x := sha256.Sum256(b); return hex.EncodeToString(x[:]) }
func absolute(p string) string {
	if p == "" {
		return ""
	}
	a, _ := filepath.Abs(p)
	return a
}
func AgentCommand(o Options, c Config, q Question, arm, home, repo, wrapper, mcp string) Command {
	path := "/usr/bin:/bin"
	if arm == "B-cli" {
		path = filepath.Dir(wrapper) + ":" + path
	}
	allow := Allow
	tools := "Bash,Read,Grep,Glob"
	if arm == "B-cli" {
		allow += ",Bash(codeeagle:*)"
	}
	if arm == "B-mcp" {
		allow += ",mcp__codeeagle__*"
	} else {
		mcp = `{"mcpServers":{}}`
	}
	return Command{Dir: repo, Env: []string{"HOME=" + home, "PATH=" + path, "LANG=C.UTF-8"}, Args: []string{o.Claude, "-p", q.Question + TaskSuffix, "--safe-mode", "--model", c.Model, "--effort", c.Effort, "--output-format", "stream-json", "--verbose", "--no-session-persistence", "--strict-mcp-config", "--mcp-config", mcp, "--tools", tools, "--allowedTools", allow, "--append-system-prompt-file", filepath.Join(o.Prompts, "arm-"+arm+".md"), "--max-budget-usd", fmt.Sprintf("%.6f", c.MaxPerRun)}}
}

// Plan has no subprocesses or writes, so it can run without Claude or an index.
func Plan(o Options) (Manifest, error) {
	var m Manifest
	if o.Reps < 1 || o.Reps > 100 || o.Timeout <= 0 {
		return m, fmt.Errorf("invalid repetitions or timeout")
	}
	if o.Out == "" {
		if !o.Dry {
			return m, fmt.Errorf("live runs require --out")
		}
		o.Out = filepath.Join(os.TempDir(), "agenteval-preview")
	}
	o.Repo = absolute(o.Repo)
	o.Out = absolute(o.Out)
	o.Prompts = absolute(o.Prompts)
	o.Set = absolute(o.Set)
	o.Config = absolute(o.Config)
	o.MCP = absolute(o.MCP)
	if bin, err := exec.LookPath(o.Claude); err == nil {
		o.Claude = absolute(bin)
	}
	c, err := LoadConfig(o.Config)
	if err != nil {
		return m, err
	}
	if o.ColdReset != "" {
		o.ColdReset = absolute(o.ColdReset)
		c.Concurrency = 1
	}
	qs, err := LoadQuestions(o.Set)
	if err != nil {
		return m, err
	}
	data, err := os.ReadFile(o.Set)
	if err != nil {
		return m, err
	}
	m = Manifest{RunID: filepath.Base(o.Out), Created: time.Now().UTC(), Config: c, Options: o, Questions: qs, QuestionSHA: Hash(data), PromptHashes: map[string]string{}, Prompts: map[string]string{}, RepoHeads: map[string]string{}, CECommit: o.CECommit, CCVersion: c.Version, CacheMode: "warm"}
	if o.ColdReset != "" {
		m.CacheMode = "cold-daemon"
	}
	arms := strings.Split(o.Arms, ",")
	seen := map[string]bool{}
	for _, arm := range arms {
		if arm != "A" && arm != "B-cli" && arm != "B-mcp" || seen[arm] {
			return m, fmt.Errorf("invalid or repeated arm %q", arm)
		}
		seen[arm] = true
	}
	for _, name := range append([]string{"judge"}, armPromptNames(arms)...) {
		b, err := os.ReadFile(filepath.Join(o.Prompts, name+".md"))
		if err != nil {
			return m, err
		}
		m.Prompts[name] = string(b)
		m.PromptHashes[name] = Hash(b)
	}
	template, err := os.ReadFile(o.MCP)
	if err != nil {
		return m, err
	}
	m.Prompts["mcp-template"] = string(template)
	m.PromptHashes["mcp-template"] = Hash(template)
	worktrees := map[string]string{}
	if o.Worktrees != "" {
		b, e := os.ReadFile(o.Worktrees)
		if e != nil {
			return m, e
		}
		if e = json.Unmarshal(b, &worktrees); e != nil {
			return m, e
		}
	}
	rng := rand.New(rand.NewSource(c.Seed))
	order := rng.Perm(len(qs))
	for rep := 1; rep <= o.Reps; rep++ {
		for _, idx := range order {
			q := qs[idx]
			repo := o.Repo
			if q.Branch != "" {
				p, ok := worktrees[q.Branch]
				if !ok {
					return m, fmt.Errorf("question %s requires --worktrees entry for %s", q.ID, q.Branch)
				}
				repo = absolute(p)
			}
			for offset := range arms {
				arm := arms[(offset+idx+rep-1)%len(arms)]
				rel := filepath.Join(q.ID, arm, fmt.Sprintf("%d.jsonl", rep))
				home := filepath.Join(o.Out, "homes", q.ID, arm, fmt.Sprint(rep))
				wrapper := filepath.Join(o.Out, "bin", "codeeagle")
				quotedWrapper := QuoteJSON(wrapper)
				mcp := strings.ReplaceAll(string(template), "${CODEEAGLE_WRAPPER}", quotedWrapper[1:len(quotedWrapper)-1])
				var v any
				if err := json.Unmarshal([]byte(mcp), &v); err != nil {
					return m, fmt.Errorf("MCP template: %w", err)
				}
				commandOptions := o
				commandOptions.Prompts = filepath.Join(o.Out, "prompts")
				m.Jobs = append(m.Jobs, Job{q.ID, arm, rep, rel, AgentCommand(commandOptions, c, q, arm, home, repo, wrapper, mcp)})
			}
		}
	}
	return m, nil
}
func QuoteJSON(s string) string { b, _ := json.Marshal(s); return string(b) }
func armPromptNames(arms []string) []string {
	var a []string
	for _, s := range arms {
		a = append(a, "arm-"+s)
	}
	return a
}
func WriteJSON(path string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	return os.WriteFile(path, b, 0600)
}
func ReadManifest(dir string) (Manifest, error) {
	var m Manifest
	b, e := os.ReadFile(filepath.Join(dir, "agent-manifest.json"))
	if e == nil {
		e = json.Unmarshal(b, &m)
	}
	return m, e
}

// InitHome shares only the subscription credential, never settings, plugins,
// hooks, user CLAUDE.md, memory, or API-key environment variables.
func InitHome(home, authHome string) error {
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0700); err != nil {
		return err
	}
	source := filepath.Join(authHome, ".claude", ".credentials.json")
	if _, err := os.Stat(source); err != nil {
		return fmt.Errorf("subscription credential unavailable; use --auth-home with a logged-in Claude HOME: %w", err)
	}
	if err := os.Symlink(source, filepath.Join(home, ".claude", ".credentials.json")); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"hasCompletedOnboarding":true}`), 0600)
}
func CheckVersion(ctx context.Context, bin, expected string) error {
	b, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return err
	}
	if fields := strings.Fields(string(b)); len(fields) == 0 || fields[0] != expected {
		return fmt.Errorf("Claude version %q; require %s", strings.TrimSpace(string(b)), expected)
	}
	return nil
}

// Run executes a planned experiment; live runs require the prepared index's
// manifest and an explicit binary supplied by the CLI. No repository
// preparation or source mutations occur here.
func Run(ctx context.Context, m Manifest, binary string, pool *Pool) ([]Record, error) {
	o := m.Options
	if o.Dry {
		return nil, fmt.Errorf("dry plan must not execute")
	}
	bin, err := exec.LookPath(o.Claude)
	if err != nil {
		return nil, err
	}
	bin = absolute(bin)
	if err := CheckVersion(ctx, bin, m.Config.Version); err != nil {
		return nil, err
	}
	if o.AuthHome == "" {
		o.AuthHome, err = os.UserHomeDir()
		if err != nil {
			return nil, err
		}
	}
	o.AuthHome = absolute(o.AuthHome)
	if o.Prepared == "" || binary == "" || o.CECommit == "" {
		return nil, fmt.Errorf("live runs require --prepared, --binary and --ce-commit")
	}
	b, err := os.ReadFile(o.Prepared)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(b, &m.Prepared); err != nil {
		return nil, err
	}
	binary = absolute(binary)
	b, err = os.ReadFile(binary)
	if err != nil {
		return nil, err
	}
	m.Binary = binary
	m.BinarySHA = Hash(b)
	if m.BinarySHA != m.Prepared.BinarySHA || absolute(m.Prepared.Repo) != o.Repo || len(m.Prepared.Generation) == 0 {
		return nil, fmt.Errorf("prepared index identity mismatch")
	}
	for _, j := range m.Jobs {
		if _, ok := m.RepoHeads[j.Command.Dir]; ok {
			continue
		}
		cmd := exec.CommandContext(ctx, "git", "rev-parse", "HEAD")
		cmd.Dir = j.Command.Dir
		b, err := cmd.Output()
		if err != nil {
			return nil, err
		}
		m.RepoHeads[j.Command.Dir] = strings.TrimSpace(string(b))
	}
	if m.RepoHeads[o.Repo] != m.Prepared.HEAD {
		return nil, fmt.Errorf("repository HEAD differs from prepared index")
	}
	// Private external question sets must not write their questions or answers
	// back inside the harness checkout, even if --out was explicitly provided.
	root := filepath.Dir(filepath.Dir(o.Config))
	if !within(root, o.Set) && within(root, o.Out) {
		return nil, fmt.Errorf("external question sets require an external --out")
	}
	if _, err = os.Stat(o.Out); !os.IsNotExist(err) {
		return nil, fmt.Errorf("run directory must not exist: %s", o.Out)
	}
	if err = os.MkdirAll(o.Out, 0700); err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Join(o.Out, "bin"), 0700); err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Join(o.Out, "prompts"), 0700); err != nil {
		return nil, err
	}
	for name, content := range m.Prompts {
		if err = os.WriteFile(filepath.Join(o.Out, "prompts", name+".md"), []byte(content), 0600); err != nil {
			return nil, err
		}
	}
	wrapper := "#!/bin/sh\nset -eu\nexport HOME=" + Quote(m.Prepared.Home) + "\nexec " + Quote(binary) + " --config " + Quote(m.Prepared.Config) + " \"$@\"\n"
	if err = os.WriteFile(filepath.Join(o.Out, "bin", "codeeagle"), []byte(wrapper), 0700); err != nil {
		return nil, err
	}
	for i := range m.Jobs {
		m.Jobs[i].Command.Args[0] = bin
		home := strings.TrimPrefix(m.Jobs[i].Command.Env[0], "HOME=")
		if err := InitHome(home, o.AuthHome); err != nil {
			return nil, err
		}
	}
	m.Options = o
	for repo := range m.RepoHeads {
		cmd := exec.CommandContext(ctx, "git", "grep", "-n", ".")
		cmd.Dir = repo
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		if err := cmd.Run(); err != nil {
			if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != 1 {
				return nil, err
			}
		}
	}
	if m.CacheMode == "cold-daemon" {
		m.DaemonMode = "cold"
	} else if m.CacheMode == "warm" && hasBArm(o.Arms) {
		daemonHandle, err := StartOrReuseDaemon(ctx, binary, m.Prepared, filepath.Join(o.Out, "daemon.log"), daemonStartTimeout)
		if err != nil {
			return nil, fmt.Errorf("warm daemon: %w", err)
		}
		defer func() { _ = daemonHandle.Stop() }()
		m.DaemonSocket = daemonHandle.Socket
		if daemonHandle.Reused {
			m.DaemonMode = "reused"
		} else {
			m.DaemonMode = "started"
		}
		cmd := exec.CommandContext(ctx, filepath.Join(o.Out, "bin", "codeeagle"), "find_symbol", "DetectDefaultBranch")
		cmd.Dir = o.Repo
		if b, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("warm daemon verify: %w: %s", err, b)
		}
		if err := PingDaemon(ctx, daemonHandle.Socket); err != nil {
			return nil, fmt.Errorf("warm daemon unresponsive after verify call: %w", err)
		}
	}
	if err = WriteJSON(filepath.Join(o.Out, "agent-manifest.json"), m); err != nil {
		return nil, err
	}
	records := make([]Record, len(m.Jobs))
	jobs := make(chan int)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	for worker := 0; worker < m.Config.Concurrency; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				j := m.Jobs[i]
				r, err := runJob(ctx, m, j, pool)
				records[i] = r
				if err != nil {
					mu.Lock()
					if first == nil {
						first = err
					}
					mu.Unlock()
				}
			}
		}()
	}
	for i := range m.Jobs {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	f, err := os.OpenFile(filepath.Join(o.Out, "results.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return records, err
	}
	enc := json.NewEncoder(f)
	for _, r := range records {
		if e := enc.Encode(r); e != nil {
			f.Close()
			return records, e
		}
	}
	if err = f.Close(); err != nil {
		return records, err
	}
	return records, first
}
func hasBArm(arms string) bool {
	for _, arm := range strings.Split(arms, ",") {
		if arm == "B-cli" || arm == "B-mcp" {
			return true
		}
	}
	return false
}
func within(root, path string) bool {
	r, e := filepath.Rel(root, path)
	return e == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator))
}
func runJob(parent context.Context, m Manifest, j Job, pool *Pool) (Record, error) {
	ctx, cancel := context.WithTimeout(parent, m.Options.Timeout)
	defer cancel()
	var out Output
	var runErr error
	if m.Options.ColdReset != "" {
		cmd := exec.CommandContext(ctx, m.Options.ColdReset)
		cmd.Dir = j.Command.Dir
		cmd.Env = append(os.Environ(), "CE_EVAL_HOME="+m.Prepared.Home)
		runErr = cmd.Run()
	}
	isBArm := j.Arm == "B-cli" || j.Arm == "B-mcp"
	sock := m.DaemonSocket
	if sock == "" {
		sock = DaemonSocketPath(m.Prepared)
	}
	daemonBefore := false
	daemonAfter := false
	if runErr == nil {
		if isBArm && sock != "" {
			daemonBefore = PingDaemon(ctx, sock) == nil
		}
		out, runErr = pool.Run(ctx, j.Command)
		if isBArm && sock != "" {
			daemonAfter = PingDaemon(ctx, sock) == nil
		}
	}
	raw := filepath.Join(m.Options.Out, j.Raw)
	if err := os.MkdirAll(filepath.Dir(raw), 0700); err != nil {
		return Record{}, err
	}
	if err := os.WriteFile(raw, out.Stdout, 0600); err != nil {
		return Record{}, err
	}
	if err := os.WriteFile(raw+".stderr", out.Stderr, 0600); err != nil {
		return Record{}, err
	}
	if err := SaveAttempts(raw, out.History); err != nil {
		return Record{}, err
	}
	r, parseErr := Parse(bytes.NewReader(out.Stdout))
	for _, attempt := range out.History {
		prior, _ := Parse(bytes.NewReader(attempt.Stdout))
		AddMetrics(&r, prior)
	}
	if runErr == nil {
		runErr = parseErr
	}
	r.RunID = m.RunID
	r.QID = j.QID
	r.Arm = j.Arm
	r.Rep = j.Rep
	r.Model = m.Config.Model
	r.CCVersion = m.CCVersion
	r.CECommit = m.CECommit
	r.IndexGeneration = m.Prepared.Generation
	r.Repo = j.Command.Dir
	r.WallDurationMS = out.Duration.Milliseconds()
	r.Attempts = out.Attempts
	r.CacheMode = m.CacheMode
	r.DaemonServed = isBArm && daemonBefore && daemonAfter
	r.Cost = out.Cost
	for _, q := range m.Questions {
		if q.ID == j.QID {
			r.Category = q.Category
			break
		}
	}
	if runErr != nil {
		r.Error = runErr.Error()
	}
	if err := WriteJSON(raw+".meta.json", r); err != nil {
		return r, err
	}
	return r, runErr
}

// Replay reparses the recorded streams using their immutable run metadata.
func Replay(dir string) (Manifest, []Record, error) {
	m, err := ReadManifest(dir)
	if err != nil {
		return m, nil, err
	}
	var rows []Record
	for _, j := range m.Jobs {
		if filepath.IsAbs(j.Raw) || !within(dir, filepath.Join(dir, j.Raw)) {
			return m, nil, fmt.Errorf("invalid raw path")
		}
		b, err := os.ReadFile(filepath.Join(dir, j.Raw+".meta.json"))
		if err != nil {
			return m, nil, err
		}
		var meta Record
		if err = json.Unmarshal(b, &meta); err != nil {
			return m, nil, err
		}
		b, err = os.ReadFile(filepath.Join(dir, j.Raw))
		if err != nil {
			return m, nil, err
		}
		r, e := Parse(bytes.NewReader(b))
		for attempt := 1; attempt < meta.Attempts; attempt++ {
			b, err := os.ReadFile(fmt.Sprintf("%s.attempt-%d", filepath.Join(dir, j.Raw), attempt))
			if err != nil {
				return m, nil, err
			}
			prior, _ := Parse(bytes.NewReader(b))
			AddMetrics(&r, prior)
		}
		r.RunID = meta.RunID
		r.QID = meta.QID
		r.Category = meta.Category
		r.Arm = meta.Arm
		r.Rep = meta.Rep
		r.Model = meta.Model
		r.CCVersion = meta.CCVersion
		r.CECommit = meta.CECommit
		r.IndexGeneration = meta.IndexGeneration
		r.Repo = meta.Repo
		r.WallDurationMS = meta.WallDurationMS
		r.Attempts = meta.Attempts
		r.CacheMode = meta.CacheMode
		r.DaemonServed = meta.DaemonServed
		r.Cost = meta.Cost
		if meta.Error != "" {
			r.Error = meta.Error
		}
		if e != nil {
			r.Error = e.Error()
		}
		rows = append(rows, r)
	}
	return m, rows, nil
}

// SaveAttempts preserves rate-limited streams separately from the final stream.
func SaveAttempts(raw string, history []Attempt) error {
	for i, a := range history {
		path := fmt.Sprintf("%s.attempt-%d", raw, i+1)
		if err := os.WriteFile(path, a.Stdout, 0600); err != nil {
			return err
		}
		if err := os.WriteFile(path+".stderr", a.Stderr, 0600); err != nil {
			return err
		}
	}
	return nil
}
func AddMetrics(r *Record, prior Record) {
	r.NumTurns += prior.NumTurns
	r.DurationMS += prior.DurationMS
	r.InputTokens += prior.InputTokens
	r.CacheCreationTokens += prior.CacheCreationTokens
	r.CacheReadTokens += prior.CacheReadTokens
	r.OutputTokens += prior.OutputTokens
	for k, n := range prior.ToolCalls {
		r.ToolCalls[k] += n
	}
	for k, n := range prior.ToolOutputChars {
		r.ToolOutputChars[k] += n
	}
}
