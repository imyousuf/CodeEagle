package search_test

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func scriptCallersStore(tb testing.TB) *embedded.BranchStore {
	tb.Helper()
	f, _ := synthrepo.ScriptCallersMonorepo()
	s, err := embedded.NewBranchStore(tb.TempDir(), "main", []string{"main"})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { s.Close() })
	nodes := map[string][]*graph.Node{}
	ids := map[string]string{}
	for _, n := range f.Nodes {
		old := n.ID
		n.ID = graph.NewNodeID("script-fixture", old, old)
		ids[old] = n.ID
		nodes[n.FilePath] = append(nodes[n.FilePath], n)
	}
	ctx := context.Background()
	for _, file := range f.Paths {
		bindings := parsecache.CallSiteBindings(file, f.Sites[file])
		refs := make([]embedded.FileIndexEntry, len(bindings))
		for i, b := range bindings {
			refs[i] = embedded.FileIndexEntry(b)
			refs[i].NodeID = ids[b.NodeID]
		}
		if err := s.ReplaceFileWithReferences(ctx, file, nodes[file], nil, refs); err != nil {
			tb.Fatal(err)
		}
	}
	return s
}

func check150Callers(tb testing.TB, s *embedded.BranchStore) {
	tb.Helper()
	r, err := search.Symbols(context.Background(), s, search.SymbolRequest{Method: "callers", Name: "get_db_session", Limit: 200})
	if err != nil {
		tb.Fatal(err)
	}
	if len(r.Results) != 150 {
		tb.Fatalf("callers=%d want150", len(r.Results))
	}
	for _, h := range r.Results {
		if !h.Resolved || h.TargetID != graph.NewNodeID("script-fixture", "backend/s00/lib/impl.py:Function", "backend/s00/lib/impl.py:Function") {
			tb.Fatalf("caller=%+v", h)
		}
	}
}

func materialize150Callers(tb testing.TB, s *embedded.BranchStore) {
	tb.Helper()
	refs, err := s.ReferencesTo(context.Background(), "get_db_session")
	if err != nil {
		tb.Fatal(err)
	}
	target := graph.NewNodeID("script-fixture", "backend/s00/lib/impl.py:Function", "backend/s00/lib/impl.py:Function")
	for _, ref := range refs {
		if ref.Kind != "call" {
			continue
		}
		source := ref.NodeID
		e := &graph.Edge{ID: graph.NewNodeID("Calls", source, target), Type: graph.EdgeCalls, SourceID: source, TargetID: target, Properties: map[string]string{"owner_path": ref.FilePath, "confidence": "static", "lines": "3", "callee": "get_db_session"}}
		if err := s.AddEdge(context.Background(), e); err != nil {
			tb.Fatal(err)
		}
	}
}

func TestCallers150FilesIn30kRepository(t *testing.T) {
	s := scriptCallersStore(t)
	start := time.Now()
	check150Callers(t, s)
	t.Logf("cold direct callers query, 150 files in 30k repo: %s", time.Since(start))
	materialize150Callers(t, s)
	start = time.Now()
	check150Callers(t, s)
	t.Logf("materialized direct callers query: %s", time.Since(start))
}

func BenchmarkCallers150FilesIn30kRepository(b *testing.B) {
	s := scriptCallersStore(b)
	for _, phase := range []string{"fallback", "materialized"} {
		if phase == "materialized" {
			materialize150Callers(b, s)
		}
		b.Run(phase, func(b *testing.B) {
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				check150Callers(b, s)
			}
			b.StopTimer()
			runtime.GC()
			runtime.ReadMemStats(&after)
			retained := uint64(0)
			if after.HeapAlloc > before.HeapAlloc {
				retained = after.HeapAlloc - before.HeapAlloc
			}
			b.ReportMetric(float64(retained), "retained-B")
		})
	}
}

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
