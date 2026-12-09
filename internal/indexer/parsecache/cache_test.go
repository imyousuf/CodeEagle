package parsecache

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dgraph-io/badger/v4"

	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func testCache(t *testing.T) *Cache {
	t.Helper()
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return New(db)
}

func TestSnapshotSurvivesArtifactGC(t *testing.T) {
	c := testCache(t)
	ctx := context.Background()
	k := key()
	if err := c.Put(ctx, k, &Entry{FilePath: k.Path}); err != nil {
		t.Fatal(err)
	}
	txn := c.db.NewTransaction(false)
	defer txn.Discard()
	snapshot := WithReadTransaction(ctx, c.db, txn)
	raw, _ := k.Bytes()
	if err := c.db.Update(func(txn *badger.Txn) error { return txn.Delete(raw) }); err != nil {
		t.Fatal(err)
	}
	if _, hit, err := c.Get(ctx, k); err != nil || hit {
		t.Fatalf("current read hit=%v err=%v", hit, err)
	}
	if _, hit, err := c.Get(snapshot, k); err != nil || !hit {
		t.Fatalf("snapshot read hit=%v err=%v", hit, err)
	}
}

func TestForeignSnapshotIgnored(t *testing.T) {
	c, other := testCache(t), testCache(t)
	ctx := context.Background()
	k := key()
	if err := c.Put(ctx, k, &Entry{FilePath: k.Path}); err != nil {
		t.Fatal(err)
	}
	txn := other.db.NewTransaction(false)
	defer txn.Discard()
	if _, hit, err := c.Get(WithReadTransaction(ctx, other.db, txn), k); err != nil || !hit {
		t.Fatalf("foreign snapshot hit=%v err=%v", hit, err)
	}
}

