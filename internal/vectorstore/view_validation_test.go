package vectorstore

import (
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

func TestVectorViewValidatesPersistedText(t *testing.T) {
	vs, g, _ := setupTestVectorStore(t)
	ctx := context.Background()
	n := &graph.Node{ID: "doc", Name: "doc", Type: graph.NodeDocument, DocComment: "original content"}
	if err := g.AddNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := vs.IndexNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	check := func(n *graph.Node, want bool) {
		t.Helper()
		got, err := vs.VectorMatches(ctx, n)
		if err != nil || got != want {
			t.Fatalf("match=%v err=%v want=%v", got, err, want)
		}
	}
	check(n, true)
	changed := *n
	changed.DocComment = "changed content"
	check(&changed, false)
	check(&graph.Node{ID: "unknown", Type: graph.NodeDocument}, false)
	if err := vs.Save(); err != nil {
		t.Fatal(err)
	}
	if err := vs.Detach(); err != nil {
		t.Fatal(err)
	}
	check(n, true)
	check(&changed, false)
}
