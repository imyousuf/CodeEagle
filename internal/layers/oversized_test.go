package layers_test

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/layers"
)

// recordsPerTxn is how many tombstone-sized manifest entries fit in the
// limited store's Badger transaction. One more forces chunked publication.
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

func deletedFiles(n int) map[string]layers.File {
	files := make(map[string]layers.File, n)
	for i := 0; i < n; i++ {
		files[fmt.Sprintf("p/%06d.go", i)] = layers.File{Deleted: true}
	}
	return files
}

func openLimited(t *testing.T, dir string) (*embedded.BranchStore, *layers.Store) {
	t.Helper()
	g, err := embedded.OpenLimitedStore(dir, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	return g, layers.NewStore(g.LayerStorage())
}

func TestOversizedManifestCrashAndResume(t *testing.T) {
	ctx := context.Background()
	n := recordsPerTxn(t) + 1
	t.Logf("manifest entries %d", n)
	dir := t.TempDir()
	g, s := openLimited(t, dir)
	first := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo", HeadCommit: "h1"}, Files: map[string]layers.File{"keep.go": {Deleted: true}}}
	if _, err := s.Replace(ctx, first, 0); err != nil {
		t.Fatal(err)
	}
	before, err := s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	fired := 0
	restore := layers.SetManifestChunkHook(func(scope string, next, total int) error {
		fired++
		if scope != "feature" || next <= 0 || next >= total {
			return fmt.Errorf("unexpected chunk %s %d/%d", scope, next, total)
		}
		got, err := s.Load(ctx, scope)
		if err != nil {
			return err
		}
		if got.Generation != before.Generation || len(got.Files) != 1 || !got.Files["keep.go"].Deleted {
			return fmt.Errorf("partial manifest visible at %d/%d: gen %d files %d", next, total, got.Generation, len(got.Files))
		}
		return errors.New("crash between chunks")
	})
	t.Cleanup(restore)
	big := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo", HeadCommit: "h2"}, Files: deletedFiles(n)}
	if _, err := s.Replace(ctx, big, before.Generation); err == nil || !stringsContains(err, "crash between chunks") {
		t.Fatalf("crash: %v", err)
	}
	restore()
	if fired == 0 {
		t.Fatal("publication fit in one chunk")
	}
	got, err := s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if got.Generation != before.Generation || len(got.Files) != 1 || !got.Files["keep.go"].Deleted {
		t.Fatalf("reader saw partial manifest: %+v", got.Metadata)
	}
	if _, ok := got.Files["p/000000.go"]; ok {
		t.Fatal("applied chunk visible")
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	g, s = openLimited(t, dir)
	defer g.Close()
	if err := s.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if got.Generation != before.Generation+1 || len(got.Files) != n || !got.Files[fmt.Sprintf("p/%06d.go", n-1)].Deleted {
		t.Fatalf("resumed gen %d files %d", got.Generation, len(got.Files))
	}
	if _, ok := got.Files["keep.go"]; ok {
		t.Fatal("previous file survived replacement")
	}
	if err := s.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	again, err := s.Load(ctx, "feature")
	if err != nil || again.Generation != got.Generation {
		t.Fatalf("second resume: %+v %v", again.Metadata, err)
	}
}

func TestOversizedReplaceRepositoryPreservesOtherRepo(t *testing.T) {
	ctx := context.Background()
	n := recordsPerTxn(t) + 1
	g, s := openLimited(t, t.TempDir())
	defer g.Close()
	a := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo-a", HeadCommit: "a"}, Files: map[string]layers.File{"a/keep.go": {Deleted: true}}}
	if _, err := s.ReplaceRepository(ctx, a, 0); err != nil {
		t.Fatal(err)
	}
	aBefore, err := s.RepositoryState(ctx, "feature", "repo-a")
	if err != nil {
		t.Fatal(err)
	}
	fired := 0
	restore := layers.SetManifestChunkHook(func(string, int, int) error {
		fired++
		return errors.New("crash between chunks")
	})
	t.Cleanup(restore)
	b := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo-b", HeadCommit: "b"}, Files: deletedFiles(n)}
	if _, err := s.ReplaceRepository(ctx, b, 0); err == nil || !stringsContains(err, "crash between chunks") {
		t.Fatalf("crash: %v", err)
	}
	restore()
	if fired == 0 {
		t.Fatal("publication fit in one chunk")
	}
	got, err := s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 1 || !got.Files["a/keep.go"].Deleted {
		t.Fatalf("partial manifest: %d files", len(got.Files))
	}
	if _, err := s.ReplaceRepository(ctx, b, 0); err != nil {
		t.Fatal(err)
	}
	got, err = s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != n+1 || !got.Files["a/keep.go"].Deleted || !got.Files["p/000000.go"].Deleted {
		t.Fatalf("combined files %d", len(got.Files))
	}
	aAfter, err := s.RepositoryState(ctx, "feature", "repo-a")
	if err != nil || aBefore != aAfter {
		t.Fatalf("repo A changed: %+v %+v %v", aBefore, aAfter, err)
	}
	bLoaded, err := s.LoadRepository(ctx, "feature", "repo-b")
	if err != nil || len(bLoaded.Files) != n || bLoaded.HeadCommit != "b" {
		t.Fatalf("repo B: %+v %v", bLoaded.Metadata, err)
	}
}

func TestOversizedPinAndFinishResume(t *testing.T) {
	ctx := context.Background()
	n := recordsPerTxn(t) + 1
	dir := t.TempDir()
	g, s := openLimited(t, dir)
	base := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo", HeadCommit: "head", BaseCommit: "base"}, Files: map[string]layers.File{"keep.go": {Deleted: true}}}
	if _, err := s.ReplaceRepository(ctx, base, 0); err != nil {
		t.Fatal(err)
	}
	before, err := s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	pins := deletedFiles(n)
	fired := 0
	restore := layers.SetManifestChunkHook(func(string, int, int) error {
		fired++
		return errors.New("crash between chunks")
	})
	t.Cleanup(restore)
	if err := s.PinRepository(ctx, "feature", "repo", pins); err == nil || !stringsContains(err, "crash between chunks") {
		t.Fatalf("crash: %v", err)
	}
	restore()
	if fired == 0 {
		t.Fatal("pin fit in one chunk")
	}
	got, err := s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if got.Generation != before.Generation || len(got.Files) != 1 || !got.Files["keep.go"].Deleted {
		t.Fatalf("partial pin visible: gen %d files %d", got.Generation, len(got.Files))
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	g, s = openLimited(t, dir)
	defer g.Close()
	if err := s.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != n+1 || !got.Files["keep.go"].Deleted || !got.Files["p/000000.go"].Deleted {
		t.Fatalf("resumed pins: %d", len(got.Files))
	}
	if err := s.FinishAdvance(ctx, "feature", "repo", "new-base", pins); err != nil {
		t.Fatal(err)
	}
	got, err = s.LoadRepository(ctx, "feature", "repo")
	if err != nil {
		t.Fatal(err)
	}
	if got.BaseCommit != "new-base" || got.HeadCommit != "head" || len(got.Files) != 1 || !got.Files["keep.go"].Deleted {
		t.Fatalf("finished: %+v files %d", got.Metadata, len(got.Files))
	}
	if _, ok := got.Files["p/000000.go"]; ok {
		t.Fatal("equal pin retained")
	}
}

func stringsContains(err error, text string) bool {
	return err != nil && bytes.Contains([]byte(err.Error()), []byte(text))
}

// deletesPerTxn is how many key deletions fit in the limited store. Expire
// writes one deletion per manifest file, so one more forces a chunked delete.
func deletesPerTxn(t *testing.T) int {
	t.Helper()
	db, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithLogger(nil).WithMemTableSize(1 << 20).WithValueThreshold(16 << 10))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	txn := db.NewTransaction(true)
	defer txn.Discard()
	n := 0
	for {
		err := txn.Delete([]byte(fmt.Sprintf("m\x00feature\x00p/%06d.go", n)))
		if errors.Is(err, badger.ErrTxnTooBig) {
			if n < 2 {
				t.Fatalf("probe fit %d deletes", n)
			}
			return n
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
}

func TestOversizedExpireCrashAndResume(t *testing.T) {
	ctx := context.Background()
	n := deletesPerTxn(t) + 1
	t.Logf("expire files %d", n)
	dir := t.TempDir()
	g, s := openLimited(t, dir)
	keep := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "keep", HeadCommit: "k"}, Files: map[string]layers.File{"keep.go": {Deleted: true}}}
	if _, err := s.ReplaceRepository(ctx, keep, 0); err != nil {
		t.Fatal(err)
	}
	keepState, err := s.RepositoryState(ctx, "feature", "keep")
	if err != nil {
		t.Fatal(err)
	}
	big := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "drop", HeadCommit: "d"}, Files: deletedFiles(n)}
	if _, err := s.ReplaceRepository(ctx, big, 0); err != nil {
		t.Fatal(err)
	}
	before, err := s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Files) != n+1 {
		t.Fatalf("setup files %d", len(before.Files))
	}
	fired := 0
	restore := layers.SetManifestChunkHook(func(scope string, next, total int) error {
		fired++
		if scope != "feature" || next <= 0 || next >= total {
			return fmt.Errorf("unexpected chunk %s %d/%d", scope, next, total)
		}
		got, err := s.Load(ctx, scope)
		if err != nil {
			return err
		}
		if got.Generation != before.Generation || len(got.Files) != n+1 || !got.Files["keep.go"].Deleted {
			return fmt.Errorf("partial expire visible at %d/%d: gen %d files %d", next, total, got.Generation, len(got.Files))
		}
		return errors.New("crash between chunks")
	})
	t.Cleanup(restore)
	removed, err := s.Expire(ctx, time.Now().Add(15*24*time.Hour), nil, 10)
	if err == nil || !stringsContains(err, "crash between chunks") {
		t.Fatalf("crash: removed %d err %v", removed, err)
	}
	restore()
	if fired == 0 {
		t.Fatal("expire fit in one chunk")
	}
	got, err := s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != n+1 || !got.Files["keep.go"].Deleted || !got.Files["p/000000.go"].Deleted {
		t.Fatalf("partial expire visible: %d files", len(got.Files))
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	g, s = openLimited(t, dir)
	defer g.Close()
	if err := s.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 1 || !got.Files["keep.go"].Deleted {
		t.Fatalf("resumed expire: %d files", len(got.Files))
	}
	drop, err := s.RepositoryState(ctx, "feature", "drop")
	if err != nil || drop.Generation != 0 {
		t.Fatalf("dropped repo: %+v %v", drop, err)
	}
	kept, err := s.RepositoryState(ctx, "feature", "keep")
	if err != nil || kept != keepState {
		t.Fatalf("keeper changed: %+v %+v %v", keepState, kept, err)
	}
}

