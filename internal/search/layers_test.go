package search_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/daemon/postings"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

func layeredSearchFixture(t *testing.T) (*embedded.BranchStore, *postings.Index, *graph.Node) {
	t.Helper()
	ctx := context.Background()
	g, err := embedded.NewBranchStore(filepath.Join(t.TempDir(), "db"), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	old := &graph.Node{ID: "same", Type: graph.NodeFunction, Name: "Obsolete", FilePath: "a.go"}
	if err := g.AddNode(ctx, old); err != nil {
		t.Fatal(err)
	}
	// Construct the postings index after publishing the layer, so its scope
	// generation can match exactly; generation mismatch alone is not a mask.
	bk := g.LayerStorage()
	f := layers.File{Blob: "blob", ParserVersion: "test/v1", ConfigHash: "cfg"}
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{"a.go": f}}
	fresh := &graph.Node{ID: "new", Type: graph.NodeFunction, Name: "Replacement", FilePath: "a.go"}
	if err := bk.Cache().Put(ctx, layers.CacheKey(m.Metadata, "a.go", f), &parsecache.Entry{FilePath: "a.go", Nodes: []*graph.Node{fresh}}); err != nil {
		t.Fatal(err)
	}
	if _, err := layers.NewStore(bk).Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	p, err := postings.New(ctx, g)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return g.View("feature", []string{"feature", "main"}), p, old
}

func TestLayeredSearchSuppressesMainCandidatesAndVectors(t *testing.T) {
	s, p, old := layeredSearchFixture(t)
	ctx := kitsearch.WithCandidates(context.Background(), p.Candidates)
	if got := search.KeywordSearch(ctx, s, "Obsolete"); len(got.Hits) != 0 {
		t.Fatalf("masked keyword hit: %+v", got)
	}
	if got := search.KeywordSearch(ctx, s, "Replacement"); len(got.Hits) != 1 {
		t.Fatalf("missing layer hit: %+v", got)
	}
	vectors := &stubVectors{results: []search.Hit{{Node: old, Score: 1}}}
	result, err := search.Hybrid(ctx, s, vectors, "Replacement", search.HybridOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Results) != 1 || result.Results[0].Node.ID != "new" {
		t.Fatalf("hybrid leaked: %+v", result)
	}
}

// MCP HandleGraph calls the kit candidate API directly, bypassing the
// internal/search wrapper. Its installed postings callback must also fall back.
func TestLayeredRawKeywordCandidates(t *testing.T) {
	s, p, _ := layeredSearchFixture(t)
	err := s.Snapshot(context.Background(), func(ctx context.Context) error {
		ctx = kitsearch.WithCandidates(ctx, p.Candidates)
		old, err := kitsearch.KeywordCandidates(ctx, s, []string{"obsolete"})
		if err != nil {
			return err
		}
		if len(old.Names) != 0 {
			t.Fatal("masked raw candidates leaked")
		}
		fresh, err := kitsearch.KeywordCandidates(ctx, s, []string{"replacement"})
		if err != nil {
			return err
		}
		if len(fresh.Names) != 1 {
			t.Fatal("layer raw candidate missing")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
