package grade

import (
	"context"
	"encoding/json"
	"os"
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
