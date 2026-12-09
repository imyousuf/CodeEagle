package grade

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/tools/agenteval/agent"
)

func fixture(t *testing.T) (agent.Question, agent.Record) {
	t.Helper()
	repo := t.TempDir()
	if e := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\nfunc Handler() {}\n"), 0600); e != nil {
		t.Fatal(e)
	}
	q := agent.Question{ID: "q", Question: "What handles requests?"}
	q.Gold.RequiredFiles = []string{"a.go", "b.go"}
	q.Gold.Rubric = []agent.Item{{Text: "handler", Evidence: "a.go:2"}, {Text: "branch", Evidence: "a.go:2"}, {Text: "fallback", Evidence: "a.go:2"}}
	r := agent.Record{QID: "q", Arm: "A", Rep: 1, Repo: repo, Answer: "See a.go:2 and missing.go:1 and a.go:3.\nFILES: a.go\nSYMBOLS: Handler", FilesCited: []string{"a.go"}}
	return q, r
}
func TestJudgeRecordedResponseAndDeterministicMetrics(t *testing.T) {
	q, r := fixture(t)
	raw, e := os.ReadFile("testdata/judge.json")
	if e != nil {
		t.Fatal(e)
	}
	pool, _ := agent.NewPool(3, 1, 5)
	pool.Execute = func(ctx context.Context, c agent.Command) (agent.Output, error) {
		s := c.String()
		for _, want := range []string{"--safe-mode", "opus", "--tools' ''", "--no-session-persistence", "--output-format' 'json", "2: func Handler()"} {
			if !strings.Contains(s, want) {
				t.Errorf("missing %q: %s", want, s)
			}
		}
		return agent.Output{Stdout: raw}, nil
	}
	got, e := Score(context.Background(), q, r, "fixed instructions", "claude", t.TempDir(), filepath.Join(t.TempDir(), "judge.json"), pool)
	if e != nil {
		t.Fatal(e)
	}
	if got.Score != .5 || got.Answered || got.RequiredFileRecall != .5 || len(got.HallucinatedCitations) != 2 || got.JudgeCost != .02 || got.JudgeUsage.Input != 200 {
		t.Fatalf("%+v", got)
	}
}
func TestCitationValidation(t *testing.T) {
	_, r := fixture(t)
	bad := InvalidCitations(r.Repo, "source at a.go:2; `a.go:0` a.go:2-9 missing.go:1 a.go:0 ../outside.go:1")
	if len(bad) != 4 {
		t.Fatal(bad)
	}
	if got := Recall([]string{"a.go", "a.go"}, []string{"a.go", "extra.go"}); got != 1 {
		t.Fatal(got)
	}
}

