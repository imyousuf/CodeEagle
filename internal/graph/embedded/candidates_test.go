package embedded

import (
	"context"
	"fmt"
	"testing"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestLayerCardinalityDeltaCachedByPhysicalGeneration(t *testing.T) {
	s, v := resolutionFixture(t, 2)
	ctx := context.Background()
	check := func(ctx context.Context, want int, warm bool) {
		t.Helper()
		visits := 0
		ctx = WithLookupObserver(ctx, func(scope string) {
			if scope == "main" {
				visits++
			}
		})
		c, err := v.KeywordCandidates(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if c.Scanned != want {
			t.Fatalf("count %d want %d", c.Scanned, want)
		}
		if warm && visits != 0 {
			t.Fatalf("warm cardinality decoded %d main nodes", visits)
		}
	}
	check(ctx, 3, false)
	check(ctx, 3, true)
	if err := v.Snapshot(ctx, func(old context.Context) error {
		check(old, 3, true)
		if err := s.DeleteByFile(ctx, "p/target.go"); err != nil {
			return err
		}
		check(ctx, 2, false)
		check(ctx, 2, true)
		check(old, 3, true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSingleScopeKeywordCandidatesDecodeOnce(t *testing.T) {
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < 50; i++ {
		if err := s.AddNode(context.Background(), &graph.Node{ID: fmt.Sprint(i), Name: "ErrorHandler", Type: graph.NodeFunction}); err != nil {
			t.Fatal(err)
		}
	}
	visits := 0
	ctx := WithLookupObserver(context.Background(), func(string) { visits++ })
	candidates, err := s.KeywordCandidates(ctx, []string{"error"})
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates.Names) != 50 || candidates.Scanned != 50 {
		t.Fatalf("candidates=%d scanned=%d", len(candidates.Names), candidates.Scanned)
	}
	if visits != 50 {
		t.Fatalf("decoded %d nodes for 50 single-scope matches", visits)
	}
}
