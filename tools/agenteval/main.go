// agenteval runs deterministic retrieval experiments. Agent and judge commands
// are extension points owned by the agent-evaluation workstream.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/imyousuf/CodeEagle/tools/agenteval/gold"
	"github.com/imyousuf/CodeEagle/tools/agenteval/oracle"
	"github.com/imyousuf/CodeEagle/tools/agenteval/report"
	"github.com/imyousuf/CodeEagle/tools/agenteval/retrieval"
	"github.com/imyousuf/CodeEagle/tools/agenteval/schema"
)

type Manifest struct {
	Repo         string          `json:"repo"`
	HEAD         string          `json:"head"`
	BinarySHA256 string          `json:"binary_sha256"`
	Home         string          `json:"home"`
	Config       string          `json:"config"`
	Stats        string          `json:"stats"`
	Generation   json.RawMessage `json:"index_generation"`
}

func main() {
	if e := run(os.Args[1:]); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: agenteval prepare|retrieval|oracle|gold check|report|agent|grade|benchcmp")
	}
	command := args[0]
	args = args[1:]
	if command == "agent" || command == "grade" || (command == "report" && hasFlag(args, "--agent")) {
		return report.CLI(context.Background(), command, args, os.Stdout)
	}
	if command == "gold" {
		if len(args) == 0 || args[0] != "check" {
			return errors.New("usage: agenteval gold check --set PATH --repo PATH")
		}
		args = args[1:]
	}
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	repo := fs.String("repo", ".", "evaluated repository copy")
	set := fs.String("set", "eval/questions/ce-smoke.jsonl", "question JSONL (external paths supported)")
	out := fs.String("out", "eval/runs/local", "run directory")
	binary := fs.String("binary", "bin/codeeagle", "CodeEagle executable/output path")
	home := fs.String("home", "", "isolated index HOME (default: short temporary directory, recorded in manifest)")
	db := fs.String("db", "", "existing graph database override")
	reuse := fs.Bool("reuse-index", false, "reuse --home's prepared index without syncing")
	cfg := fs.String("config", "", "explicit CodeEagle config")
	head := fs.String("head", "", "required HEAD (prepare requires this)")
	source := fs.String("source", "", "local Git repository used to create a missing pinned worktree")
	binarySource := fs.String("binary-source", "", "Go checkout used to build a missing binary (default: evaluated copy)")
	symbol := fs.String("symbol", "", "Go symbol name (qualified names accepted)")
	relation := fs.String("relation", "callers", "callers, refs, defs, impls")
	dispatch := fs.Bool("dispatch", false, "include CHA possible interface dispatches")
	timeout := fs.Duration("timeout", 2*time.Minute, "per-command timeout")
	gate := fs.String("gate", "", "relation gate (callers)")
	minP := fs.Float64("min-p", .95, "minimum caller precision")
	minR := fs.Float64("min-r", .95, "minimum caller recall")
	if e := fs.Parse(args); e != nil {
		return e
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	abs := func(p string) string { v, _ := filepath.Abs(p); return v }
	*repo = abs(*repo)
	*out = abs(*out)
	if command == "prepare" || command == "retrieval" {
		resolved, err := resolveHome(*out, *home)
		if err != nil {
			return err
		}
		*home = resolved
	} else if *home != "" {
		*home = abs(*home)
	}
	if *cfg != "" {
		*cfg = abs(*cfg)
	}
	if *reuse {
		*cfg = filepath.Join(*home, "project", ".CodeEagle", "config.yaml")
		if *db == "" {
			*db = filepath.Join(*home, "graph")
		}
	}
	bin, e := exec.LookPath(*binary)
	if e == nil {
		*binary = abs(bin)
	} else if strings.ContainsRune(*binary, filepath.Separator) {
		*binary = abs(*binary)
	}
	o := retrieval.Options{Repo: *repo, Binary: *binary, Home: *home, Config: *cfg, DB: *db, Out: *out, Timeout: *timeout}
	if command == "prepare" || command == "retrieval" {
		if e = provision(o, *source, *binarySource, *head); e != nil {
			return e
		}
	}
	switch command {
	case "oracle":
		x, e := oracle.Load(*repo)
		if e != nil {
			return e
		}
		if *dispatch {
			x.Dispatch()
		}
		var sites []oracle.Site
		switch *relation {
		case "callers":
			sites = oracle.Filter(x.Calls, *symbol)
		case "refs":
			sites = oracle.Filter(x.Refs, *symbol)
		case "defs":
			sites = x.Definitions(*symbol)
		case "impls":
			sites = x.Implementors(*symbol)
		default:
			return errors.New("unknown oracle relation")
		}
		return json.NewEncoder(os.Stdout).Encode(sites)
	case "prepare":
		return prepare(o, *head)
	case "gold":
		qs, e := schema.Load(*set)
		if e != nil {
			return e
		}
		issues, e := gold.Check(*repo, qs)
		if e != nil {
			return e
		}
		for _, i := range issues {
			fmt.Printf("%s: %s\n", i.ID, i.Message)
		}
		if len(issues) > 0 {
			return fmt.Errorf("gold check: %d issues", len(issues))
		}
		fmt.Println("gold check: OK")
		return nil
	case "retrieval":
		qs, e := schema.Load(*set)
		if e != nil {
			return e
		}
		if e = prepare(o, *head); e != nil {
			return e
		}
		if *db == "" {
			o.Config = filepath.Join(o.Home, "project", ".CodeEagle", "config.yaml")
		}
		records, e := retrieval.Run(o, qs)
		if e != nil {
			return e
		}
		fmt.Println(filepath.Join(*out, "retrieval.md"))
		if *gate != "" {
			if *gate != "callers" {
				return errors.New("only callers gate is supported")
			}
			return callersGate(o, records, *minP, *minR)
		}
		return nil
	case "report":
		b, e := os.ReadFile(filepath.Join(*out, "retrieval.jsonl"))
		if e != nil {
			return e
		}
		var rs []retrieval.Record
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var r retrieval.Record
			if e = json.Unmarshal([]byte(l), &r); e != nil {
				return e
			}
			rs = append(rs, r)
		}
		return retrieval.Report(*out, rs)
	case "agent", "grade", "benchcmp":
		return fmt.Errorf("%s is reserved for the agent-eval workstream; no experiment was run", command)
	default:
		return fmt.Errorf("unknown subcommand %q", command)
	}
}
func hasFlag(args []string, flag string) bool {
	for _, arg := range args {
		if arg == flag {
			return true
		}
	}
	return false
}
func identity(o retrieval.Options) (Manifest, error) {
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = o.Repo
	b, e := cmd.Output()
	if e != nil {
		return Manifest{}, e
	}
	data, e := os.ReadFile(o.Binary)
	if e != nil {
		return Manifest{}, e
	}
	sha := sha256.Sum256(data)
	config := o.Config
	if config == "" {
		config = filepath.Join(o.Home, "project", ".CodeEagle", "config.yaml")
	}
	return Manifest{Repo: o.Repo, HEAD: strings.TrimSpace(string(b)), BinarySHA256: hex.EncodeToString(sha[:]), Home: o.Home, Config: config}, nil
}
func sameIdentity(old, m Manifest) error {
	if old.HEAD != m.HEAD || old.BinarySHA256 != m.BinarySHA256 || old.Repo != m.Repo || old.Home != m.Home || old.Config != m.Config {
		return errors.New("manifest identity mismatch: refusing changed HEAD, binary, repo, HOME or config path")
	}
	return nil
}
func prepare(o retrieval.Options, required string) error {
	m, e := identity(o)
	if e != nil {
		return e
	}
	if required == "" {
		return errors.New("prepare requires --head (CE: 1e11f2f, opal copy: 8f7d8aa436)")
	}
	if !strings.HasPrefix(m.HEAD, required) {
		return fmt.Errorf("HEAD %s differs from required %s", m.HEAD, required)
	}
	path := filepath.Join(o.Out, "manifest.json")
	b, e := os.ReadFile(path)
	if e == nil {
		var old Manifest
		if e = json.Unmarshal(b, &old); e != nil {
			return e
		}
		return sameIdentity(old, m)
	}
	if !os.IsNotExist(e) {
		return e
	}
	if o.DB != "" {
		if o.Config == "" {
			return errors.New("existing --db requires an explicit --config (or use --reuse-index --home)")
		}
		if _, e = os.Stat(o.DB); e != nil {
			return fmt.Errorf("existing database: %w", e)
		}
		m.Config = o.Config
		return finishManifest(o, m, path)
	}
	if e = os.MkdirAll(o.Home, 0755); e != nil {
		return e
	}
	project := filepath.Join(o.Home, "project")
	if e = os.MkdirAll(project, 0755); e != nil {
		return e
	}
	initOpts := o
	initOpts.Repo = project
	if s, _, e := retrieval.Command(initOpts, "init"); e != nil {
		return fmt.Errorf("init: %w: %s", e, s)
	}
	o.Config = filepath.Join(project, ".CodeEagle", "config.yaml")
	config := fmt.Sprintf("project:\n  name: agenteval\nrepositories:\n  - path: %q\n    type: single\nlanguages: [go, python, typescript, javascript]\ngraph:\n  db_path: %q\n", o.Repo, filepath.Join(o.Home, "graph"))
	if e = os.WriteFile(o.Config, []byte(config), 0644); e != nil {
		return e
	}
	if s, _, e := retrieval.Command(o, o.Args("sync")...); e != nil {
		return fmt.Errorf("sync: %w: %s", e, s)
	}
	// A bounded worker run verifies the isolated registry without leaving a
	// detached process after the harness exits.
	if s, _, e := retrieval.Command(initOpts, "worker", "--once"); e != nil {
		return fmt.Errorf("worker: %w: %s", e, s)
	}
	m.Config = o.Config
	return finishManifest(o, m, path)
}
func finishManifest(o retrieval.Options, m Manifest, path string) error {
	stats, _, e := retrieval.Command(o, o.Args("status")...)
	if e != nil {
		return fmt.Errorf("status: %w: %s", e, stats)
	}
	m.Stats = stats
	m.Config = o.Config
	s, _, e := retrieval.Command(o, o.Args("find_symbol", "DetectDefaultBranch")...)
	if e != nil {
		return fmt.Errorf("index generation: %w: %s", e, s)
	}
	var v struct {
		Generation json.RawMessage `json:"index_generation"`
		G          json.RawMessage `json:"generation"`
	}
	if e = json.Unmarshal([]byte(s), &v); e != nil {
		return e
	}
	m.Generation = v.Generation
	if len(m.Generation) == 0 {
		m.Generation = v.G
	}
	if len(m.Generation) == 0 {
		return errors.New("binary did not return index generation")
	}
	if e = os.MkdirAll(o.Out, 0755); e != nil {
		return e
	}
	b, e := json.MarshalIndent(m, "", "  ")
	if e != nil {
		return e
	}
	return os.WriteFile(path, b, 0644)
}

