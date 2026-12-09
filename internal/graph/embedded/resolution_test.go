package embedded

import (
	"context"
	"fmt"
	daemonlayers "github.com/imyousuf/CodeEagle/internal/daemon/layers"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

func resolutionFixture(t testing.TB, count int) (*BranchStore, *BranchStore) {
	t.Helper()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ctx := context.Background()
	target := &graph.Node{ID: "target", Name: "Target", Type: graph.NodeFunction, FilePath: "p/target.go", Language: "go", Package: "p"}
	if err := s.AddNode(ctx, target); err != nil {
		t.Fatal(err)
	}
	backend := s.LayerStorage()
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{}}
	for i := 0; i < count; i++ {
		path := fmt.Sprintf("p/caller%d.go", i)
		f := layers.File{Blob: fmt.Sprint(i), ParserVersion: "go/v1", ConfigHash: "test"}
		m.Files[path] = f
		n := &graph.Node{ID: fmt.Sprintf("caller%d", i), Name: fmt.Sprintf("Caller%d", i), Type: graph.NodeFunction, FilePath: path, Language: "go", Package: "p"}
		// Evidence is intentionally absent from the mutable property.
		entry := &parsecache.Entry{FilePath: path, Nodes: []*graph.Node{n}, References: []parsecache.Binding{{Name: "Target", FilePath: path, NodeID: n.ID, Kind: "unresolved_calls"}}}
		if err := backend.Cache().Put(ctx, layers.CacheKey(m.Metadata, path, f), entry); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := layers.NewStore(backend).Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	return s, s.View("feature", []string{"feature", "main"})
}

func TestResolvedEdgesSnapshotAndCache(t *testing.T) {
	s, v := resolutionFixture(t, 2)
	ctx := context.Background()
	check := func(ctx context.Context, want int) {
		t.Helper()
		es, err := v.GetEdges(ctx, "target", graph.EdgeCalls)
		if err != nil || len(es) != want {
			t.Fatalf("calls %v: %v want %d", es, err, want)
		}
	}
	check(ctx, 2)
	es, _ := v.GetEdges(ctx, "caller0", graph.EdgeCalls)
	es[0].Properties["owner_path"] = "corrupt"
	es, _ = v.GetEdges(ctx, "caller0", graph.EdgeCalls)
	if es[0].Properties["owner_path"] != "p/caller0.go" {
		t.Fatal("cache mutated")
	}
	if err := v.Snapshot(ctx, func(old context.Context) error {
		check(old, 2)
		if err := s.DeleteByFile(ctx, "p/target.go"); err != nil {
			return err
		}
		check(ctx, 0)
		check(old, 2)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A new main generation revives calls without changing the layer.
	if err := s.AddNode(ctx, &graph.Node{ID: "target", Name: "Target", Type: graph.NodeFunction, FilePath: "p/new.go", Package: "p", Language: "go"}); err != nil {
		t.Fatal(err)
	}
	check(ctx, 2)
	ns, err := v.GetNeighbors(ctx, "target", graph.EdgeCalls, graph.Incoming)
	if err != nil || len(ns) != 2 {
		t.Fatalf("neighbors %v %v", ns, err)
	}
	stats, err := v.Stats(ctx)
	if err != nil || stats.EdgeCount != 2 {
		t.Fatalf("stats %+v %v", stats, err)
	}
	physical, err := s.PhysicalView("feature", []string{"feature"}).Stats(ctx)
	if err != nil || physical.EdgeCount != 0 {
		t.Fatalf("persisted layer edges %+v %v", physical, err)
	}
	manifests := layers.NewStore(s.LayerStorage())
	m, err := manifests.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	m.Files["p/caller0.go"] = layers.File{Deleted: true}
	if err := v.Snapshot(ctx, func(old context.Context) error {
		check(old, 2)
		if _, err := manifests.Replace(ctx, m, m.Generation); err != nil {
			return err
		}
		check(ctx, 1)
		check(old, 2)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkLayerResolution(b *testing.B) {
	for _, count := range []int{140, 1800} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			_, v := resolutionFixture(b, count)
			ctx := context.Background()
			if _, err := v.GetEdges(ctx, "caller0", graph.EdgeCalls); err != nil {
				b.Fatal(err)
			}
			b.Run("Resolve", func(b *testing.B) {
				for b.Loop() {
					// Keep parsed layer indexes warm, but rebuild the resolved edge set.
					v.layerRuntime.edges = daemonlayers.EdgeCache{}
					es, err := v.GetEdges(ctx, "target", graph.EdgeCalls)
					if err != nil || len(es) != count {
						b.Fatalf("resolve %d %v", len(es), err)
					}
				}
			})
			b.Run("CachedGetEdges", func(b *testing.B) {
				for b.Loop() {
					es, err := v.GetEdges(ctx, "caller0", graph.EdgeCalls)
					if err != nil || len(es) != 1 {
						b.Fatalf("cached %d %v", len(es), err)
					}
				}
			})
		})
	}
}
