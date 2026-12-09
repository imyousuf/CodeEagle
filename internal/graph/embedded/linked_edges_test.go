package embedded

import (
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

func TestReplaceLinkedEdgesPreservesParserAndRollsBack(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	parser := &graph.Edge{ID: "parser", SourceID: "a", TargetID: "b", Type: graph.EdgeCalls, Properties: map[string]string{PropOwnerPath: "a.go"}}
	if err := s.AddEdge(ctx, parser); err != nil {
		t.Fatal(err)
	}
	linked := &graph.Edge{ID: "linked", SourceID: "a", TargetID: "c", Type: graph.EdgeCalls, Properties: map[string]string{"linker_lane": "foreground"}}
	if err := s.ReplaceLinkedEdges(ctx, "a.go", []*graph.Edge{linked}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceLinkedEdges(ctx, "a.go", []*graph.Edge{nil}); err == nil {
		t.Fatal("expected validation error")
	}
	es, err := s.OwnedEdges(ctx, "a.go")
	if err != nil || len(es) != 2 {
		t.Fatalf("rollback %v %v", es, err)
	}
	if err := s.ReplaceLinkedEdges(ctx, "a.go", nil); err != nil {
		t.Fatal(err)
	}
	es, err = s.OwnedEdges(ctx, "a.go")
	if err != nil || len(es) != 1 || es[0].ID != "parser" {
		t.Fatalf("parser %v %v", es, err)
	}
	if linked.Properties[PropOwnerPath] != "" {
		t.Fatal("mutated caller edge")
	}
}
