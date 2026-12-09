package embedded

import (
	"context"
	"testing"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestSharedContributionsPublishWithSnapshot(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	node := func(id, path string) *graph.Node {
		return &graph.Node{ID: id, Name: id, Type: graph.NodeDirectory, FilePath: id, Properties: map[string]string{"contributor": path}}
	}
	batch := MainBatch{Shared: map[string][]*graph.Node{}, SharedEdges: map[string][]*graph.Edge{}}
	for _, path := range []string{"docs/a.txt", "docs/b.txt"} {
		batch.Shared[path] = []*graph.Node{node("docs", path), node("docs/child", path)}
		batch.SharedEdges[path] = []*graph.Edge{{ID: "hierarchy", SourceID: "docs", TargetID: "docs/child", Type: graph.EdgeContains}}
	}
	if err := s.PublishMain(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(ctx, func(old context.Context) error {
		for _, path := range []string{"docs/a.txt", "docs/b.txt"} {
			if err := s.PublishMain(ctx, MainBatch{Shared: map[string][]*graph.Node{path: nil}, SharedEdges: map[string][]*graph.Edge{path: nil}}); err != nil {
				return err
			}
			if path == "docs/a.txt" {
				n, err := s.GetNode(ctx, "docs")
				if err != nil || n.Properties["contributor"] != "docs/b.txt" {
					t.Fatalf("survivor: %+v %v", n, err)
				}
				es, err := s.GetEdges(ctx, "docs", graph.EdgeContains)
				if err != nil || len(es) != 1 || es[0].Properties[PropOwnerPath] != "docs/b.txt" {
					t.Fatalf("surviving hierarchy: %+v %v", es, err)
				}
			}
		}
		if _, err := s.GetNode(ctx, "docs"); err == nil {
			t.Fatal("last contributor deletion kept node")
		}
		n, err := s.GetNode(old, "docs")
		if err != nil || n.Properties["contributor"] != "docs/a.txt" {
			t.Fatalf("snapshot lost canonical contribution: %+v %v", n, err)
		}
		es, err := s.GetEdges(old, "docs", graph.EdgeContains)
		if err != nil || len(es) != 1 || es[0].Properties[PropOwnerPath] != "docs/a.txt" {
			t.Fatalf("snapshot lost hierarchy: %+v %v", es, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