func TestOversizedExpireRevertsWhenUsed(t *testing.T) {
	ctx := context.Background()
	n := deletesPerTxn(t) + 1
	g, s := openLimited(t, t.TempDir())
	defer g.Close()
	big := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "drop", HeadCommit: "d"}, Files: deletedFiles(n)}
	if _, err := s.ReplaceRepository(ctx, big, 0); err != nil {
		t.Fatal(err)
	}
	before, err := s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	fired := 0
	restore := layers.SetManifestChunkHook(func(string, int, int) error {
		fired++
		if err := s.Touch(ctx, "feature", "drop", false, time.Now().UTC().Add(time.Hour)); err != nil {
			return err
		}
		got, err := s.Load(ctx, "feature")
		if err != nil {
			return err
		}
		if len(got.Files) != n || got.Generation != before.Generation {
			return fmt.Errorf("partial expire visible: gen %d files %d", got.Generation, len(got.Files))
		}
		return nil
	})
	t.Cleanup(restore)
	removed, err := s.Expire(ctx, time.Now().Add(15*24*time.Hour), nil, 10)
	if err != nil || removed != 0 {
		t.Fatalf("expire after use: removed %d err %v", removed, err)
	}
	restore()
	if fired == 0 {
		t.Fatal("expire fit in one chunk")
	}
	got, err := s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if got.Generation != before.Generation || len(got.Files) != n || !got.Files["p/000000.go"].Deleted {
		t.Fatalf("reverted expire: gen %d files %d", got.Generation, len(got.Files))
	}
}
