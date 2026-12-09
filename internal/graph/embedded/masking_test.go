package embedded

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Watch finishes model-free queue bookkeeping after its watch context is
// cancelled. Existing unlayered read semantics deliberately permit this.
func TestUnlayeredReadsAfterWatchCancellation(t *testing.T) {
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AddNode(context.Background(), &graph.Node{ID: "test", Name: "test", Type: graph.NodeFunction}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	nodes, err := s.QueryNodes(ctx, graph.NodeFilter{})
	if err != nil || len(nodes) != 1 {
		t.Fatalf("cancelled legacy read: %v %v", nodes, err)
	}
	if _, err := s.GetNode(ctx, "test"); err != nil {
		t.Fatal(err)
	}
}

func TestManifestMasksEveryReadBeforeFiltering(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(filepath.Join(t.TempDir(), "db"), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	nodes := []*graph.Node{{ID: "abcdef-old", Type: graph.NodeFunction, Name: "Old", FilePath: "a.go"}, {ID: "abcdef-kept", Type: graph.NodeFunction, Name: "Kept", FilePath: "b.go"}, {ID: "derived", Type: graph.NodeService, Name: "Service"}}
	for _, n := range nodes {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []*graph.Edge{{ID: "owned", Type: graph.EdgeCalls, SourceID: "abcdef-old", TargetID: "abcdef-kept", Properties: map[string]string{PropOwnerPath: "a.go"}}, {ID: "target-deleted", Type: graph.EdgeCalls, SourceID: "abcdef-kept", TargetID: "abcdef-old", Properties: map[string]string{PropOwnerPath: "b.go"}}} {
		if err := s.AddEdge(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	backend := s.LayerStorage()
	store := layers.NewStore(backend)
	f := layers.File{Blob: "blob", ParserVersion: "test/v1", ConfigHash: "config"}
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{"a.go": f}}
	key := layers.CacheKey(m.Metadata, "a.go", f)
	if err := backend.Cache().Put(ctx, key, &parsecache.Entry{FilePath: "a.go", Nodes: []*graph.Node{{ID: "abcdef-new", Type: graph.NodeVariable, Name: "New", FilePath: "a.go"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	v := s.View("feature", []string{"feature", "main"})
	if _, err := v.GetNode(ctx, "abcdef-old"); err == nil {
		t.Fatal("masked node leaked")
	}
	found, err := v.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeFunction})
	if err != nil || len(found) != 1 || found[0].Name != "Kept" {
		t.Fatalf("filter leaked: %+v %v", found, err)
	}
	pref, err := v.ResolvePrefix(ctx, "abcdef", 10)
	if err != nil || len(pref) != 2 {
		t.Fatalf("prefix leaked: %+v %v", pref, err)
	}
	for _, id := range []string{"abcdef-old", "abcdef-kept"} {
		edges, err := v.GetEdges(ctx, id, "")
		if err != nil || len(edges) != 0 {
			t.Fatalf("edges leaked: %v %v", edges, err)
		}
		ns, err := v.GetNeighbors(ctx, id, "", graph.Both)
		if err != nil || len(ns) != 0 {
			t.Fatalf("neighbors leaked: %v %v", ns, err)
		}
	}
	stats, err := v.Stats(ctx)
	if err != nil || stats.NodeCount != 3 || stats.EdgeCount != 0 {
		t.Fatalf("stats: %+v %v", stats, err)
	}
	n, err := v.GetNode(ctx, "derived")
	if err != nil || n.Properties["approximate"] != "true" {
		t.Fatalf("derived: %+v %v", n, err)
	}
	n, _ = s.GetNode(ctx, "derived")
	if n.Properties["approximate"] != "" {
		t.Fatal("main marked approximate")
	}
	// Dirty tombstones override the committed file, even when its ID changed.
	dirty := layers.Manifest{Metadata: layers.Metadata{Scope: "@w/repo/view", RepositoryID: "repo"}, Files: map[string]layers.File{"a.go": {Deleted: true}}}
	if _, err := store.Replace(ctx, dirty, 0); err != nil {
		t.Fatal(err)
	}
	d := s.View(dirty.Scope, []string{dirty.Scope, "feature", "main"})
	if _, err := d.GetNode(ctx, "abcdef-new"); err == nil {
		t.Fatal("dirty tombstone ignored")
	}
}
