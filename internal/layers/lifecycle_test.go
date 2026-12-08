package layers_test

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"testing"
	"time"
)

func TestExpireRepositoryPartitionAndRecreate(t *testing.T) {
	ctx := context.Background()
	g, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	s := layers.NewStore(g.LayerStorage())
	now := time.Now().UTC()
	makeManifest := func(repo string) layers.Manifest {
		return layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: repo}, Files: map[string]layers.File{repo + "/old": {Deleted: true}}}
	}
	a, err := s.ReplaceRepository(ctx, makeManifest("a"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReplaceRepository(ctx, makeManifest("b"), 0); err != nil {
		t.Fatal(err)
	}
	// Use a future maintenance clock; timestamps never move backwards.
	future := now.Add(15 * 24 * time.Hour)
	n, err := s.Expire(ctx, future, map[string]bool{"feature\x00b": true}, 10)
	if err != nil || n != 1 {
		t.Fatalf("expire %d %v", n, err)
	}
	m, err := s.Load(ctx, "feature")
	if err != nil || len(m.Files) != 1 || !m.Files["b/old"].Deleted {
		t.Fatalf("other repo %+v %v", m, err)
	}
	state, err := s.RepositoryState(ctx, "feature", "a")
	if err != nil || state.Generation != 0 {
		t.Fatalf("deleted repo revived %+v %v", state, err)
	}
	recreated, err := s.ReplaceRepository(ctx, makeManifest("a"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if recreated.Generation <= a.Generation {
		t.Fatal("repository generation reused")
	}
	if _, err := s.ReplaceRepository(ctx, a, a.Generation); err == nil {
		t.Fatal("old writer accepted after recreation")
	}
	if _, err := s.Expire(ctx, future.Add(24*time.Hour), nil, 10); err != nil {
		t.Fatal(err)
	}
	empty, err := s.Load(ctx, "feature")
	if err != nil || len(empty.Files) != 0 {
		t.Fatalf("expire all: %+v %v", empty, err)
	}
	legacy := makeManifest("a")
	if _, err := s.Replace(ctx, legacy, empty.Generation); err == nil {
		t.Fatal("whole-scope replacement accepted after partition expiry")
	}
}