// Caller gates compare caller definitions, because CodeEagle returns caller
// nodes rather than individual expression positions. The oracle CLI retains
// every call site. This distinction is explicit in the gate artifact.
func callersGate(o retrieval.Options, rs []retrieval.Record, minP, minR float64) error {
	x, e := oracle.Load(o.Repo)
	if e != nil {
		return e
	}
	tested := 0
	for _, r := range rs {
		if r.Probe == nil || r.Probe.Verb != "callers" {
			continue
		}
		tested++
		if r.Skipped || r.CodeEagle.Error != "" {
			return fmt.Errorf("callers gate: unavailable probe %s", r.ID)
		}
		s := r.Output
		var v struct {
			Results []struct {
				File string `json:"file_path"`
				Line int    `json:"line"`
			}
		}
		if e = json.Unmarshal([]byte(s), &v); e != nil {
			return e
		}
		want := map[string]bool{}
		for _, site := range oracle.Filter(x.Calls, r.Probe.Query) {
			want[fmt.Sprintf("%s:%d", site.File, site.CallerLine)] = true
		}
		got := map[string]bool{}
		for _, h := range v.Results {
			file := h.File
			if filepath.IsAbs(file) {
				file, _ = filepath.Rel(o.Repo, file)
			}
			got[fmt.Sprintf("%s:%d", filepath.ToSlash(file), h.Line)] = true
		}
		hits := 0
		for k := range got {
			if want[k] {
				hits++
			}
		}
		p, rec := 1.0, 1.0
		if len(got) > 0 {
			p = float64(hits) / float64(len(got))
		}
		if len(want) > 0 {
			rec = float64(hits) / float64(len(want))
		}
		fmt.Printf("%s caller-definition precision=%.4f recall=%.4f\n", r.ID, p, rec)
		if p < minP || rec < minR {
			return fmt.Errorf("callers gate failed for %s", r.ID)
		}
	}
	if tested == 0 {
		return errors.New("callers gate: no caller probes")
	}
	return nil
}
