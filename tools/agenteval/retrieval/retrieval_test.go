package retrieval

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/imyousuf/CodeEagle/tools/agenteval/schema"
)

func TestRunArtifactsAndCoverage(t *testing.T) {
	q := schema.Question{ID: "q", Category: "callers", Question: "Who calls `Target`?", Gold: schema.Gold{Files: []string{"b.go", "a.go"}, Symbols: []string{"Target"}}}
	o := Options{Out: t.TempDir(), Binary: "codeeagle", Execute: func(bin string, args []string) (string, float64, error) {
		if bin == "git" {
			if args[0] == "ls-files" {
				return "a.go\nb.go\n", 1, nil
			}
			return "a.go:1:Target()\na.go:2:Target()\nb.go:3:Target()\n", 2, nil
		}
		if args[0] == "--help" {
			return "  callers <symbol>  Find callers\n", 1, nil
		}
		return `{"results":[{"file_path":"b.go","name":"Target"}]}`, 3, nil
	}}
	rs, e := Run(o, []schema.Question{q})
	if e != nil {
		t.Fatal(e)
	}
	skipped := 0
	for _, r := range rs {
		if r.Skipped {
			skipped++
		}
	}
	if skipped != 2 {
		t.Fatalf("expected where/def skipped, got %d", skipped)
	}
	union := rs[len(rs)-1]
	if union.CodeEagle.Recall5 != .5 || union.Grep.Recall5 != 1 || union.Grep.Files[0] != "a.go" {
		t.Fatalf("union %+v", union)
	}
	for _, f := range []string{"retrieval.jsonl", "retrieval.md"} {
		b, e := os.ReadFile(filepath.Join(o.Out, f))
		if e != nil || len(b) == 0 {
			t.Fatalf("artifact %s: %v", f, e)
		}
		if f == "retrieval.md" && !strings.Contains(string(b), "2/3") {
			t.Fatal(string(b))
		}
	}
}

func TestProbesAndRanking(t *testing.T) {
	q := schema.Question{Category: "impact", Question: "Callers of `Foo` in internal/gitutil using AUTO_INDEX", Probes: []schema.Probe{{Verb: "refs", Query: "Foo", Manual: true}}, Gold: schema.Gold{Files: []string{"a.go", "b.go"}, Symbols: []string{"Foo"}}}
	probes := Probes(q)
	want := map[string]bool{"where": false, "def": false, "callers": false, "pkg": false, "config": false, "refs": false}
	for _, p := range probes {
		want[p.Verb] = true
	}
	for k, v := range want {
		if !v {
			t.Fatalf("missing %s: %+v", k, probes)
		}
	}
	files := Paths(`{"file_path":"/copy/b.go","line":1} a.go:2 b.go:3`, "/copy", []string{"a.go", "b.go"})
	if len(files) != 2 || files[0] != "b.go" {
		t.Fatalf("order %+v", files)
	}
	m := Score(q, []string{"b.go", "b.go"}, "Foo FooBar")
	if m.Recall5 != .5 || m.SymbolRecall != 1 {
		t.Fatalf("metrics %+v", m)
	}
	m = Score(q, nil, "FooBar")
	if m.SymbolRecall != 0 {
		t.Fatal("symbol substring falsely matched")
	}
}

func TestArgsJSONOnlyForSymbolVerbs(t *testing.T) {
	o := Options{Config: "cfg.yaml", DB: "db"}
	got := o.Args("find_symbol", "DetectDefaultBranch")
	want := []string{"--config", "cfg.yaml", "--db-path", "db", "find_symbol", "--json", "DetectDefaultBranch"}
	if !slices.Equal(got, want) {
		t.Fatalf("Args = %q", got)
	}
	plain := o.TextArgs("find_symbol", "DetectDefaultBranch")
	if slices.Contains(plain, "--json") || !slices.Equal(plain, []string{"--config", "cfg.yaml", "--db-path", "db", "find_symbol", "DetectDefaultBranch"}) {
		t.Fatalf("TextArgs = %q", plain)
	}
	if slices.Contains(o.Args("where", "query text"), "--json") {
		t.Fatal("where must stay free of --json")
	}
	twice := o.Args("callers", "--json", "Target")
	n := 0
	for _, a := range twice {
		if a == "--json" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("--json repeated: %q", twice)
	}
}

