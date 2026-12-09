package indexer

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestMainFileCaptureBeforePublication(t *testing.T) {
	ctx := context.Background()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "main", RepositoryID: "repo"}, Files: map[string]layers.File{}}
	for _, path := range []string{"a.go", "b.go", "c.go"} {
		f := layers.File{Blob: "blob", ParserVersion: "test/v1", ConfigHash: "cfg"}
		m.Files[path] = f
		if err := s.LayerStorage().Cache().Put(ctx, layers.CacheKey(m.Metadata, path, f), &parsecache.Entry{
			FilePath: path, Nodes: []*graph.Node{{ID: path, FilePath: path, Name: path, Type: graph.NodeFunction}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	failure := errors.New("capture failed")
	seen := 0
	capture := func(ctx context.Context, f embedded.FileReplacement) error {
		p, err := s.Publishing(ctx)
		if err != nil || p == nil || !p.Preparing {
			t.Fatalf("capture outside preparation: %+v %v", p, err)
		}
		if len(f.Nodes) != 1 {
			t.Fatalf("capture lost file data: %+v", f)
		}
		for path := range m.Files {
			if _, err := s.GetNode(ctx, path); err == nil {
				t.Fatal("graph changed before capture completed")
			}
		}
		seen++
		if seen == 2 {
			return failure
		}
		return nil
	}
	if err := publishMainAdvance(ctx, s, m, capture); !errors.Is(err, failure) {
		t.Fatalf("capture error: %v", err)
	}
	if err := s.ResumeMain(ctx); err != nil {
		t.Fatal(err)
	}
	if gen, err := s.Generation(ctx); err != nil || gen != 0 {
		t.Fatalf("failed capture advanced generation: %d %v", gen, err)
	}
	seen = 10
	if err := publishMainAdvance(ctx, s, m, capture); err != nil {
		t.Fatal(err)
	}
	if seen != 13 {
		t.Fatalf("captured %d files", seen-10)
	}
}

func TestMainAdvancePinsOnlyItsRepository(t *testing.T) {
	ctx := context.Background()
	g, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	backend := g.LayerStorage()
	manifests := layers.NewStore(backend)
	for _, repo := range []string{"a", "b"} {
		path := repo + "/file.go"
		f := layers.File{RepositoryID: repo, Blob: "old", ParserVersion: "test/v1", ConfigHash: "config"}
		m := layers.Manifest{Metadata: layers.Metadata{Scope: "main", RepositoryID: repo, HeadCommit: "old"}, Files: map[string]layers.File{path: f}}
		if err := backend.Cache().Put(ctx, layers.CacheKey(m.Metadata, path, f), &parsecache.Entry{FilePath: path, Nodes: []*graph.Node{{ID: path, FilePath: path, Name: repo, Type: graph.NodeFunction}}}); err != nil {
			t.Fatal(err)
		}
		if err := PublishMainAdvance(ctx, g, m); err != nil {
			t.Fatal(err)
		}
		if _, err := manifests.ReplaceRepository(ctx, layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: repo, BaseCommit: "old", HeadCommit: "old"}, Files: map[string]layers.File{}}, 0); err != nil {
			t.Fatal(err)
		}
	}
	before, err := manifests.RepositoryState(ctx, "feature", "b")
	if err != nil {
		t.Fatal(err)
	}
	delta := layers.Manifest{Metadata: layers.Metadata{Scope: "main", RepositoryID: "a", HeadCommit: "new"}, Files: map[string]layers.File{"a/file.go": {Deleted: true}}}
	if err := PublishMainAdvance(ctx, g, delta); err != nil {
		t.Fatal(err)
	}
	if n, err := g.GetNode(ctx, "a/file.go"); err == nil && n != nil {
		t.Fatal("deleted main symbol visible")
	}
	branch := g.View("feature", []string{"feature", "main"})
	if n, err := branch.GetNode(ctx, "a/file.go"); err != nil || n == nil {
		t.Fatalf("branch lost pinned symbol: %+v %v", n, err)
	}
	after, err := manifests.RepositoryState(ctx, "feature", "b")
	if err != nil || before != after {
		t.Fatalf("foreign repository changed: %+v %+v %v", before, after, err)
	}
	m, err := manifests.Load(ctx, "feature")
	if err != nil || len(m.Files) != 1 {
		t.Fatalf("pins: %+v %v", m, err)
	}
}

func TestMainAdvanceDoesNotShadowCommittedLayerWithDirtyPin(t *testing.T) {
	ctx := context.Background()
	g, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	backend := g.LayerStorage()
	manifests := layers.NewStore(backend)
	mk := func(scope, blob, name string) layers.Manifest {
		f := layers.File{RepositoryID: "repo", Blob: blob, ParserVersion: "test/v1", ConfigHash: "config"}
		m := layers.Manifest{Metadata: layers.Metadata{Scope: scope, RepositoryID: "repo", HeadCommit: blob}, Files: map[string]layers.File{"file.go": f}}
		if err := backend.Cache().Put(ctx, layers.CacheKey(m.Metadata, "file.go", f), &parsecache.Entry{FilePath: "file.go", Nodes: []*graph.Node{{ID: "symbol", FilePath: "file.go", Name: name, Type: graph.NodeFunction}}}); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if err := PublishMainAdvance(ctx, g, mk("main", "old", "MainVersion")); err != nil {
		t.Fatal(err)
	}
	if _, err := manifests.ReplaceRepository(ctx, mk("feature", "branch", "BranchVersion"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := manifests.ReplaceRepository(ctx, layers.Manifest{Metadata: layers.Metadata{Scope: "@w/repo/view", RepositoryID: "repo", HeadCommit: "branch", ParentScope: "feature"}, Files: map[string]layers.File{}}, 0); err != nil {
		t.Fatal(err)
	}
	if err := PublishMainAdvance(ctx, g, layers.Manifest{Metadata: layers.Metadata{Scope: "main", RepositoryID: "repo", HeadCommit: "new"}, Files: map[string]layers.File{"file.go": {Deleted: true}}}); err != nil {
		t.Fatal(err)
	}
	view := g.View("@w/repo/view", []string{"@w/repo/view", "feature", "main"})
	n, err := view.GetNode(ctx, "symbol")
	if err != nil || n == nil || n.Name != "BranchVersion" {
		t.Fatalf("dirty pin hid committed content: %+v %v", n, err)
	}
}

// recordsPerTxn is the number of tombstone-sized entries that fit in the
// limited store. Callers publish one more path than this.
func recordsPerTxn(t *testing.T) int {
	t.Helper()
	db, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithLogger(nil).WithMemTableSize(1 << 20).WithValueThreshold(16 << 10))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(layers.File{Deleted: true}); err != nil {
		t.Fatal(err)
	}
	val := append([]byte(nil), buf.Bytes()...)
	txn := db.NewTransaction(true)
	defer txn.Discard()
	n := 0
	for {
		err := txn.Set([]byte(fmt.Sprintf("m\x00feature\x00p/%06d.go", n)), val)
		if errors.Is(err, badger.ErrTxnTooBig) {
			if n < 2 {
				t.Fatalf("probe fit %d records", n)
			}
			return n
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
}

func deletedPaths(n int) map[string]layers.File {
	files := make(map[string]layers.File, n)
	for i := 0; i < n; i++ {
		files[fmt.Sprintf("p/%06d.go", i)] = layers.File{Deleted: true}
	}
	return files
}

func TestFirstPublishSkipsPinsWhenMainHasNoInventory(t *testing.T) {
	ctx := context.Background()
	n := recordsPerTxn(t) + 1
	t.Logf("paths %d", n)
	g, err := embedded.OpenLimitedStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	manifests := layers.NewStore(g.LayerStorage())
	if _, err := manifests.ReplaceRepository(ctx, layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo", HeadCommit: "layer", BaseCommit: "base"}, Files: map[string]layers.File{"unique.go": {Deleted: true}}}, 0); err != nil {
		t.Fatal(err)
	}
	before, err := manifests.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	saw := false
	err = PublishMainAdvance(ctx, g, layers.Manifest{Metadata: layers.Metadata{Scope: "main", RepositoryID: "repo", HeadCommit: "first"}, Files: deletedPaths(n)}, func(ctx context.Context, _ embedded.MainBatch) error {
		saw = true
		got, err := manifests.Load(ctx, "feature")
		if err != nil {
			return err
		}
		if got.Generation != before.Generation || len(got.Files) != 1 || !got.Files["unique.go"].Deleted {
			return fmt.Errorf("pinned %d files at generation %d", len(got.Files), got.Generation)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !saw {
		t.Fatal("publish hook did not run")
	}
	got, err := manifests.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 1 || !got.Files["unique.go"].Deleted || got.Generation != before.Generation+1 {
		t.Fatalf("after skip: gen %d files %d", got.Generation, len(got.Files))
	}
	main, err := manifests.MainState(ctx, "repo")
	if err != nil || main.HeadCommit != "first" {
		t.Fatalf("main: %+v %v", main, err)
	}
}

func TestOversizedMainAdvancePinsLiveBranch(t *testing.T) {
	ctx := context.Background()
	n := recordsPerTxn(t) + 1
	t.Logf("paths %d", n)
	g, err := embedded.OpenLimitedStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	backend := g.LayerStorage()
	manifests := layers.NewStore(backend)
	f := layers.File{RepositoryID: "repo", Blob: "old", ParserVersion: "test/v1", ConfigHash: "config"}
	initial := layers.Manifest{Metadata: layers.Metadata{Scope: "main", RepositoryID: "repo", HeadCommit: "old"}, Files: map[string]layers.File{"file.go": f}}
	if err := backend.Cache().Put(ctx, layers.CacheKey(initial.Metadata, "file.go", f), &parsecache.Entry{FilePath: "file.go", Nodes: []*graph.Node{{ID: "sym", FilePath: "file.go", Name: "Kept", Type: graph.NodeFunction}}}); err != nil {
		t.Fatal(err)
	}
	if err := PublishMainAdvance(ctx, g, initial); err != nil {
		t.Fatal(err)
	}
	if _, err := manifests.ReplaceRepository(ctx, layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo", BaseCommit: "old", HeadCommit: "old"}, Files: map[string]layers.File{}}, 0); err != nil {
		t.Fatal(err)
	}
	branchBefore, err := manifests.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	files := deletedPaths(n)
	files["file.go"] = layers.File{Deleted: true}
	saw := false
	err = PublishMainAdvance(ctx, g, layers.Manifest{Metadata: layers.Metadata{Scope: "main", RepositoryID: "repo", HeadCommit: "new"}, Files: files}, func(ctx context.Context, _ embedded.MainBatch) error {
		saw = true
		got, err := manifests.Load(ctx, "feature")
		if err != nil {
			return err
		}
		if len(got.Files) != n+1 || got.Files["file.go"].Blob != "old" || !got.Files["p/000000.go"].Deleted || got.Generation != branchBefore.Generation+1 {
			return fmt.Errorf("pins gen %d files %d blob %q", got.Generation, len(got.Files), got.Files["file.go"].Blob)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !saw {
		t.Fatal("publish hook did not run")
	}
	if node, err := g.GetNode(ctx, "sym"); err == nil && node != nil {
		t.Fatal("deleted main symbol visible")
	}
	branch := g.View("feature", []string{"feature", "main"})
	if node, err := branch.GetNode(ctx, "sym"); err != nil || node == nil || node.Name != "Kept" {
		t.Fatalf("branch lost pinned symbol: %+v %v", node, err)
	}
	got, err := manifests.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 1 || got.Files["file.go"].Blob != "old" || got.Generation != branchBefore.Generation+2 {
		t.Fatalf("finished pins: gen %d files %+v", got.Generation, got.Files)
	}
}
