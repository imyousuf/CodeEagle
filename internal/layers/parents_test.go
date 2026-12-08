package layers_test

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"testing"
	"time"
)

func TestLiveDirtyLayerRetainsParentAndSwitchesAtomically(t *testing.T) {
	ctx := context.Background()
	g, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	s := layers.NewStore(g.LayerStorage())
	for _, scope := range []string{"feature", "other"} {
		if _, err := s.ReplaceRepository(ctx, layers.Manifest{Metadata: layers.Metadata{Scope: scope, RepositoryID: "repo"}, Files: map[string]layers.File{}}, 0); err != nil {
			t.Fatal(err)
		}
	}
	dirty := layers.Manifest{Metadata: layers.Metadata{Scope: "@w/repo/view", RepositoryID: "repo", ParentScope: "feature"}, Files: map[string]layers.File{"old.go": {Deleted: true}}}
	dirty, err = s.ReplaceRepository(ctx, dirty, 0)
	if err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(15 * 24 * time.Hour)
	live := map[string]bool{"@w/repo/view\x00repo": true, "other\x00repo": true}
	if n, err := s.Expire(ctx, future, live, 10); err != nil || n != 0 {
		t.Fatalf("live parent expired: %d %v", n, err)
	}
	err = g.Snapshot(ctx, func(snapshot context.Context) error {
		next := dirty
		next.ParentScope = "other"
		next.Files = map[string]layers.File{"new.go": {Deleted: true}}
		if _, err := s.ReplaceRepository(ctx, next, dirty.Generation); err != nil {
			return err
		}
		old, err := s.LoadRepository(snapshot, dirty.Scope, "repo")
		if err != nil {
			return err
		}
		if old.ParentScope != "feature" || !old.Files["old.go"].Deleted || len(old.Files) != 1 {
			t.Fatalf("mixed old snapshot: %+v", old)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.LoadRepository(ctx, dirty.Scope, "repo")
	if err != nil {
		t.Fatal(err)
	}
	if next.ParentScope != "other" || !next.Files["new.go"].Deleted || len(next.Files) != 1 {
		t.Fatalf("mixed new manifest: %+v", next)
	}
	if n, err := s.Expire(ctx, future, live, 10); err != nil || n != 1 {
		t.Fatalf("unused old parent not expired: %d %v", n, err)
	}
}
