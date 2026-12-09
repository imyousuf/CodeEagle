package vectorstore_test

import (
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

func TestEmbeddingCacheSurvivesDeleteSaveAndReopen(t *testing.T) {
	ctx := context.Background()
	n := &graph.Node{ID: "doc", Type: graph.NodeDocument, Name: "note", DocComment: "content that will be restored"}
	g := newMemGraph(n)
	paths := newPaths(t)
	first := newFakeEmbedder()
	vs := openStore(t, g, first, paths)
	if err := vs.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if err := vs.RemoveNode(ctx, n.ID); err != nil {
		t.Fatal(err)
	}
	mustSaveClose(t, vs)
	next := newFakeEmbedder()
	vs = reopen(t, g, next, paths)
	if err := vs.IndexNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	if next.embedded() != 0 {
		t.Fatal("reopened store missed durable cache for restored text")
	}
	if vs.Len() != 1 {
		t.Fatal("cache hit did not republish vector")
	}
}
