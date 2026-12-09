package remote

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openFileStore(t)
	exerciseStore(t, s)

	// exerciseStore left an empty object here. A short reader must not replace it,
	// and must not create a key that did not exist.
	if err := s.Put(ctx, "dir/a.txt", strings.NewReader("nope"), 2); !errors.Is(err, errSize) {
		t.Fatalf("size mismatch: %v", err)
	}
	if got := readObject(t, s, "dir/a.txt"); got != "" {
		t.Fatalf("mismatched put replaced the object with %q", got)
	}
	if err := s.Put(ctx, "dir/new.txt", strings.NewReader("nope"), 2); !errors.Is(err, errSize) {
		t.Fatalf("size mismatch on a new key: %v", err)
	}
	if _, err := s.Stat(ctx, "dir/new.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("mismatched put created an object: %v", err)
	}

	err := s.Put(ctx, "dir/partial.txt", io.MultiReader(strings.NewReader("abc"), errReader{}), -1)
	if err == nil {
		t.Fatal("put of a failing reader succeeded")
	}
	if _, statErr := s.Stat(ctx, "dir/partial.txt"); !errors.Is(statErr, ErrNotFound) {
		t.Fatalf("partial object visible: %v", statErr)
	}
	root := s.(*fileStore).root
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), partialPrefix) {
			t.Fatalf("partial file left behind: %s", e.Name())
		}
		walkPartials(t, filepath.Join(root, e.Name()))
	}
}

func walkPartials(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), partialPrefix) {
			t.Fatalf("partial file left behind: %s", e.Name())
		}
	}
}

func TestFileRejectsEscapingKeys(t *testing.T) {
	s := openFileStore(t)
	ctx := context.Background()
	for _, key := range []string{"../x", "/abs", `a\b`, "a//b", "", ".", "a/../b"} {
		err := s.Put(ctx, key, strings.NewReader("x"), 1)
		if err == nil {
			t.Fatalf("put %q succeeded", key)
		}
	}
}

func openFileStore(t *testing.T) Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "snaps"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func exerciseStore(t *testing.T, s Store) {
	t.Helper()
	ctx := context.Background()
	puts := map[string]string{
		"dir/a.txt": "alpha",
		"dir/b.txt": "bravo",
		"z.txt":     "zulu",
	}
	for key, body := range puts {
		if err := s.Put(ctx, key, strings.NewReader(body), int64(len(body))); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}
	if got := readObject(t, s, "dir/a.txt"); got != "alpha" {
		t.Fatalf("get %q", got)
	}
	info, err := s.Stat(ctx, "dir/b.txt")
	if err != nil {
		t.Fatal(err)
	}
	if info.Key != "dir/b.txt" || info.Size != 5 {
		t.Fatalf("stat %+v", info)
	}
	listed, err := s.List(ctx, "dir/")
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].Key != "dir/a.txt" || listed[1].Key != "dir/b.txt" {
		t.Fatalf("list prefix %+v", listed)
	}
	all, err := s.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].Key != "dir/a.txt" || all[2].Key != "z.txt" {
		t.Fatalf("list all %+v", all)
	}
	empty, err := s.List(ctx, "missing/")
	if err != nil {
		t.Fatal(err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty list %#v", empty)
	}
	if err := s.Delete(ctx, "z.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "z.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get deleted: %v", err)
	}
	if _, err := s.Stat(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stat missing: %v", err)
	}
	if err := s.Delete(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing: %v", err)
	}
	if err := s.Put(ctx, "dir/a.txt", bytes.NewReader(nil), 0); err != nil {
		t.Fatal(err)
	}
	if got := readObject(t, s, "dir/a.txt"); got != "" {
		t.Fatalf("empty object %q", got)
	}
}
