package search_test

import (
	"context"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestIndexedSymbolsReferencesAndRelationships(t *testing.T) {
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	nodes := []*graph.Node{
		{ID: "target", Name: "Run", QualifiedName: "app::Run", Type: graph.NodeFunction, FilePath: "run.go"},
		{ID: "caller", Name: "Caller", Type: graph.NodeFunction, FilePath: "caller.go", Properties: map[string]string{"unresolved_calls": "Run,Missing"}},
		{ID: "interface", Name: "Runner", Type: graph.NodeInterface, FilePath: "api.go"},
		{ID: "impl", Name: "Worker", Type: graph.NodeStruct, FilePath: "worker.go"},
	}
	for _, n := range nodes {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []*graph.Edge{{ID: "call", SourceID: "caller", TargetID: "target", Type: graph.EdgeCalls}, {ID: "implements", SourceID: "impl", TargetID: "interface", Type: graph.EdgeImplements}} {
		if err := s.AddEdge(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		method, name, id string
		count            int
	}{{"find_symbol", "app::Run", "target", 1}, {"callers", "Run", "caller", 1}, {"impls", "Runner", "impl", 1}, {"refs", "Missing", "caller", 1}, {"refs", "Run", "caller", 2}} {
		r, err := search.Symbols(ctx, s, search.SymbolRequest{Method: tc.method, Name: tc.name})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Results) != tc.count || r.Results[0].ID != tc.id || r.Generation != 6 {
			t.Fatalf("%+v: %+v", tc, r)
		}
	}
	branch := s.View("feature", []string{"feature", "main"})
	if err := branch.AddNode(ctx, &graph.Node{ID: "target", Name: "Renamed", Type: graph.NodeFunction, FilePath: "run.go"}); err != nil {
		t.Fatal(err)
	}
	if err := branch.AddNode(ctx, &graph.Node{ID: "caller", Name: "Caller", Type: graph.NodeFunction, FilePath: "caller.go"}); err != nil {
		t.Fatal(err)
	}
	r, err := search.Symbols(ctx, branch, search.SymbolRequest{Method: "find_symbol", Name: "Run"})
	if err != nil || len(r.Results) != 0 {
		t.Fatalf("shadowed symbol leaked %+v %v", r, err)
	}
	r, err = search.Symbols(ctx, branch, search.SymbolRequest{Method: "refs", Name: "Missing"})
	if err != nil || len(r.Results) != 0 {
		t.Fatalf("shadowed reference leaked %+v %v", r, err)
	}
}
