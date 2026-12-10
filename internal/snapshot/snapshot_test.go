package snapshot

import (
	"archive/tar"
	"context"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/snapshot/remote"
	"io"
	"strings"
	"testing"
)

func TestVerifiedRoundTripAndCorruption(t *testing.T) {
	ctx := context.Background()
	store, e := remote.Open(ctx, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	seed := Manifest{RepositoryID: "repo", Commit: "commit", Branch: "main", CodeEagleVersion: "test"}
	m, e := Export(ctx, store, seed, 2, func(_ context.Context, w *tar.Writer) (Manifest, error) {
		return seed, WriteEntry(w, "graph/6b", []byte("value"))
	})
	if e != nil {
		t.Fatal(e)
	}
	chosen, e := Choose(ctx, store, "repo", "", func(string) bool { return true })
	if e != nil || chosen.SHA256 != m.SHA256 {
		t.Fatalf("choose %+v %v", chosen, e)
	}
	var value string
	e = Download(ctx, store, chosen, func(r *tar.Reader) error {
		h, e := r.Next()
		if e != nil {
			return e
		}
		if h.Name != "graph/6b" {
			t.Fatal(h.Name)
		}
		b, e := io.ReadAll(r)
		value = string(b)
		return e
	})
	if e != nil || value != "value" {
		t.Fatalf("round trip %q %v", value, e)
	}
	if e = store.Put(ctx, m.Archive, strings.NewReader("corrupt"), 7); e != nil {
		t.Fatal(e)
	}
	if e = Download(ctx, store, m, func(*tar.Reader) error { return nil }); e == nil {
		t.Fatal("corruption accepted")
	}
}

func TestRetentionAndAncestorSelection(t *testing.T) {
	ctx := context.Background()
	store, e := remote.Open(ctx, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	publish := func(commit string, keep int) {
		t.Helper()
		seed := Manifest{RepositoryID: "repo", Commit: commit, Branch: "main"}
		if _, e := Export(ctx, store, seed, keep, func(context.Context, *tar.Writer) (Manifest, error) { return seed, nil }); e != nil {
			t.Fatal(e)
		}
	}
	for _, commit := range []string{"first", "second", "third"} {
		publish(commit, 3)
	}
	m, e := Choose(ctx, store, "repo", "", func(c string) bool { return c == "first" })
	if e != nil || m.Commit != "first" {
		t.Fatalf("ancestor %+v %v", m, e)
	}
	m, e = Choose(ctx, store, "repo", "second", func(string) bool { return false })
	if e != nil || m.Commit != "second" {
		t.Fatalf("explicit %+v %v", m, e)
	}
	publish("fourth", 2)
	objects, e := store.List(ctx, "repo/snapshots/")
	if e != nil {
		t.Fatal(e)
	}
	if len(objects) != 4 {
		t.Fatalf("retained %d objects (want 2 pairs)", len(objects))
	}
	m, e = Choose(ctx, store, "repo", "", func(string) bool { return false })
	if e != nil || m.Commit != "fourth" {
		t.Fatalf("fallback %+v %v", m, e)
	}
}

type failedUpload struct{ remote.Store }

func (f failedUpload) Put(context.Context, string, io.Reader, int64) error {
	return fmt.Errorf("upload failed")
}
func TestFailedUploadCancelsArchiveProducer(t *testing.T) {
	ctx := context.Background()
	store, e := remote.Open(ctx, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	_, e = Export(ctx, failedUpload{store}, Manifest{RepositoryID: "repo"}, 2, func(ctx context.Context, _ *tar.Writer) (Manifest, error) { <-ctx.Done(); return Manifest{}, ctx.Err() })
	if e == nil {
		t.Fatal("upload failure accepted")
	}
	objects, e := store.List(ctx, "")
	if e != nil || len(objects) != 0 {
		t.Fatalf("failed export published objects: %+v %v", objects, e)
	}
}
