package postings

import (
	"context"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	search "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

func TestLayeredCandidatesFallBackWithoutChangingMain(t *testing.T) {
	s, index := testIndex(t)
	ctx := context.Background()
	if err := s.AddNode(ctx, &graph.Node{ID: "old", Type: graph.NodeFunction, Name: "Obsolete", FilePath: "old.go"}); err != nil {
		t.Fatal(err)
	}
	store := layers.NewStore(s.LayerStorage())
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{"old.go": {Deleted: true}}}
	if _, err := store.Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	v := s.View("feature", []string{"feature", "main"})
	if err := v.Snapshot(ctx, func(ctx context.Context) error {
		c, err := index.Candidates(ctx, v, []string{"obsolete"})
		if err != nil {
			return err
		}
		if c == nil || len(c.Names) != 0 || c.Scanned != 0 {
			t.Fatal("layered persistent candidates exposed hidden main")
		}
		c, err = search.KeywordCandidates(search.WithCandidates(ctx, index.Candidates), v, []string{"obsolete"})
		if err != nil {
			return err
		}
		if len(c.Names) != 0 {
			t.Fatal("fallback exposed tombstoned file")
		}
		main, err := index.Candidates(ctx, s, []string{"obsolete"})
		if err != nil {
			return err
		}
		if main == nil || len(main.Names) != 1 {
			t.Fatal("unlayered view lost postings acceleration")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
