package gitutil

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func writeBlob(t *testing.T, root string, b []byte) string {
	t.Helper()
	cmd := exec.Command("git", "hash-object", "-w", "--stdin")
	cmd.Dir = root
	cmd.Stdin = bytes.NewReader(b)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func TestBatchReaderNonBlobEmptyAndConcurrentReads(t *testing.T) {
	root := newRepo(t)
	ctx := context.Background()
	empty := writeBlob(t, root, nil)
	oid := writeBlob(t, root, []byte("one\x00blob"))
	tree, err := runGit(root, "rev-parse", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewBlobReader(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Read(ctx, tree); !errors.Is(err, ErrNotBlob) {
		t.Fatalf("tree read %v", err)
	}
	got, err := r.Read(ctx, empty)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty blob %v %v", got, err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := r.Read(ctx, oid)
			if err == nil && !bytes.Equal(got, []byte("one\x00blob")) {
				err = errors.New("concurrent frame mismatch")
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Read(ctx, "HEAD:path\nother"); err == nil {
		t.Fatal("non-OID request accepted")
	}
	n, err := r.ReadTo(ctx, oid, io.Discard)
	if err != nil || n != 8 {
		t.Fatalf("stream length %d %v", n, err)
	}
}

type blockedBlobWriter struct{ entered, release chan struct{} }

func (w blockedBlobWriter) Write(p []byte) (int, error) {
	select {
	case <-w.entered:
	default:
		close(w.entered)
	}
	<-w.release
	return len(p), nil
}
func TestBatchReaderCancellationWaitingAndCloseDuringRead(t *testing.T) {
	root := newRepo(t)
	ctx := context.Background()
	oid := writeBlob(t, root, bytes.Repeat([]byte("bytes"), 1<<20))
	r, err := NewBlobReader(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	w := blockedBlobWriter{entered: make(chan struct{}), release: make(chan struct{})}
	result := make(chan error, 1)
	go func() { _, err := r.ReadTo(ctx, oid, w); result <- err }()
	<-w.entered
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := r.Read(canceled, oid); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting context %v", err)
	}
	// Close must reap git even while a caller's destination writer is blocked.
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	close(w.release)
	if err := <-result; err == nil {
		t.Fatal("read succeeded after stream was interrupted")
	}
}
func TestBatchReaderLargeBinaryAndMissingObject(t *testing.T) {
	root := newRepo(t)
	ctx := context.Background()
	large := bytes.Repeat([]byte{0, 255, '\n', 'x', '\r'}, 1<<20)
	oid := writeBlob(t, root, large)
	small := []byte("\x00small\n")
	other := writeBlob(t, root, small)
	reader, err := NewBlobReader(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	for _, tc := range []struct {
		oid  string
		want []byte
	}{{oid, large}, {other, small}, {oid, large}} {
		got, err := reader.Read(ctx, tc.oid)
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Fatalf("binary read bytes=%d err=%v", len(got), err)
		}
	}
	if _, err := reader.Read(ctx, strings.Repeat("0", 40)); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("missing object %v", err)
	}
	got, err := reader.Read(ctx, other)
	if err != nil || !bytes.Equal(got, small) {
		t.Fatalf("missing desynchronized stream: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Read(ctx, other); !errors.Is(err, ErrBlobReaderClosed) {
		t.Fatalf("closed read %v", err)
	}
}
func TestRawDiffPreservesNamesAndObjectIDs(t *testing.T) {
	root := newRepo(t)
	oldName := " old\tname\n.go"
	renamed := "new\tname\n.go"
	write(t, root, oldName, "package p\nfunc Old(){}\n")
	write(t, root, "delete.bin", "binary\x00data")
	write(t, root, "edit.go", "package p\nfunc Before(){}\n")
	commit(t, root, "before")
	base, _ := GetCurrentHEAD(root)
	if err := os.Rename(filepath.Join(root, oldName), filepath.Join(root, renamed)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "delete.bin")); err != nil {
		t.Fatal(err)
	}
	write(t, root, "add.go", "package p\nfunc Added(){}\n")
	write(t, root, "edit.go", "package p\nfunc After(){}\n")
	commit(t, root, "after")
	changes, err := RawDiff(context.Background(), root, base, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]RawChange{}
	for _, c := range changes {
		byPath[c.Path] = c
	}
	if len(changes) != 4 {
		t.Fatalf("changes %+v", changes)
	}
	r := byPath[renamed]
	if r.Status != "R100" || r.OldPath != oldName || r.OldOID != r.NewOID || len(r.NewOID) != 40 {
		t.Fatalf("rename %+v", r)
	}
	for p, status := range map[string]string{"add.go": "A", "delete.bin": "D", "edit.go": "M"} {
		if byPath[p].Status != status {
			t.Fatalf("%s %+v", p, byPath[p])
		}
	}
	reader, err := NewBlobReader(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	body, err := reader.Read(context.Background(), byPath["edit.go"].OldOID)
	if err != nil || string(body) != "package p\nfunc Before(){}\n" {
		t.Fatalf("old blob %q %v", body, err)
	}
	same, err := RawDiff(context.Background(), root, "HEAD", "HEAD")
	if err != nil || len(same) != 0 {
		t.Fatalf("equal diff %v %v", same, err)
	}
	if _, err := RawDiff(context.Background(), root, "--invalid-option", "HEAD"); err == nil {
		t.Fatal("invalid revision accepted")
	}
}
func TestRawDiffRejectsTruncatedRecords(t *testing.T) {
	for _, data := range []string{":100644 100644 ", ":100644 100644 " + strings.Repeat("a", 40) + " " + strings.Repeat("b", 40) + " R100\x00old\x00"} {
		if got, err := parseRawDiff([]byte(data)); err == nil {
			t.Fatalf("accepted truncated %q => %v", data, got)
		}
	}
	got, err := parseRawDiff(nil)
	if err != nil || !reflect.DeepEqual(got, []RawChange(nil)) {
		t.Fatalf("empty %v %v", got, err)
	}
}

func TestSHA256ObjectsAndRawFilenameBytes(t *testing.T) {
	root := t.TempDir()
	init := exec.Command("git", "init", "-q", "--object-format=sha256", root)
	if out, err := init.CombinedOutput(); err != nil {
		t.Skipf("git SHA256 repos unavailable: %v %s", err, out)
	}
	data := []byte{0, 255, 1, '\n'}
	oid := writeBlob(t, root, data)
	if len(oid) != 64 {
		t.Fatalf("expected SHA256 OID, got %q", oid)
	}
	r, err := NewBlobReader(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, err := r.Read(context.Background(), oid)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("SHA256 read %v %v", got, err)
	}
	tree := func(input string) string {
		cmd := exec.Command("git", "mktree", "-z")
		cmd.Dir = root
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	path := " raw\t\n\xff.bin"
	old := tree("")
	head := tree("100644 blob " + oid + "\t" + path + "\x00")
	changes, err := RawDiff(context.Background(), root, old, head)
	if err != nil || len(changes) != 1 || changes[0].Path != path || changes[0].NewOID != oid || changes[0].OldOID != strings.Repeat("0", 64) {
		t.Fatalf("SHA256 raw diff %+v %v", changes, err)
	}
}
