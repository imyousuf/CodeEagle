package search

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestNonemptyLayerAggregateMatchesScan(t *testing.T) {
	ctx := WithWhere(context.Background())
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < 2700; i++ {
		n := &graph.Node{ID: fmt.Sprintf("n%04d", i), Name: "ErrorHandler", Type: graph.NodeFunction, FilePath: fmt.Sprintf("p/f%04d.go", i), DocComment: "error handling"}
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, edge := range []*graph.Edge{
		{ID: "removed", SourceID: "n0000", TargetID: "n0001", Type: graph.EdgeCalls},
		{ID: "owned", SourceID: "n0002", TargetID: "n0003", Type: graph.EdgeCalls, Properties: map[string]string{embedded.PropOwnerPath: "p/f2699.go"}},
		{ID: "survives", SourceID: "n2699", TargetID: "n2698", Type: graph.EdgeCalls, Properties: map[string]string{embedded.PropOwnerPath: "p/f2698.go"}},
	} {
		if err := s.AddEdge(ctx, edge); err != nil {
			t.Fatal(err)
		}
	}
	f := layers.File{Blob: "changed", ParserVersion: "v1", ConfigHash: "test"}
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{"p/f2699.go": f, "p/f0000.go": {Deleted: true}}}
	n := &graph.Node{ID: "n2699", Name: "LayerError", Type: graph.NodeFunction, FilePath: "p/f2699.go", DocComment: "error handling"}
	if err := s.LayerStorage().Cache().Put(ctx, layers.CacheKey(m.Metadata, n.FilePath, f), &parsecache.Entry{FilePath: n.FilePath, Nodes: []*graph.Node{n}, Edges: []*graph.Edge{{ID: "layer-call", SourceID: n.ID, TargetID: "n0004", Type: graph.EdgeCalls}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := layers.NewStore(s.LayerStorage()).Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	v := s.View("feature", []string{"feature", "main"})
	builds := 0
	observed := embedded.WithAggregateBuildObserver(ctx, func(string) { builds++ })
	for _, query := range []string{"error", "error handling", "LayerError"} {
		opts := HybridOptions{Limit: 10}
		want, err := Hybrid(ctx, whereScanOracle{v}, &keywordOnlyVectors{}, query, opts)
		if err != nil {
			t.Fatal(err)
		}
		for repeat := 0; repeat < 2; repeat++ {
			visits := 0
			qctx := embedded.WithLookupObserver(observed, func(scope string) {
				if scope == "main" {
					visits++
				}
			})
			got, err := Hybrid(qctx, v, &keywordOnlyVectors{}, query, opts)
			if err != nil {
				t.Fatal(err)
			}
			a, _ := json.Marshal(want)
			b, _ := json.Marshal(got)
			if string(a) != string(b) {
				t.Fatalf("%q got %s\nwant %s", query, b, a)
			}
			if query == "error" && repeat == 1 && visits > 100 {
				t.Fatalf("warm main reads %d", visits)
			}
		}
	}
	if builds != 1 {
		t.Fatalf("cold builds %d", builds)
	}
}

// Embedding only Store hides the optional indexed acquisition for the oracle.
type whereScanOracle struct{ graph.Store }

type wherePendingIndex struct{ *embedded.BranchStore }

func (wherePendingIndex) SearchIndexReady(context.Context) (bool, error) { return false, nil }
func (wherePendingIndex) WhereCandidates(context.Context, []layers.SearchProbe) ([]*graph.Node, int, error) {
	panic("partial index must not be queried")
}

func (s whereScanOracle) SymbolsNamed(ctx context.Context, name string) ([]embedded.FileIndexEntry, error) {
	return s.Store.(whereNames).SymbolsNamed(ctx, name)
}
func (s whereScanOracle) ReferencesTo(ctx context.Context, name string) ([]embedded.FileIndexEntry, error) {
	return s.Store.(whereNames).ReferencesTo(ctx, name)
}

func TestWhereIndexedAcquisitionMatchesScan(t *testing.T) {
	ctx := WithWhere(context.Background())
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	nodes := []*graph.Node{
		{ID: "a", Name: "Helper", Type: graph.NodeFunction, FilePath: "a.go", DocComment: "rebuilding authentication settings"},
		{ID: "b", Name: "Other", Type: graph.NodeFunction, FilePath: "route/handler.go", Signature: "(Settings) error"},
		{ID: "c", Name: "ServeRequest", QualifiedName: "pkg.ServeRequest", Type: graph.NodeFunction, FilePath: "c.go"},
		{ID: "d", Name: "Caller", Type: graph.NodeFunction, FilePath: "d.go", Properties: map[string]string{"unresolved_calls": "ServeRequest"}},
		{ID: "file_a", Name: "c.go", Type: graph.NodeFile, FilePath: "c.go"},
		{ID: "file_z", Name: "c.go", Type: graph.NodeFile, FilePath: "c.go"},
		{ID: "test", Name: "TestBehavior", Type: graph.NodeTestFunction, FilePath: "c_test.go"},
	}
	for i := 0; i < 400; i++ {
		nodes = append(nodes, &graph.Node{ID: fmt.Sprintf("z%03d", i), Name: "Unrelated", Type: graph.NodeFunction, FilePath: "unused.go"})
	}
	for _, n := range nodes {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddEdge(ctx, &graph.Edge{ID: "file-test", SourceID: "test", TargetID: "file_z", Type: graph.EdgeTests}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"where are settings rebuilt", "where does authentication happen", "who calls ServeRequest", "where is serve_request", "where is the handler", "where are tests for ServeRequest"} {
		t.Run(query, func(t *testing.T) {
			idents, extras := identifiers(query), extraTerms(query)
			terms := QueryTerms(query)
			res := &HybridResult{}
			want := rankWhere(ctx, whereScanOracle{s}, query, res, HybridOptions{Limit: 10}, idents, extras, terms)
			got := rankWhere(ctx, s, query, res, HybridOptions{Limit: 10}, idents, extras, terms)
			a, _ := json.Marshal(want)
			b, _ := json.Marshal(got)
			if string(a) != string(b) {
				t.Fatalf("got %s\nwant %s", b, a)
			}
			pending := rankWhere(ctx, wherePendingIndex{s}, query, res, HybridOptions{Limit: 10}, idents, extras, terms)
			p, _ := json.Marshal(pending)
			if string(a) != string(p) {
				t.Fatalf("pending-index fallback got %s\nwant %s", p, a)
			}
		})
	}
}

func TestWhereAggregateCapMatchesScan(t *testing.T) {
	ctx := WithWhere(context.Background())
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const count = 5200
	nodes := make([]*graph.Node, count)
	for i := range nodes {
		n := &graph.Node{ID: fmt.Sprintf("n%05d", count-i), Name: "Process", Type: graph.NodeFunction, FilePath: fmt.Sprintf("src/f%04d.go", i), DocComment: "error handling ordinary messages", Signature: "func(error)"}
		if i%19 == 0 {
			n.DocComment = "rare unicorn"
		}
		if i%31 == 0 {
			n.Name = "PinnedHandler"
		}
		if i%29 == 0 {
			n.DocComment = ""
			n.Signature = "error handling"
		}
		nodes[i] = n
	}
	for start := 0; start < len(nodes); start += 100 {
		for _, n := range nodes[start:min(start+100, len(nodes))] {
			if err := s.AddNode(ctx, n); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, query := range []string{"error", "error handling", "rare unicorn", "error handling PinnedHandler", "error handling rare"} {
		t.Run(query, func(t *testing.T) {
			opts := HybridOptions{Limit: 15}
			want := rankWhere(ctx, whereScanOracle{s}, query, &HybridResult{}, opts, identifiers(query), extraTerms(query), QueryTerms(query))
			visits := 0
			observed := embedded.WithLookupObserver(ctx, func(string) { visits++ })
			got := rankWhere(observed, s, query, &HybridResult{}, opts, identifiers(query), extraTerms(query), QueryTerms(query))
			a, _ := json.Marshal(want)
			b, _ := json.Marshal(got)
			if string(a) != string(b) {
				t.Fatalf("got %s\nwant %s", b, a)
			}
			if visits > 3100 {
				t.Fatalf("decoded %d nodes for cap 2500 plus indexed pins", visits)
			}
		})
	}
}
