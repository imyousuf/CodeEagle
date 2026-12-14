package codeverbs

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type scanGuard struct {
	*embedded.BranchStore
	visits    int
	scans     int
	edgeReads int
}

func (s *scanGuard) GetEdges(ctx context.Context, id string, typ graph.EdgeType) ([]*graph.Edge, error) {
	s.edgeReads++
	return s.BranchStore.GetEdges(ctx, id, typ)
}

// Common prose must not decode every name match or read its edges before
// rankWhere gets a chance to apply its bounded candidate selection.
func TestWhereCommonWordScanGuard(t *testing.T) {
	ctx := context.Background()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	const count = 3000
	nodes := make([]*graph.Node, count)
	for i := range nodes {
		nodes[i] = &graph.Node{ID: fmt.Sprintf("n%05d", i), Name: "Error", Type: graph.NodeFunction, FilePath: "errors.go"}
	}
	if err := s.ReplaceFile(ctx, "errors.go", nodes, nil); err != nil {
		t.Fatal(err)
	}
	visits := 0
	ctx = embedded.WithLookupObserver(ctx, func(scope string) {
		if scope == "main" {
			visits++
		}
	})
	guard := &scanGuard{BranchStore: s}
	raw, err := json.Marshal(WhereRequest{Question: "error"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handleWhere(ctx, guard, raw); err != nil {
		t.Fatal(err)
	}
	if visits >= count || guard.edgeReads >= count {
		t.Fatalf("common-word request visited %d main nodes and read edges %d times for %d matching nodes", visits, guard.edgeReads, count)
	}
	if guard.scans != 0 {
		t.Fatalf("attempted %d whole-scope queries", guard.scans)
	}
	// The daemon presents main through a view even when the branch diff is
	// empty. Its vector mask must preserve the keyword-only capability.
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{}}
	if _, err := layers.NewStore(s.LayerStorage()).Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	visits = 0
	view := s.View("feature", []string{"feature", "main"})
	if _, err := handleWhere(ctx, view, raw); err != nil {
		t.Fatal(err)
	}
	if visits > 200 {
		t.Fatalf("empty layer decoded %d main nodes for a 40-result prepass", visits)
	}
}

func (s *scanGuard) QueryNodes(ctx context.Context, f graph.NodeFilter) ([]*graph.Node, error) {
	if f.Type == "" && f.FilePath == "" && f.Package == "" && f.NamePattern == "" && len(f.Properties) == 0 {
		s.scans++
		return nil, fmt.Errorf("unindexed query")
	}
	ns, err := s.BranchStore.QueryNodes(ctx, f)
	s.visits += len(ns)
	return ns, err
}
func TestCodeVerbScanGuard(t *testing.T) {
	ctx := context.Background()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < 100; i++ {
		p := fmt.Sprintf("p%d/a.go", i)
		if err := s.ReplaceFile(ctx, p, []*graph.Node{{ID: fmt.Sprintf("n%d", i), Name: fmt.Sprintf("Name%d", i), Type: graph.NodeFunction, FilePath: p, Package: fmt.Sprintf("p%d", i)}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("main", func(t *testing.T) { assertCodeVerbScanGuard(t, ctx, s) })
	f := layers.File{Blob: "blob", ParserVersion: "test", ConfigHash: "cfg"}
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{"p0/a.go": f}}
	n := &graph.Node{ID: "n0", Name: "Name0", Type: graph.NodeFunction, FilePath: "p0/a.go", Package: "p0"}
	if err := s.LayerStorage().Cache().Put(ctx, layers.CacheKey(m.Metadata, "p0/a.go", f), &parsecache.Entry{FilePath: "p0/a.go", Nodes: []*graph.Node{n}}); err != nil {
		t.Fatal(err)
	}
	if _, err := layers.NewStore(s.LayerStorage()).Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	builds := 0
	ctx = layers.WithIndexBuildObserver(ctx, func(string) { builds++ })
	view := s.View("feature", []string{"feature", "main"})
	t.Run("cold-layer", func(t *testing.T) { assertCodeVerbScanGuard(t, ctx, view) })
	t.Run("warm-layer", func(t *testing.T) { assertCodeVerbScanGuard(t, ctx, view) })
	if builds != 1 {
		t.Fatalf("layer built %d times", builds)
	}
}

func assertCodeVerbScanGuard(t *testing.T, ctx context.Context, s *embedded.BranchStore) {
	t.Helper()
	t.Run("deferred-verb-lookups", func(t *testing.T) {
		visits := 0
		ctx := embedded.WithLookupObserver(ctx, func(scope string) {
			if scope == "main" {
				visits++
			}
		})
		for _, query := range []func() ([]*graph.Node, error){
			func() ([]*graph.Node, error) { return s.NodesNamed(ctx, "Name2") },
			func() ([]*graph.Node, error) { return s.NodesUnder(ctx, "p2", false) },
			func() ([]*graph.Node, error) { return s.QueryNodes(ctx, graph.NodeFilter{NamePattern: "Name2"}) },
		} {
			ns, err := query()
			if err != nil || len(ns) != 1 || ns[0].ID != "n2" {
				t.Fatalf("lookup: %v %v", ns, err)
			}
		}
		c, err := s.KeywordCandidates(ctx, []string{"name20"})
		if err != nil || c.Scanned != 100 || len(c.Names) != 1 || c.Names[0].ID != "n20" {
			t.Fatalf("keyword candidates: %+v %v", c, err)
		}
		if visits > 20 {
			t.Fatalf("lookup main visits %d", visits)
		}
	})
	for _, method := range []string{"def", "outline", "explain", "pkg", "config", "impact", "flow", "where", "tests"} {
		t.Run(method, func(t *testing.T) {
			mainVisits := 0
			ctx := embedded.WithLookupObserver(ctx, func(scope string) {
				if scope == "main" {
					mainVisits++
				}
			})
			guarded := &scanGuard{BranchStore: s}
			target := "Name0"
			if method == "outline" {
				target = "p0/a.go"
			}
			if method == "pkg" {
				target = "p0"
			}
			raw, _ := json.Marshal(map[string]any{"target": target})
			v, _ := Lookup(method)
			if _, err := v.Handle(ctx, guarded, raw); err != nil {
				t.Fatal(err)
			}
			if guarded.scans != 0 {
				t.Fatalf("attempted %d whole-scope queries (including swallowed errors)", guarded.scans)
			}
			if guarded.visits >= 100 {
				t.Fatalf("visited whole graph: %d", guarded.visits)
			}
			if mainVisits >= 100 {
				t.Fatalf("main visits %d", mainVisits)
			}
		})
	}
	for _, method := range []string{"callers", "refs", "impls"} {
		t.Run(method, func(t *testing.T) {
			visits := 0
			ctx := embedded.WithLookupObserver(ctx, func(scope string) {
				if scope == "main" {
					visits++
				}
			})
			if _, err := search.Symbols(ctx, s, search.SymbolRequest{Method: method, Name: "Name0"}); err != nil {
				t.Fatal(err)
			}
			if visits >= 100 {
				t.Fatalf("main visits %d", visits)
			}
		})
	}
}
