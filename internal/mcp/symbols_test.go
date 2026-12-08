package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/search"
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
		text, ok := tool.Execute(context.Background(), map[string]any{"name": "app::Run", "limit": float64(3)})
		var result search.SymbolResult
		if !ok || json.Unmarshal([]byte(text), &result) != nil || result.Generation != 17 || result.View != "worktree" || result.PendingEmbeddings != 2 || got.Name != "app::Run" || got.Method != tool.Name() || got.Limit != 3 {
			t.Fatalf("%+v %s", got, text)
		}
	}
}
