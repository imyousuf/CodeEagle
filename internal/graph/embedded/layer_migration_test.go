package embedded

import (
	"bytes"
	"context"
	"encoding/gob"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

func TestMigrationSnapshotAndPendingRepository(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "feature", []string{"feature", "main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, id := range []string{"a", "b"} {
		if err := s.AddNode(ctx, &graph.Node{ID: id, Name: id, Type: graph.NodeFunction, FilePath: id + ".go"}); err != nil {
			t.Fatal(err)
		}
	}
	var data bytes.Buffer
	if err := gob.NewEncoder(&data).Encode(layers.File{RepositoryID: "repo-b", Blob: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Update(func(txn *badger.Txn) error { return txn.Set([]byte("mf\x00repo-b\x00b.go"), data.Bytes()) }); err != nil {
		t.Fatal(err)
	}
	manifests := layers.NewStore(s.LayerStorage())
	if err := s.Snapshot(ctx, func(old context.Context) error {
		if _, err := manifests.ReplaceRepository(ctx, layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo-a"}, Files: map[string]layers.File{"a.go": {Deleted: true}}}, 0); err != nil {
			return err
		}
		nodes, err := s.QueryNodes(old, graph.NodeFilter{})
		if err != nil {
			return err
		}
		if len(nodes) != 2 {
			t.Fatalf("old snapshot lost physical scope: %v", nodes)
		}
		pending, err := s.PendingLayerMigrations(ctx)
		if err != nil {
			return err
		}
		if len(pending) != 1 || pending[0].RepositoryID != "repo-b" {
			t.Fatalf("pending: %+v", pending)
		}
		_, err = manifests.ReplaceRepository(ctx, layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo-b"}, Files: map[string]layers.File{"b.go": {Deleted: true}}}, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.PendingLayerMigrations(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("completed migration: %+v %v", pending, err)
	}
}

func TestRetireMaterializedLayerPreservesManifestAndMain(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AddNode(ctx, &graph.Node{ID: "main", Name: "Main", Type: graph.NodeFunction, FilePath: "main.go"}); err != nil {
		t.Fatal(err)
	}
	branch := s.View("feature", []string{"feature", "main"})
	if err := branch.AddNode(ctx, &graph.Node{ID: "stale", Name: "Stale", Type: graph.NodeFunction, FilePath: "gone.go"}); err != nil {
		t.Fatal(err)
	}
	if err := branch.RetireMaterializedLayer(ctx, "feature"); err == nil {
		t.Fatal("unpublished scope was retired")
	}
	store := layers.NewStore(s.LayerStorage())
	if _, err := store.ReplaceRepository(ctx, layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{"gone.go": {Deleted: true}}}, 0); err != nil {
		t.Fatal(err)
	}
	// Physical retirement is part of manifest publication, not a later
	// cleanup: readers cannot observe the new manifest with old graph rows.
	if ns, err := branch.PhysicalView("feature", []string{"feature"}).QueryNodes(ctx, graph.NodeFilter{}); err != nil || len(ns) != 0 {
		t.Fatalf("publication left physical rows: %v %v", ns, err)
	}
	if err := branch.RetireMaterializedLayer(ctx, "feature"); err != nil {
		t.Fatal(err)
	}
	if ns, err := branch.PhysicalView("feature", []string{"feature"}).QueryNodes(ctx, graph.NodeFilter{}); err != nil || len(ns) != 0 {
		t.Fatalf("physical rows remain: %+v %v", ns, err)
	}
	if m, err := store.Load(ctx, "feature"); err != nil || !m.Files["gone.go"].Deleted {
		t.Fatalf("manifest lost: %+v %v", m, err)
	}
	if n, err := branch.GetNode(ctx, "main"); err != nil || n == nil {
		t.Fatalf("main lost: %+v %v", n, err)
	}
}