func TestInvalidCitationsRealForms(t *testing.T) {
	repo := t.TempDir()
	files := map[string]string{
		"a.go":                    "package a\nfunc Handler() {}\n",
		"internal/cli/sync.go":    "package cli\n\nfunc RunSync() {\n\t// line 4\n\t// line 5\n}\n",
		"internal/config/app.yml": "port: 8080\ntimeout: 30\n",
		"Makefile":                "all:\n\tgo test ./...\n",
		"web/pages/[id].tsx":      "export default function Page() {\n  return null;\n}\n",
	}
	for rel, content := range files {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if e := os.MkdirAll(filepath.Dir(full), 0755); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(full, []byte(content), 0600); e != nil {
			t.Fatal(e)
		}
	}
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.go")
	if e := os.WriteFile(outsideFile, []byte("package secret\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(outsideFile, filepath.Join(repo, "escape.go")); e != nil {
		t.Fatal(e)
	}

	cases := []struct {
		name    string
		answer  string
		wantBad []string
	}{
		{
			name:   "repo-relative path:line and range",
			answer: "RunSync is in internal/cli/sync.go:3 and spans internal/cli/sync.go:3-6 and ./a.go:2.",
		},
		{
			name:   "absolute paths under repo copy",
			answer: "Defined at " + filepath.Join(repo, "internal/cli/sync.go") + ":3 and `" + filepath.Join(repo, "internal/cli/sync.go:3-6") + "` and `" + filepath.Join(repo, "a.go") + "`.",
		},
		{
			name:   "path#Lline and #Lline-Lline and markdown links",
			answer: "See internal/cli/sync.go#L3, internal/cli/sync.go#L3-L6, internal/cli/sync.go#L3-6, [sync.go:3](internal/cli/sync.go#L3), and [sync.go](file://" + filepath.Join(repo, "internal/cli/sync.go") + "#L3-L6).",
		},
		{
			name:   "backticked repo-relative paths and path:line:col",
			answer: "Read `internal/cli/sync.go`, `internal/config/app.yml:1`, `web/pages/[id].tsx:2`, `Makefile:2`, and `internal/cli/sync.go:3:6`.",
		},
		{
			name: "real prose and code noise produces zero hallucinations",
			answer: strings.Join([]string{
				"The server binds localhost:8080 (or 127.0.0.1:8080) with timeout:30 and port:5432.",
				"See https://example.com:443/docs/missing.go:10 and http://localhost:8080/api/v1.",
				"Timestamps like 15:04:05 and 2026-12-09T04:30:48Z, slices like buf[0:10] and s[1:5], ratios 1:1, docker images node:20 and python:3.11, and symbols like `Agents.AutoSummarize` or `Config.Load:1` are not files.",
				"Prose mentions of bare basenames like `sync.go` or `config.yaml`, directories like `internal/cli`, import paths like `github.com/imyousuf/CodeEagle/internal/cli`, and routes like `/api/v1/users` are not missing file citations.",
				"```go",
				"// Quoted code block should not be scanned for citations",
				`const sample = "nonexistent.go:99"`,
				"x := buf[0:10]",
				"```",
				"FILES: internal/cli/sync.go",
				"SYMBOLS: RunSync",
			}, "\n"),
		},
		{
			name:    "truly missing files across citation forms",
			answer:  "See internal/cli/missing.go:10, missing.go:1, internal/cli/ghost.go#L4, `internal/cli/nope.go`, [broken](internal/cli/absent.go#L2), and " + filepath.Join(repo, "internal/cli/abs_missing.go") + ":1.",
			wantBad: []string{"internal/cli/missing.go:10", "missing.go:1", "internal/cli/ghost.go#L4", "internal/cli/nope.go", "internal/cli/absent.go#L2", filepath.Join(repo, "internal/cli/abs_missing.go") + ":1"},
		},
		{
			name:    "lines beyond EOF, zero, or inverted ranges",
			answer:  "See internal/cli/sync.go:7, internal/cli/sync.go:0, internal/cli/sync.go:5-3, internal/cli/sync.go#L99, Makefile:99, and " + filepath.Join(repo, "a.go") + ":5.",
			wantBad: []string{"internal/cli/sync.go:7", "internal/cli/sync.go:0", "internal/cli/sync.go:5-3", "internal/cli/sync.go#L99", "Makefile:99", filepath.Join(repo, "a.go") + ":5"},
		},
		{
			name:    "repo-escaping paths and symlinks",
			answer:  "See ../outside.go:1, " + outsideFile + ":1, and escape.go:1.",
			wantBad: []string{"../outside.go:1", outsideFile + ":1", "escape.go:1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := InvalidCitations(repo, tc.answer)
			if len(got) != len(tc.wantBad) {
				t.Fatalf("InvalidCitations() = %v (len %d), want %v (len %d)", got, len(got), tc.wantBad, len(tc.wantBad))
			}
			wantSet := map[string]bool{}
			for _, w := range tc.wantBad {
				wantSet[w] = true
			}
			for _, g := range got {
				if !wantSet[g] {
					t.Errorf("unexpected hallucinated citation %q; want %v", g, tc.wantBad)
				}
			}
		})
	}
}
func TestRubricAliasesAndDecodeValidation(t *testing.T) {
	for _, key := range []string{"item", "text"} {
		var i agent.Item
		if e := json.Unmarshal([]byte(`{"`+key+`":"requirement","evidence":"a.go:2"}`), &i); e != nil || i.Text != "requirement" {
			t.Fatal(i, e)
		}
	}
	for _, raw := range []string{`{"result":"{}"}`, `{"is_error":true}`, `{"result":"{\"items\":[{\"score\":0.7,\"reason\":\"no\"}]}"}`} {
		if _, _, e := Decode([]byte(raw), 1); e == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	q, r := fixture(t)
	q.Gold.Rubric[0].Evidence = "a.go:99"
	if _, e := Prompt("judge", q, r); e == nil {
		t.Fatal("accepted invalid evidence")
	}
}
func TestCalibration(t *testing.T) {
	rows := []Result{{Record: agent.Record{QID: "q", Arm: "A", Rep: 1}, Items: []ItemScore{{1, "ok"}, {.5, "partial"}, {0, "missing"}}}}
	c, e := Calibrate(rows, []HandScore{{"q", "A", 1, []float64{1, .5, 0}}})
	if e != nil || !c.Trusted || c.Agreement != 1 {
		t.Fatal(c, e)
	}
	c, e = Calibrate(rows, []HandScore{{"q", "A", 1, []float64{1, 0, 0}}})
	if e != nil || c.Trusted {
		t.Fatal(c, e)
	}
	if _, e = Calibrate(rows, []HandScore{{"missing", "A", 1, []float64{1}}}); e == nil {
		t.Fatal("accepted unmatched hand scores")
	}
}

// Agents cite bare file names; a unique or line-consistent match is not a
// hallucination, while a name no tracked file has, or lines past EOF, still is.
func TestInvalidCitationsBareFileNames(t *testing.T) {
	repo := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q")
	for _, f := range []string{"pkg/a/jev.go", "pkg/b/judge.go", "pkg/c/judge.go"} {
		if err := os.MkdirAll(filepath.Join(repo, filepath.Dir(f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, f), []byte(strings.Repeat("x\n", 10)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("add", ".")
	got := InvalidCitations(repo, "See jev.go:7, judge.go:3, a/jev.go:2, jev.go:40 and missing.go:1.")
	want := []string{"jev.go:40", "missing.go:1"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("InvalidCitations = %q, want %q", got, want)
	}
}
