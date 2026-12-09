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
