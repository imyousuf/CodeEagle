package retrieval

import (
	"github.com/imyousuf/CodeEagle/tools/agenteval/schema"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
