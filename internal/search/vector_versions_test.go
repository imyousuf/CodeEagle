package search_test

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

type versionedVectors struct {
	*stubVectors
	current bool
	checked int
}

func (v *versionedVectors) VectorMatches(_ context.Context, _ *graph.Node) (bool, error) {
	v.checked++
	return v.current, nil
}

func TestLayeredSearchRejectsOldVectorWithFreshlyHydratedNode(t *testing.T) {
	s, _, _ := layeredSearchFixture(t)
	ctx := context.Background()
	n := &graph.Node{ID: "untouched", Type: graph.NodeDocument, Name: "manual", FilePath: "manual.md", DocComment: "current content"}
	if err := s.PhysicalView("main", []string{"main"}).AddNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	// Both the vector adapter and the view return the same current node. Only
	// the persisted embedding version can distinguish a stale vector here.
	for _, current := range []bool{false, true} {
		v := &versionedVectors{stubVectors: &stubVectors{results: []search.Hit{{Node: n, Score: 1}}}, current: current}
		result, err := search.Hybrid(ctx, s, v, "unrelatedquery", search.HybridOptions{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if current {
			want = 1
		}
		if v.checked != 1 || len(result.Results) != want {
			t.Fatalf("current=%v checked=%d results=%d", current, v.checked, len(result.Results))
		}
	}
}
