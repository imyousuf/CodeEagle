package embedded_test

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

// Complements graphtest's single-scope contract with ordered overlay reads.
func scopeFixture(t *testing.T) (*embedded.BranchStore, *embedded.BranchStore) {
	t.Helper()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, n := range []*graph.Node{
		{ID: "abcd0001", Type: graph.NodeFunction, Name: "Old", FilePath: "old.go", Package: "old", Language: "go", Exported: true, Properties: map[string]string{"version": "old"}},
		{ID: "abcd0002", Type: graph.NodeFunction, Name: "Fallback", FilePath: "keep.go"},
	} {
		if err := s.AddNode(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}
	b := s.View("feature", []string{"feature", "main"})
	if err := b.AddNode(context.Background(), &graph.Node{ID: "abcd0001", Type: graph.NodeMethod, Name: "New", FilePath: "new.go", Package: "new", Language: "python"}); err != nil {
		t.Fatal(err)
	}
	return s, b
}

func TestMultiScopeFallbackAndPrecedence(t *testing.T) {
	main, b := scopeFixture(t)
	ctx := context.Background()
	for _, tc := range []struct {
		s        *embedded.BranchStore
		id, name string
	}{{main, "abcd0001", "Old"}, {b, "abcd0001", "New"}, {b, "abcd0002", "Fallback"}} {
		n, err := tc.s.GetNode(ctx, tc.id)
		if err != nil {
			t.Fatal(err)
		}
		if n.Name != tc.name {
			t.Errorf("name=%s want %s", n.Name, tc.name)
		}
	}
	ns, err := b.QueryNodes(ctx, graph.NodeFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ns) != 2 {
		t.Fatalf("got %d nodes, want 2", len(ns))
	}
	for _, n := range ns {
		if n.Name == "Old" {
			t.Error("shadowed main node leaked")
		}
	}
	dirty := b.View("dirty", []string{"dirty", "feature", "main"})
	if err := dirty.AddNode(ctx, &graph.Node{ID: "abcd0001", Type: graph.NodeFunction, Name: "Dirty"}); err != nil {
		t.Fatal(err)
	}
	n, err := dirty.GetNode(ctx, "abcd0001")
	if err != nil {
		t.Fatal(err)
	}
	if n.Name != "Dirty" {
		t.Fatal(n)
	}
}

func TestMultiScopeShadowBeforeFilters(t *testing.T) {
	_, b := scopeFixture(t)
	// Exercise the layer replacement for the old materialized overlay. The
	// no-manifest search behavior remains pinned by its characterization suite.
	ctx := context.Background()
	n, err := b.GetNode(ctx, "abcd0001")
	if err != nil {
		t.Fatal(err)
	}
	bk := b.LayerStorage()
	file := layers.File{Blob: "blob", ParserVersion: "test/v1", ConfigHash: "cfg"}
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{"new.go": file, "old.go": {Deleted: true}}}
	if err := bk.Cache().Put(ctx, layers.CacheKey(m.Metadata, "new.go", file), &parsecache.Entry{FilePath: "new.go", Nodes: []*graph.Node{n}}); err != nil {
		t.Fatal(err)
	}
	if _, err := layers.NewStore(bk).Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	exported := true
	for name, f := range map[string]graph.NodeFilter{
		"exported": {Exported: &exported}, "properties": {Properties: map[string]string{"version": "old"}},
		"name": {NamePattern: "Old"}, "predicate": {NameMatch: func(s string) bool { return s == "Old" }},
		"type": {Type: graph.NodeFunction}, "file": {FilePath: "old.go"}, "package": {Package: "old"}, "language": {Language: "go"},
	} {
		t.Run(name, func(t *testing.T) {
			ns, err := b.QueryNodes(context.Background(), f)
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range ns {
				if n.ID == "abcd0001" {
					t.Errorf("lower version passed filter: %+v", n)
				}
			}
		})
	}
}

func TestMultiScopePrefixLimitAfterShadowing(t *testing.T) {
	_, b := scopeFixture(t)
	for _, limit := range []int{1, 2, 10} {
		ns, err := b.ResolvePrefix(context.Background(), "abcd", limit)
		if err != nil {
			t.Fatal(err)
		}
		want := 2
		if limit < want {
			want = limit
		}
		if len(ns) != want {
			t.Fatalf("limit %d: got %d want %d", limit, len(ns), want)
		}
		seen := map[string]bool{}
		for _, n := range ns {
			if seen[n.ID] || n.Name == "Old" {
				t.Errorf("duplicate or shadowed result: %+v", n)
			}
			seen[n.ID] = true
		}
	}
}

func TestMultiScopeEdgeFallback(t *testing.T) {
	main, b := scopeFixture(t)
	ctx := context.Background()
	e := &graph.Edge{ID: "call", Type: graph.EdgeCalls, SourceID: "abcd0001", TargetID: "abcd0002"}
	if err := main.AddEdge(ctx, e); err != nil {
		t.Fatal(err)
	}
	es, err := b.GetEdges(ctx, e.SourceID, graph.EdgeCalls)
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 1 || es[0].ID != e.ID {
		t.Fatalf("fallback edges: %+v", es)
	}
	ns, err := b.GetNeighbors(ctx, e.TargetID, graph.EdgeCalls, graph.Incoming)
	if err != nil {
		t.Fatal(err)
	}
	if len(ns) != 1 || ns[0].Name != "New" {
		t.Fatalf("neighbors must resolve in view: %+v", ns)
	}
}
