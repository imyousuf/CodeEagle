package answer

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDocumentRetainsEveryFile(t *testing.T) {
	d := Document{Title: "outline src", Files: []string{"/repo/a.go", "/repo/b.go", "/repo/c.go"}, Blocks: []Block{{Title: "symbols", Lines: []DocumentLine{{Path: "/repo/a.go", Line: 2, EndLine: 4, Text: "func A()"}, {Path: "/repo/b.go", Line: 2, Text: strings.Repeat("b", 200)}, {Path: "/repo/c.go", Line: 9, Text: strings.Repeat("c", 200)}}}}}
	var out bytes.Buffer
	if err := RenderDocument(&out, d, Opts{Root: "/repo", Budget: 160}); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"a.go", "b.go", "c.go"} {
		if !strings.Contains(out.String(), file) {
			t.Fatal(out.String())
		}
	}
	if strings.Contains(out.String(), "/repo/") || !strings.Contains(out.String(), "more") || utf8.RuneCountInString(out.String()) > 160 {
		t.Fatal(out.String())
	}
}
func TestDocumentDoesNotCollapseBodyOrOutline(t *testing.T) {
	d := Document{Title: "outline", Blocks: []Block{{Lines: []DocumentLine{{Path: "a.go", Line: 1, EndLine: 2, Text: "func A()"}, {Path: "a.go", Line: 3, Text: "func B()"}, {Path: "a.go", Line: 4, Text: "func C()"}, {Path: "a.go", Line: 5, Text: "func D()"}}}}}
	var out bytes.Buffer
	if err := RenderDocument(&out, d, Opts{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "a.go:1-2 func A()") || !strings.Contains(out.String(), "a.go:5 func D()") {
		t.Fatal(out.String())
	}
}
func TestDocumentTinyBudgetStillNamesFiles(t *testing.T) {
	var out bytes.Buffer
	err := RenderDocument(&out, Document{Title: "def", Files: []string{"some/long/path.go"}, Omitted: 9}, Opts{Budget: 1})
	if err != nil || !strings.Contains(out.String(), "some/long/path.go") || !strings.Contains(out.String(), "9 more") {
		t.Fatal(out.String(), err)
	}
}
