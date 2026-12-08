package layers_test

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"testing"
)

func TestParseGCPreservesRootsAndOldSnapshot(t *testing.T) {
	ctx := context.Background()
	g, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	backend := g.LayerStorage()
	s := layers.NewStore(backend)
	keys := map[string]parsecache.Key{}
	for _, path := range []string{"main.go", "layer.go", "orphan.go"} {
		k := parsecache.Key{RepositoryID: "repo", ParserVersion: "v1", ConfigHash: "cfg", Path: path, Blob: "blob"}
		keys[path] = k
		if err := backend.Cache().Put(ctx, k, &parsecache.Entry{FilePath: path}); err != nil {
			t.Fatal(err)
		}
	}
	f := layers.File{RepositoryID: "repo", ParserVersion: "v1", ConfigHash: "cfg", Blob: "blob"}
	ms, err := layers.InventoryMutations(layers.MainState{RepositoryID: "repo", Scope: "main"}, map[string]layers.File{"main.go": f})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.PublishMain(ctx, embedded.MainBatch{Inventory: ms}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReplaceRepository(ctx, layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{"layer.go": f}}, 0); err != nil {
		t.Fatal(err)
	}
	err = g.Snapshot(ctx, func(snapshot context.Context) error {
		_, removed, err := s.SweepParseCache(ctx, nil, 10)
		if err != nil {
			return err
		}
		if removed != 1 {
			t.Fatalf("removed %d", removed)
		}
		for _, path := range []string{"main.go", "layer.go"} {
			if _, hit, err := backend.Cache().Get(ctx, keys[path]); err != nil || !hit {
				t.Fatalf("root lost %s: %v", path, err)
			}
		}
		if _, hit, err := backend.Cache().Get(snapshot, keys["orphan.go"]); err != nil || !hit {
			t.Fatalf("snapshot artifact lost %v", err)
		}
		if _, hit, err := backend.Cache().Get(ctx, keys["orphan.go"]); err != nil || hit {
			t.Fatalf("orphan retained %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
