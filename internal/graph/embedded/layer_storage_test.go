package embedded

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v4"
	daemonlayers "github.com/imyousuf/CodeEagle/internal/daemon/layers"
	"github.com/imyousuf/CodeEagle/internal/layers"
)

func TestLayerPublicationSnapshotAndRollback(t *testing.T) {
	ctx := context.Background()
	g, err := NewBranchStore(filepath.Join(t.TempDir(), "db"), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	backend := g.LayerStorage()
	store := layers.NewStore(backend)
	cache := daemonlayers.New(store, backend.Cache(), 10)
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo", BaseCommit: "base", HeadCommit: "head"}, Files: map[string]layers.File{"a::b.go": {Deleted: true}}}
	first, err := store.Replace(ctx, m, 0)
	if err != nil {
		t.Fatal(err)
	}
	gen, err := g.View("feature", []string{"feature"}).Generation(ctx)
	if err != nil || gen != 1 {
		t.Fatalf("generation %d: %v", gen, err)
	}
	if _, err := store.Replace(ctx, m, 0); !errors.Is(err, layers.ErrGeneration) {
		t.Fatal("stale write accepted", err)
	}
	err = g.Snapshot(ctx, func(snapshot context.Context) error {
		old, err := cache.Get(snapshot, "feature")
		if err != nil {
			return err
		}
		m.Files = map[string]layers.File{"next.go": {Deleted: true}}
		if _, err := store.Replace(ctx, m, first.Generation); err != nil {
			return err
		}
		current, err := cache.Get(ctx, "feature")
		if err != nil {
			return err
		}
		if current.Metadata().Generation != 2 {
			t.Fatal("new generation absent")
		}
		again, err := cache.Get(snapshot, "feature")
		if err != nil {
			return err
		}
		if again.Metadata() != old.Metadata() {
			t.Fatal("snapshot generation changed")
		}
		if _, ok := again.File("a::b.go"); !ok {
			t.Fatal("old snapshot lost manifest")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// A failed transaction must roll back both data and the generation bump.
	sentinel := errors.New("abort")
	err = backend.Update(ctx, "feature", func(txn *badger.Txn) error {
		if err := txn.Set([]byte("m\x00feature\x00bad"), []byte("bad")); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	gen, _ = g.View("feature", []string{"feature"}).Generation(ctx)
	if gen != 2 {
		t.Fatal("rollback advanced generation")
	}
	dirty := layers.Manifest{Metadata: layers.Metadata{Scope: "@w/repo/root", RepositoryID: "repo"}, Files: map[string]layers.File{"next.go": {Deleted: true}}}
	if _, err := store.Replace(ctx, dirty, 0); err != nil {
		t.Fatal(err)
	}
	if err := g.Snapshot(ctx, func(ctx context.Context) error {
		stack, err := cache.Stack(ctx, dirty.Scope, "feature", "main")
		if err != nil {
			return err
		}
		_, i, ok := stack.File("next.go")
		if !ok || i.Metadata().Scope != dirty.Scope || len(stack.Layers()) != 2 || stack.Main() != "main" {
			t.Fatal("incorrect stack")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Only manifest, metadata and generation keys exist: no layer graph copies.
	if err := g.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			key := it.Item().Key()
			if key[0] != 'm' && key[0] != 'l' && key[0] != 'g' {
				t.Fatalf("unexpected key %q", key)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
