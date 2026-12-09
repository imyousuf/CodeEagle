package gold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/tools/agenteval/schema"
)

func TestMissingFileAndUndefinedSymbol(t *testing.T) {
	dir := t.TempDir()
	for path, body := range map[string]string{"go.mod": "module example.test/gold\n\ngo 1.27.0\n", "a.go": "package gold\n// Missing is a mention, not a definition.\nfunc Defined() {}\n"} {
		if e := os.WriteFile(filepath.Join(dir, path), []byte(body), 0644); e != nil {
			t.Fatal(e)
		}
	}
	qs := []schema.Question{{ID: "bad", Gold: schema.Gold{Files: []string{"a.go", "absent.go"}, Symbols: []string{"Defined", "Missing"}, Rubric: []schema.RubricItem{{Evidence: "a.go:3", Identifier: "Missing"}}}}}
	issues, e := check(dir, qs, map[string]bool{"a.go": true})
	if e != nil {
		t.Fatal(e)
	}
	if len(issues) != 3 {
		t.Fatalf("issues %+v", issues)
	}
	for i, s := range []string{"missing file", "undefined symbol", "evidence line"} {
		if !strings.Contains(issues[i].Message, s) {
			t.Fatalf("issues %+v", issues)
		}
	}
}

func TestGoldCheckResolvesMethodsFieldsConstsQualifiedAndPython(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.work":        "go 1.27.0\n\nuse (\n\t.\n\t./pkg/kit\n)\n",
		"go.mod":         "module example.test/app\n\ngo 1.27.0\n\nrequire example.test/app/pkg/kit v0.0.0\n",
		"pkg/kit/go.mod": "module example.test/app/pkg/kit\n\ngo 1.27.0\n",
		"pkg/kit/search/hybrid.go": `package search

const EdgeDuplicateOf = "DuplicateOf"

type Store struct{}

func (*Store) NeedsReindex() bool { return false }

func Hybrid() {}
`,
		"internal/config/config.go": `package config

import kitsearch "example.test/app/pkg/kit/search"

type AgentsConfig struct {
	AutoSummarize bool
}

type Config struct {
	Agents AgentsConfig
}

func Use() {
	kitsearch.Hybrid()
}
`,
		"script.py": "def py_helper():\n    return 1\n",
	}
	for path, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(path))
		if e := os.MkdirAll(filepath.Dir(full), 0755); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(full, []byte(body), 0644); e != nil {
			t.Fatal(e)
		}
	}
	tracked := map[string]bool{
		"pkg/kit/search/hybrid.go":  true,
		"internal/config/config.go": true,
		"script.py":                 true,
	}
	qs := []schema.Question{{
		ID: "q1",
		Gold: schema.Gold{
			Files: []string{"pkg/kit/search/hybrid.go", "internal/config/config.go", "script.py"},
			Symbols: []string{
				"NeedsReindex",
				"Store.NeedsReindex",
				"Agents.AutoSummarize",
				"AutoSummarize",
				"EdgeDuplicateOf",
				"kitsearch.Hybrid",
				"py_helper",
				"TrulyMissingSymbol",
			},
			Rubric: []schema.RubricItem{
				{Evidence: "pkg/kit/search/hybrid.go:3", Identifier: "EdgeDuplicateOf"},
				{Evidence: "internal/config/config.go:6", Identifier: "AutoSummarize"},
			},
		},
	}}
	issues, e := check(dir, qs, tracked)
	if e != nil {
		t.Fatal(e)
	}
	if len(issues) != 1 || !strings.Contains(issues[0].Message, "undefined symbol: TrulyMissingSymbol") {
		t.Fatalf("expected only TrulyMissingSymbol to be reported, got %+v", issues)
	}
}
