package vectorstore

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIndexSavePublishesOnClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vec.idx")
	if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	p := &BadgerPersistence{idxPath: path}
	w, err := p.CreateIndex()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(w, "replacement"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "previous" {
		t.Fatalf("uncommitted save visible: %q %v", got, err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(path)
	if err != nil || string(got) != "replacement" {
		t.Fatalf("committed save missing: %q %v", got, err)
	}
}

func TestVectorSnapshotExcludesUnrootedHNSWLabels(t *testing.T) {
	ctx := context.Background()
	vs, g, emb := setupTestVectorStore(t)
	docs := addDocs(t, g, 2, time.Now())
	if e := vs.Rebuild(ctx); e != nil {
		t.Fatal(e)
	}
	if e := vs.Save(); e != nil {
		t.Fatal(e)
	}
	records := map[string][]byte{}
	var index bytes.Buffer
	if e := vs.SnapshotMain(ctx, "test", map[string]bool{docs[0].ID: true}, func(k, v []byte) error { records[string(k)] = append([]byte(nil), v...); return nil }, func(r io.Reader, _ int64) error { _, e := io.Copy(&index, r); return e }); e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	p, e := OpenBadger(filepath.Join(dir, "vec.db"), filepath.Join(dir, "vec.idx"), false)
	if e != nil {
		t.Fatal(e)
	}
	e = p.Restore(ctx, func(set func([]byte, []byte) error) error {
		for k, v := range records {
			if e := set([]byte(k), v); e != nil {
				return e
			}
		}
		return nil
	})
	if e != nil {
		t.Fatal(e)
	}
	w, e := p.CreateIndex()
	if e != nil {
		t.Fatal(e)
	}
	if _, e = index.WriteTo(w); e != nil {
		t.Fatal(e)
	}
	if e = w.Close(); e != nil {
		t.Fatal(e)
	}
	p.Close()
	restored, e := NewReadOnly(g, emb, "test", filepath.Join(dir, "vec.idx"), filepath.Join(dir, "vec.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer restored.Close()
	if _, e = restored.Load(); e != nil {
		t.Fatal(e)
	}
	if _, ok := restored.Vector(docs[0].ID); !ok {
		t.Fatal("main vector missing")
	}
	if _, ok := restored.Vector(docs[1].ID); ok {
		t.Fatal("unrooted vector exported")
	}
}

func TestIndexSaveFailureKeepsPrevious(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vec.idx")
	if e := os.WriteFile(path, []byte("previous"), 0600); e != nil {
		t.Fatal(e)
	}
	writer, e := newAtomicIndex(path)
	if e != nil {
		t.Fatal(e)
	}
	w := writer.(*atomicIndex)
	if e = w.file.Close(); e != nil {
		t.Fatal(e)
	}
	if _, e = w.Write([]byte("replacement")); e == nil {
		t.Fatal("closed-file write succeeded")
	}
	if e = w.Close(); e == nil {
		t.Fatal("failed save succeeded")
	}
	got, e := os.ReadFile(path)
	if e != nil || string(got) != "previous" {
		t.Fatalf("failed save replaced index: %q %v", got, e)
	}
}
