package embedded

import (
	"context"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestMaskedViewCacheUsesSnapshotGeneration(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"feature", "main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AddNode(ctx, &graph.Node{ID: "main", FilePath: "main.go", Type: graph.NodeFunction}); err != nil {
		t.Fatal(err)
	}
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{}}
	store := layers.NewStore(s.LayerStorage())
	meta, err := store.Replace(ctx, m, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(ctx, func(old context.Context) error {
		first, err := s.layerView(old)
		if err != nil {
			return err
		}
		again, err := s.layerView(old)
		if err != nil {
			return err
		}
		if first != again {
			t.Fatal("same generation rebuilt view")
		}
		if _, err := s.Stats(old); err != nil {
			return err
		}
		nodes, err := s.QueryNodes(old, graph.NodeFilter{})
		if err != nil {
			return err
		}
		nodes[0].Name = "mutated"
		nodes[0].Properties["caller"] = "mutated"
		clean, err := s.QueryNodes(old, graph.NodeFilter{})
		if err != nil {
			return err
		}
		if clean[0].Name == "mutated" || clean[0].Properties["caller"] != "" {
			t.Fatal("snapshot cache exposed mutable nodes")
		}
		point, err := s.GetNode(old, "main")
		if err != nil {
			return err
		}
		point.Properties["caller"] = "mutated"
		againPoint, err := s.GetNode(old, "main")
		if err != nil {
			return err
		}
		if againPoint.Properties["caller"] != "" {
			t.Fatal("point cache exposed mutable node")
		}
		m.Files["main.go"] = layers.File{Deleted: true}
		if _, err := store.Replace(ctx, m, meta.Generation); err != nil {
			return err
		}
		if _, err := s.GetNode(ctx, "main"); err == nil {
			t.Fatal("new snapshot exposed masked main")
		}
		if _, err := s.GetNode(old, "main"); err != nil {
			return err
		}
		last, err := s.layerView(old)
		if last != first {
			t.Fatal("old snapshot cache replaced")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
