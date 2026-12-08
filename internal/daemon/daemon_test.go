package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type directRead struct {
	graph.Store
	closed *bool
}

func (s directRead) GetNode(context.Context, string) (*graph.Node, error) {
	return &graph.Node{ID: "direct"}, nil
}
func (s directRead) Close() error { *s.closed = true; return nil }
func TestReadStoreDirectLease(t *testing.T) {
	db := filepath.Join(t.TempDir(), "db")
	closed := false
	store := &ReadStore{Database: db, Open: func(context.Context) (graph.Store, error) {
		if lock, err := TryLock(db); !errors.Is(err, ErrOwned) {
			if lock != nil {
				lock.Close()
			}
			t.Fatalf("opener ran without lock: %v", err)
		}
		return directRead{closed: &closed}, nil
	}}
	n, err := store.GetNode(context.Background(), "id")
	if err != nil || n.ID != "direct" || !closed {
		t.Fatalf("direct read: %+v %v closed=%v", n, err, closed)
	}
	lock, err := TryLock(db)
	if err != nil {
		t.Fatal("lease leaked lock:", err)
	}
	lock.Close()
	store.Open = func(context.Context) (graph.Store, error) { return nil, errors.New("open failed") }
	if _, err := store.GetNode(context.Background(), "id"); err == nil {
		t.Fatal("open failure lost")
	}
	lock, err = TryLock(db)
	if err != nil {
		t.Fatal("failed open leaked lock:", err)
	}
	lock.Close()
}

func TestLockCanonicalDatabase(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "db")
	lock, err := TryLock(db)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(db, alias); err != nil {
		t.Fatal(err)
	}
	if second, err := TryLock(alias); !errors.Is(err, ErrOwned) {
		if second != nil {
			second.Close()
		}
		t.Fatalf("second owner accepted: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := TryLock(alias)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
}
func TestStaleSocketAndVersion(t *testing.T) {
	root := t.TempDir()
	cfg := filepath.Join(root, "cfg")
	if err := os.Mkdir(cfg, 0700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(cfg, "codeeagle.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	stale.Close()
	db := filepath.Join(root, "db")
	lock, err := TryLock(db)
	if err != nil {
		t.Fatal(err)
	}
	server, err := Serve(context.Background(), lock, cfg, func(_ context.Context, r Request) (Response, error) {
		if r.Operation == "panic" {
			panic("fixture")
		}
		return Response{View: r.ViewRoot, Payload: json.RawMessage(`{"ok":true}`)}, nil
	})
	if err != nil {
		lock.Close()
		t.Fatal(err)
	}
	defer server.Release()
	client, err := Discover(db)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Call(context.Background(), Request{Operation: "query", ViewRoot: "view"})
	if err != nil || response.View != "view" {
		t.Fatalf("response=%+v err=%v", response, err)
	}
	if _, err := client.Call(context.Background(), Request{Version: Version + 1}); err == nil {
		t.Fatal("bad version accepted")
	}
	if _, err := client.Call(context.Background(), Request{Operation: "panic"}); err == nil {
		t.Fatal("panic not reported")
	}
	if _, err := client.Call(context.Background(), Request{Operation: "ping"}); err != nil {
		t.Fatal("panic killed server:", err)
	}
	if _, err := TryLock(db); !errors.Is(err, ErrOwned) {
		t.Fatal("second daemon not refused")
	}
	if info, err := os.Stat(socket); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("socket permissions: %v %v", info, err)
	}
}
func TestFallbackRequiresLock(t *testing.T) {
	db := filepath.Join(t.TempDir(), "db")
	_, lock, err := ConnectOrLock(context.Background(), db)
	if err != nil || lock == nil {
		t.Fatalf("direct fallback: %v", err)
	}
	defer lock.Close()
	// A lock holder with no ready endpoint must not trigger direct fallback.
	_, fallback, err := ConnectOrLock(context.Background(), db)
	if !errors.Is(err, ErrOwned) || fallback != nil {
		t.Fatalf("unsafe fallback: %v", err)
	}
}
func TestClientCancellationAndServerDrain(t *testing.T) {
	root := t.TempDir()
	lock, err := TryLock(filepath.Join(root, "db"))
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	server, err := Serve(context.Background(), lock, root, func(ctx context.Context, _ Request) (Response, error) {
		close(entered)
		<-ctx.Done()
		return Response{}, ctx.Err()
	})
	if err != nil {
		lock.Close()
		t.Fatal(err)
	}
	client, err := Discover(lock.Path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := client.Call(ctx, Request{}); done <- err }()
	<-entered
	if err := <-done; err == nil {
		t.Fatal("cancelled request succeeded")
	}
	if err := server.Release(); err != nil {
		t.Fatal(err)
	}
	again, err := TryLock(lock.Path)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
}