func TestPersistenceLosslessNamesAndConfigHash(t *testing.T) {
	dir := t.TempDir()
	open := func() *badger.DB {
		db, err := badger.Open(badger.DefaultOptions(dir).WithLogger(nil))
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	k := key()
	k.Path = " odd\tname\n\xff.go"
	entry := &Entry{FilePath: k.Path, Nodes: []*graph.Node{{ID: "f", Name: "raw\xff", FilePath: k.Path}}, Tokens: map[string][]string{"f": {"raw"}}}
	if err := New(db).Put(context.Background(), k, entry); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	got, hit, err := New(db).GetOrParse(context.Background(), k, nil)
	if err != nil || !hit || !reflect.DeepEqual(got, entry) {
		t.Fatalf("reopen %v %v %+v", hit, err, got)
	}
	a, err := HashConfig(map[string]bool{"sections": true, "other": false})
	if err != nil {
		t.Fatal(err)
	}
	b, err := HashConfig(map[string]bool{"other": false, "sections": true})
	if err != nil || a != b {
		t.Fatalf("unstable config hash %v", err)
	}
	b, _ = HashConfig(map[string]bool{"sections": false, "other": false})
	if a == b {
		t.Fatal("config change did not change fingerprint")
	}
	raw, err := k.Bytes()
	if err != nil || !bytes.HasPrefix(raw, []byte("pc\x00repo\x00go/v1\x00config\x00")) {
		t.Fatalf("bad key %q %v", raw, err)
	}
	invalid := k
	invalid.Path = "bad\x00path"
	if _, err := invalid.Bytes(); err == nil {
		t.Fatal("ambiguous NUL component accepted")
	}
}

type countedBlob struct {
	calls int
	data  []byte
}

func (r *countedBlob) Read(context.Context, string) ([]byte, error) { r.calls++; return r.data, nil }
func TestParseBlobHitSkipsGitAndParser(t *testing.T) {
	c := testCache(t)
	reader := &countedBlob{data: []byte("package p\nfunc BlobOnly(){}\n")}
	k := key()
	if _, hit, err := c.ParseBlob(context.Background(), k, golang.NewParser(), reader); err != nil || hit {
		t.Fatalf("miss %v %v", hit, err)
	}
	if _, hit, err := c.ParseBlob(context.Background(), k, nil, nil); err != nil || !hit {
		t.Fatalf("hit %v %v", hit, err)
	}
	if reader.calls != 1 {
		t.Fatalf("blob reads=%d", reader.calls)
	}
}

func TestCanceledLoaderDoesNotPublish(t *testing.T) {
	c := testCache(t)
	ctx, cancel := context.WithCancel(context.Background())
	if _, _, err := c.GetOrParse(ctx, key(), func(context.Context) (*Entry, error) { cancel(); return &Entry{}, nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled loader %v", err)
	}
	if _, hit, err := c.Get(context.Background(), key()); err != nil || hit {
		t.Fatalf("published canceled result %v %v", hit, err)
	}
}
func key() Key {
	return Key{RepositoryID: "repo", ParserVersion: "go/v1", ConfigHash: "config", Path: "p/file.go", Blob: "blob"}
}
func TestHitSkipsParsingAndEveryKeyComponentInvalidates(t *testing.T) {
	c := testCache(t)
	ctx := context.Background()
	calls := 0
	parse := func(context.Context) (*Entry, error) {
		calls++
		return &Entry{Nodes: []*graph.Node{{ID: "f", Name: "Func", Properties: map[string]string{"x": "original"}}}}, nil
	}
	k := key()
	entry, hit, err := c.GetOrParse(ctx, k, parse)
	if err != nil || hit || calls != 1 {
		t.Fatalf("miss %v %v %d", hit, err, calls)
	}
	entry.Nodes[0].Properties["x"] = "mutated"
	again, hit, err := c.GetOrParse(ctx, k, parse)
	if err != nil || !hit || calls != 1 || again.Nodes[0].Properties["x"] != "original" {
		t.Fatalf("hit/alias %v %v %d %+v", hit, err, calls, again)
	}
	for _, change := range []func(*Key){func(k *Key) { k.ParserVersion = "go/v2" }, func(k *Key) { k.ConfigHash = "other" }, func(k *Key) { k.Path = "renamed.go" }, func(k *Key) { k.Blob = "newblob" }, func(k *Key) { k.RepositoryID = "otherrepo" }} {
		next := k
		change(&next)
		if _, hit, err := c.GetOrParse(ctx, next, parse); err != nil || hit {
			t.Fatalf("key not isolated %+v hit=%v err=%v", next, hit, err)
		}
	}
	if calls != 6 {
		t.Fatalf("parse calls=%d", calls)
	}
}
func TestConcurrentMissesParseOnceAndWaiterCanCancel(t *testing.T) {
	c := testCache(t)
	ctx := context.Background()
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	parse := func(context.Context) (*Entry, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		return &Entry{}, nil
	}
	var wg sync.WaitGroup
	errs := make(chan error, 21)
	wg.Add(1)
	go func() { defer wg.Done(); _, _, err := c.GetOrParse(ctx, key(), parse); errs <- err }()
	<-entered
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := c.GetOrParse(canceled, key(), parse); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter cancellation %v", err)
	}
	for range 20 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _, err := c.GetOrParse(ctx, key(), parse); errs <- err }()
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("parsed %d times", calls.Load())
	}
}
func TestFailedParseIsNeverCached(t *testing.T) {
	c := testCache(t)
	ctx := context.Background()
	if _, _, err := c.GetOrParse(ctx, key(), func(context.Context) (*Entry, error) { return nil, errors.New("parse failed") }); err == nil {
		t.Fatal("lost parser error")
	}
	if _, hit, err := c.Get(ctx, key()); err != nil || hit {
		t.Fatalf("cached failure %v %v", hit, err)
	}
}
func TestParseStoresEvidenceLocalEdgesAndTokens(t *testing.T) {
	c := testCache(t)
	k := key()
	entry, hit, err := c.Parse(context.Background(), k, golang.NewParser(), []byte("package p\nfunc Caller(){ Missing() }\nfunc Local(){}\n"))
	if err != nil || hit {
		t.Fatalf("parse %v %v", hit, err)
	}
	foundRef, foundSym, foundToken := false, false, false
	for _, r := range entry.References {
		if r.Name == "Missing" {
			foundRef = true
		}
	}
	for _, s := range entry.Symbols {
		if s.Name == "Caller" {
			foundSym = true
		}
	}
	for _, ts := range entry.Tokens {
		for _, s := range ts {
			if s == "caller" {
				foundToken = true
			}
		}
	}
	if !foundRef || !foundSym || !foundToken {
		t.Fatalf("missing evidence: %+v", entry)
	}
	ids := map[string]bool{}
	for _, n := range entry.Nodes {
		ids[n.ID] = true
	}
	for _, e := range entry.Edges {
		if !ids[e.SourceID] || !ids[e.TargetID] {
			t.Fatalf("cached nonlocal edge %+v", e)
		}
	}
	if _, hit, err := c.Parse(context.Background(), k, parser.Parser(nil), nil); err != nil || !hit {
		t.Fatalf("hit invoked parser: %v %v", hit, err)
	}
}