// Recall, ranking and chars all come from the default text an agent receives;
// a file only the JSON lists must not count, so a lossy renderer shows as lost recall.
func TestSymbolProbeScoresTheTextAnAgentReceives(t *testing.T) {
	const textOut = "callers Target (func a.go:1): 1 sites in 1 files\na.go:10  caller  Target()\n"
	const jsonOut = `{"results":[{"file_path":"hidden.go","name":"Target","line":9}],"generation":7}`
	if utf8.RuneCountInString(textOut) == utf8.RuneCountInString(jsonOut) {
		t.Fatal("fixture text and JSON must differ in length")
	}
	q := schema.Question{ID: "q", Category: "callers", Question: "Who calls `Target`?", Gold: schema.Gold{Files: []string{"hidden.go"}, Symbols: []string{"Target"}}}
	jsonArgs := []string{"--config", "cfg.yaml", "--db-path", "db", "callers", "--json", "Target"}
	textArgs := []string{"--config", "cfg.yaml", "--db-path", "db", "callers", "Target"}
	var calls [][]string
	o := Options{Out: t.TempDir(), Binary: "codeeagle", Config: "cfg.yaml", DB: "db", Execute: func(bin string, args []string) (string, float64, error) {
		calls = append(calls, slices.Clone(args))
		if bin == "git" {
			if args[0] == "ls-files" {
				return "a.go\nhidden.go\n", 1, nil
			}
			return "a.go:1:Target()\n", 1, nil
		}
		if len(args) > 0 && args[0] == "--help" {
			return "  callers <symbol>\n", 1, nil
		}
		if slices.Contains(args, "--json") {
			return jsonOut, 5, nil
		}
		return textOut, 2, nil
	}}
	rs, e := Run(o, []schema.Question{q})
	if e != nil {
		t.Fatal(e)
	}
	var jsonN, textN int
	for _, c := range calls {
		if slices.Equal(c, jsonArgs) {
			jsonN++
		}
		if slices.Equal(c, textArgs) {
			textN++
		}
	}
	if jsonN != 1 || textN != 1 {
		t.Fatalf("symbol calls json=%d text=%d all=%q", jsonN, textN, calls)
	}
	var probe, question *Record
	for i := range rs {
		if rs[i].Kind == "question" {
			question = &rs[i]
		}
		if rs[i].Probe != nil && rs[i].Probe.Verb == "callers" {
			probe = &rs[i]
		}
	}
	if probe == nil || question == nil {
		t.Fatalf("records %+v", rs)
	}
	var v struct {
		Results []struct {
			File string `json:"file_path"`
			Line int    `json:"line"`
		}
		Generation int `json:"generation"`
	}
	if e := json.Unmarshal([]byte(probe.Output), &v); e != nil || len(v.Results) != 1 || v.Results[0].File != "hidden.go" || v.Results[0].Line != 9 || v.Generation != 7 {
		t.Fatalf("probe output %s: %v", probe.Output, e)
	}
	if probe.CodeEagle.Error != "" || probe.CodeEagle.Recall5 != 0 || len(probe.CodeEagle.Files) != 1 || probe.CodeEagle.Files[0] != "a.go" {
		t.Fatalf("recall must be scored on the text, which omits hidden.go: %+v", probe.CodeEagle)
	}
	chars := utf8.RuneCountInString(textOut)
	if probe.CodeEagle.Chars != chars || question.CodeEagle.Chars != chars {
		t.Fatalf("chars probe=%d question=%d want %d (json length %d)", probe.CodeEagle.Chars, question.CodeEagle.Chars, chars, utf8.RuneCountInString(jsonOut))
	}
	if probe.CodeEagle.LatencyMS != 2 || question.CodeEagle.LatencyMS != 2 {
		t.Fatalf("latency probe=%v question=%v, want the text call only", probe.CodeEagle.LatencyMS, question.CodeEagle.LatencyMS)
	}
	if question.CodeEagle.Recall5 != 0 || question.CodeEagle.SymbolRecall != 1 {
		t.Fatalf("question %+v", question.CodeEagle)
	}
}

// Compact output collapses extra hits into parenthesised lists.
func TestPathsInsideParentheses(t *testing.T) {
	out := "tests: 2 sites in 2 files (x_test.go:3 TestA, sub/y_test.go:9 TestB)\n  … +2 in sub (sub/z.go:1 sub/w.go:2)\n"
	got := Paths(out, "/repo", []string{"x_test.go", "sub/y_test.go", "sub/z.go", "sub/w.go"})
	want := []string{"x_test.go", "sub/y_test.go", "sub/z.go", "sub/w.go"}
	if !slices.Equal(got, want) {
		t.Fatalf("Paths = %q, want %q", got, want)
	}
}
