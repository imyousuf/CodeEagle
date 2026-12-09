package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestSymbolToolsPassArgumentsAndStamps(t *testing.T) {
	var got search.SymbolRequest
	tools := NewSymbolTools(func(_ context.Context, r search.SymbolRequest) (*search.SymbolResult, error) {
		got = r
		return &search.SymbolResult{View: "worktree", Generation: 17, PendingEmbeddings: 2, Results: []search.SymbolHit{}}, nil
	})
	if len(tools) != 4 {
		t.Fatal(len(tools))
	}
	for _, tool := range tools {
		if _, ok := tool.Execute(context.Background(), map[string]any{}); ok {
			t.Fatal("missing name accepted")
		}
		if _, ok := tool.Execute(context.Background(), map[string]any{"name": "Run", "limit": 1.5}); ok {
			t.Fatal("fractional limit accepted")
		}
		text, ok := tool.Execute(context.Background(), map[string]any{"name": "app::Run", "limit": float64(3), "json": true})
		var result search.SymbolResult
		if !ok || json.Unmarshal([]byte(text), &result) != nil || result.Generation != 17 || result.View != "worktree" || result.PendingEmbeddings != 2 || got.Name != "app::Run" || got.Method != tool.Name() || got.Limit != 3 {
			t.Fatalf("%+v %s", got, text)
		}
	}
}

func TestSymbolToolsFresh(t *testing.T) {
	for _, tool := range NewSymbolTools(func(ctx context.Context, _ search.SymbolRequest) (*search.SymbolResult, error) {
		if !daemon.Fresh(ctx) {
			t.Error("fresh was discarded before reaching symbol transport")
		}
		return &search.SymbolResult{}, nil
	}) {
		if _, ok := tool.Parameters()["properties"].(map[string]any)["fresh"]; !ok {
			t.Fatal("missing fresh schema")
		}
		if _, ok := tool.Execute(context.Background(), map[string]any{"name": "Target", "fresh": "yes"}); ok {
			t.Fatal("invalid fresh accepted")
		}
		if result, ok := tool.Execute(context.Background(), map[string]any{"name": "Target", "fresh": true}); !ok {
			t.Fatal(result)
		}
	}
}

func TestSymbolToolsTextIsDefault(t *testing.T) {
	var names []string
	tools := NewSymbolTools(func(_ context.Context, r search.SymbolRequest) (*search.SymbolResult, error) {
		names = append(names, r.Method+":"+r.Name)
		return &search.SymbolResult{View: "worktree", Generation: 17, Results: []search.SymbolHit{
			{ID: "secret-id", Name: "Caller", Type: graph.NodeFunction, FilePath: "a.go", Line: 4, Text: "Caller()", Resolved: true},
		}}, nil
	})
	for _, tool := range tools {
		names = nil
		props := tool.Parameters()["properties"].(map[string]any)
		for _, key := range []string{"json", "tests", "ids", "budget"} {
			if _, ok := props[key]; !ok {
				t.Fatalf("%s missing %s", tool.Name(), key)
			}
		}
		if _, ok := tool.Execute(context.Background(), map[string]any{"name": "Run", "json": "yes"}); ok {
			t.Fatal("invalid json accepted")
		}
		names = nil
		text, ok := tool.Execute(context.Background(), map[string]any{"name": "A, B"})
		if !ok {
			t.Fatal(text)
		}
		if strings.Contains(text, "secret-id") || strings.Contains(text, `"generation"`) {
			t.Fatalf("default text leaked json or ids: %s", text)
		}
		if !strings.Contains(text, tool.Name()+" A") || !strings.Contains(text, tool.Name()+" B") || !strings.Contains(text, "a.go:4  Caller  Caller()") {
			t.Fatalf("%s text = %s", tool.Name(), text)
		}
		var want string
		if tool.Name() == "find_symbol" {
			want = "find_symbol:A,find_symbol:B"
		} else {
			want = tool.Name() + ":A,find_symbol:A," + tool.Name() + ":B,find_symbol:B"
		}
		if strings.Join(names, ",") != want {
			t.Fatalf("calls %v, want %s", names, want)
		}
		jsonText, ok := tool.Execute(context.Background(), map[string]any{"name": "A,B", "json": true})
		if !ok {
			t.Fatal(jsonText)
		}
		var result search.SymbolResult
		if json.Unmarshal([]byte(jsonText), &result) != nil || len(result.Results) != 2 || strings.HasSuffix(jsonText, "\n") {
			t.Fatalf("json %s", jsonText)
		}
	}
}

func TestSymbolToolsRootsReadLinesAndRelativize(t *testing.T) {
	root := filepath.Join(t.TempDir(), "testing", "repo")
	file := filepath.Join(root, "pkg", "foo.go")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("package pkg\nfunc Foo() { return }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tools := NewSymbolTools(func(_ context.Context, r search.SymbolRequest) (*search.SymbolResult, error) {
		return &search.SymbolResult{View: "worktree", Generation: 3, Results: []search.SymbolHit{
			{ID: "secret-id", Name: "Use", Type: graph.NodeFunction, FilePath: file, Line: 2, Resolved: true},
		}}, nil
	}, root)
	for _, tool := range tools {
		if tool.Name() != "callers" {
			continue
		}
		text, ok := tool.Execute(context.Background(), map[string]any{"name": "Foo"})
		if !ok {
			t.Fatal(text)
		}
		if strings.Contains(text, "secret-id") || strings.Contains(text, root) || strings.Contains(text, "testing/repo") {
			t.Fatalf("id or absolute path leaked: %s", text)
		}
		if strings.Contains(text, "tests:") {
			t.Fatalf("parent directory named testing classified the file as a test: %s", text)
		}
		if !strings.Contains(text, "pkg/foo.go:2  Use  func Foo() { return }") {
			t.Fatalf("source line was not read: %s", text)
		}
		jsonText, ok := tool.Execute(context.Background(), map[string]any{"name": "Foo", "json": true})
		if !ok || strings.Contains(jsonText, "func Foo()") || !strings.Contains(jsonText, `"file_path":"`+file+`"`) {
			t.Fatalf("json changed shape: %s", jsonText)
		}
		return
	}
	t.Fatal("callers tool missing")
}
