package search

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

func TestAggregateEmptyLayerDegreesMatchVisibleEdges(t *testing.T) {
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for _, id := range []string{"a", "b"} {
		if err := s.AddNode(ctx, &graph.Node{ID: id, Name: "ErrorHandler", Type: graph.NodeFunction}); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []*graph.Edge{{ID: "visible", SourceID: "a", TargetID: "b", Type: graph.EdgeCalls}, {ID: "dangling", SourceID: "b", TargetID: "missing", Type: graph.EdgeCalls}} {
		if err := s.AddEdge(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{}}
	if _, err := layers.NewStore(s.LayerStorage()).Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	v := s.View("feature", []string{"feature", "main"})
	opts := HybridOptions{Limit: 10, Boost: CodeNodeTypes}
	want, err := kitsearch.Hybrid(ctx, whereScanOracle{v}, &keywordOnlyVectors{}, "error", opts)
	if err != nil {
		t.Fatal(err)
	}
	got, err := hybridPrepass(ctx, v, &keywordOnlyVectors{}, "error", opts)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(want)
	b, _ := json.Marshal(got)
	if string(a) != string(b) {
		t.Fatalf("got %s\nwant %s", b, a)
	}
}

// Physical multi-scope keyword acquisition has a query-dependent denominator:
// an unmatched higher-scope version does not hide a matching lower version.
// Layer views instead use visible ID cardinality. Keep this distinction in
// the oracle before composing aggregate columns across scopes.
func TestPhysicalScopeKeywordCardinalityDependsOnMatches(t *testing.T) {
	ctx := context.Background()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AddNode(ctx, &graph.Node{ID: "same", Name: "Lower", Type: graph.NodeFunction, Package: "lower"}); err != nil {
		t.Fatal(err)
	}
	higher := s.View("branch", []string{"branch"})
	if err := higher.AddNode(ctx, &graph.Node{ID: "same", Name: "Upper", Type: graph.NodeFunction, Package: "upper"}); err != nil {
		t.Fatal(err)
	}
	view := s.View("branch", []string{"branch", "main"})
	for _, tc := range []struct {
		term  string
		count int
		name  string
	}{{"upper", 1, "Upper"}, {"lower", 2, "Lower"}, {"absent", 2, ""}} {
		got, err := view.KeywordCandidates(ctx, []string{tc.term})
		if err != nil {
			t.Fatal(err)
		}
		if got.Scanned != tc.count {
			t.Fatalf("%s: count %d want %d", tc.term, got.Scanned, tc.count)
		}
		if tc.name != "" && (len(got.Names) != 1 || got.Names[0].Name != tc.name) {
			t.Fatalf("%s: names %+v", tc.term, got.Names)
		}
		want, err := kitsearch.Hybrid(ctx, whereScanOracle{view}, &keywordOnlyVectors{}, tc.term, HybridOptions{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		actual, err := hybridPrepass(ctx, view, &keywordOnlyVectors{}, tc.term, HybridOptions{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		a, _ := json.Marshal(want)
		b, _ := json.Marshal(actual)
		if string(a) != string(b) {
			t.Fatalf("%s: got %s want %s", tc.term, b, a)
		}
	}
}

func TestPhysicalScopeAggregateMatchesKit(t *testing.T) {
	ctx := context.Background()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < 600; i++ {
		n := &graph.Node{ID: fmt.Sprintf("n%04d", i), Name: "LowerError", Type: graph.NodeFunction, Package: "lower", FilePath: fmt.Sprintf("p/f%d.go", i)}
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	branch := s.View("feature", []string{"feature"})
	for i := 0; i < 12; i++ {
		n := &graph.Node{ID: fmt.Sprintf("n%04d", i), Name: "UpperFailure", Type: graph.NodeMethod, Package: "upper", FilePath: fmt.Sprintf("p/f%d.go", i)}
		if err := branch.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := branch.AddEdge(ctx, &graph.Edge{ID: "branch-edge", SourceID: "n0000", TargetID: "n0500", Type: graph.EdgeCalls}); err != nil {
		t.Fatal(err)
	}
	view := s.View("feature", []string{"feature", "main"})
	builds, reads := 0, 0
	observed := embedded.WithAggregateBuildObserver(ctx, func(string) { builds++ })
	observed = embedded.WithLookupObserver(observed, func(scope string) {
		if scope == "main" {
			reads++
		}
	})
	for repeat := 0; repeat < 2; repeat++ {
		for _, query := range []string{"upper", "lower", "error failure", "upper lower", "failure lower", "missing"} {
			for _, opts := range []HybridOptions{{Limit: 7, Boost: CodeNodeTypes}, {Limit: 7, Embeddable: func(t graph.NodeType) bool { return t == graph.NodeFunction }}} {
				want, err := kitsearch.Hybrid(ctx, whereScanOracle{view}, &keywordOnlyVectors{}, query, opts)
				if err != nil {
					t.Fatal(err)
				}
				reads = 0
				got, supported, err := aggregatePrepass(observed, view, query, opts)
				if err != nil || !supported {
					t.Fatalf("supported=%t err=%v", supported, err)
				}
				a, _ := json.Marshal(want)
				b, _ := json.Marshal(got)
				if string(a) != string(b) {
					t.Fatalf("%q got %s\nwant %s", query, b, a)
				}
				if repeat == 1 && reads > 30 {
					t.Fatalf("warm main reads %d", reads)
				}
			}
		}
	}
	if builds != 1 {
		t.Fatalf("cold builds %d", builds)
	}
	for _, query := range []string{"error failure", "upper lower", "handling errors"} {
		opts := HybridOptions{Limit: 10}
		want, err := Hybrid(WithWhere(ctx), whereScanOracle{view}, &keywordOnlyVectors{}, query, opts)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Hybrid(WithWhere(observed), view, &keywordOnlyVectors{}, query, opts)
		if err != nil {
			t.Fatal(err)
		}
		a, _ := json.Marshal(want)
		b, _ := json.Marshal(got)
		if string(a) != string(b) {
			t.Fatalf("where %q got %s\nwant %s", query, b, a)
		}
	}
	if err := branch.AddNode(ctx, &graph.Node{ID: "n0000", Name: "ReplacedError", Type: graph.NodeFunction}); err != nil {
		t.Fatal(err)
	}
	if _, supported, err := aggregatePrepass(observed, view, "replaced error", HybridOptions{Limit: 10}); err != nil || !supported {
		t.Fatalf("supported=%t err=%v", supported, err)
	}
	if builds != 2 {
		t.Fatalf("after generation update builds %d", builds)
	}
	reads = 0
	reversed := s.View("main", []string{"main", "feature"})
	if _, supported, err := aggregatePrepass(observed, reversed, "error", HybridOptions{Limit: 7}); err != nil || !supported {
		t.Fatalf("reversed supported=%t err=%v", supported, err)
	}
	if reads > 100 {
		t.Fatalf("reversed scope order scanned main: %d", reads)
	}
}

func TestAggregatePrepassMatchesKit(t *testing.T) {
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := WithWhere(context.Background())
	for i := 0; i < 350; i++ {
		n := &graph.Node{ID: fmt.Sprintf("n%04d", 349-i), Name: "ErrorHandler", Type: graph.NodeFunction, FilePath: "a.go", Package: "error"}
		if i%3 == 0 {
			n.Name = "ErrorHandling"
			n.Type = graph.NodeMethod
		}
		if i%7 == 0 {
			n.Name = "Storage"
		}
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		if i%4 == 0 {
			if err := s.AddEdge(ctx, &graph.Edge{ID: n.ID, SourceID: n.ID, TargetID: "n0001", Type: graph.EdgeCalls}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, query := range []string{"error", "error handling", "storage error", "nothing here", "handler"} {
		for _, opts := range []HybridOptions{{Limit: 7, Boost: CodeNodeTypes}, {Limit: 10, MinScore: .5}, {Limit: 5, Types: map[graph.NodeType]bool{graph.NodeMethod: true}}, {Limit: 8, Weights: &Weights{Keyword: 1}}} {
			want, err := kitsearch.Hybrid(ctx, whereScanOracle{s}, &keywordOnlyVectors{}, query, opts)
			if err != nil {
				t.Fatal(err)
			}
			visits := 0
			observed := embedded.WithLookupObserver(ctx, func(string) { visits++ })
			got, err := hybridPrepass(observed, s, &keywordOnlyVectors{}, query, opts)
			if err != nil {
				t.Fatal(err)
			}
			a, _ := json.Marshal(want)
			b, _ := json.Marshal(got)
			if string(a) != string(b) {
				t.Fatalf("%q got %s\nwant %s", query, b, a)
			}
			if visits > 30 {
				t.Fatalf("%q decoded %d nodes", query, visits)
			}
		}
	}
}

type degreeGuard struct {
	*embedded.BranchStore
	reads int
}

func (s *degreeGuard) GetEdges(ctx context.Context, id string, typ graph.EdgeType) ([]*graph.Edge, error) {
	s.reads++
	return s.BranchStore.GetEdges(ctx, id, typ)
}

func TestDegreePrepassMatchesKit(t *testing.T) {
	store, nodes := hybridFixture(t)
	ctx := context.Background()
	for _, e := range []*graph.Edge{
		{ID: "one", SourceID: "fn", TargetID: "doc", Type: graph.EdgeCalls},
		{ID: "two", SourceID: "fn", TargetID: "py", Type: graph.EdgeCalls},
		{ID: "self", SourceID: "fn", TargetID: "fn", Type: graph.EdgeCalls},
	} {
		if err := store.AddEdge(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	guard := &degreeGuard{BranchStore: store.(*embedded.BranchStore)}
	vectors := []VectorSearcher{&fakeVectors{results: []Hit{{Node: nodes["doc"], Score: .8}, {Node: nodes["fn"], Score: .4}, {Node: nodes["doc"], Score: .3}}, stale: 3}, failingVectors{}}
	options := []HybridOptions{
		{Limit: 2}, {Limit: 10, NoDocs: true}, {Limit: 10, Language: "python"},
		{Limit: 10, Package: "client"}, {Limit: 10, MinScore: .6},
		{Limit: 10, Types: map[graph.NodeType]bool{graph.NodeFunction: true}},
		{Limit: 10, Keep: func(n *graph.Node) bool { return n.ID != "fn" }},
		{Limit: 10, Weights: &Weights{Vector: .2, Keyword: .3, Centrality: .5}},
		{Limit: 10, Weights: &Weights{Keyword: 1}},
	}
	for _, vs := range vectors {
		for _, opts := range options {
			guard.reads = 0
			opts.Boost = CodeNodeTypes
			want, err := kitsearch.Hybrid(ctx, store, vs, "retry backoff", opts)
			if err != nil {
				t.Fatal(err)
			}
			got, err := hybridPrepass(ctx, guard, vs, "retry backoff", opts)
			if err != nil {
				t.Fatal(err)
			}
			a, _ := json.Marshal(want)
			b, _ := json.Marshal(got)
			if string(a) != string(b) {
				t.Fatalf("got %s\nwant %s", b, a)
			}
			if opts.Keep == nil && guard.reads != 0 {
				t.Fatalf("prepass fetched edges %d times", guard.reads)
			}
			if opts.Keep != nil && guard.reads == 0 {
				t.Fatal("opaque Keep did not use the legacy fallback")
			}
		}
	}
}
