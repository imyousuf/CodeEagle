package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestGuide(t *testing.T) {
	cmd, _, err := rootCmd.Find([]string{"guide"})
	if err != nil || cmd.Name() != "guide" {
		t.Fatal("guide not registered")
	}
	cmd = newGuideCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	text := strings.TrimSpace(out.String())
	if n := len(strings.Split(text, "\n")); n > 30 || n < 5 {
		t.Fatalf("guide lines: %d", n)
	}
	for _, phrase := range []string{"def", "--body", "callers", "refs", "impls", "tests", "pkg", "outline", "explain", "search", "where", "flow", "config", "grep", "path:line"} {
		if !strings.Contains(text, phrase) {
			t.Errorf("missing %s", phrase)
		}
	}
}
