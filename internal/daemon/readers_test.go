package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestReadFallbackWaitIsCancellable(t *testing.T) {
	db := t.TempDir()
	writer, err := TryLock(db)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	client, reader, err := ConnectOrReadLock(ctx, db)
	if client != nil || reader != nil || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrOwned) {
		t.Fatalf("blocked reader: %v", err)
	}
	if elapsed := time.Since(started); elapsed < 75*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("wait did not respect deadline: %s", elapsed)
	}
}

func TestReaderDiscoversOwnerDuringStartup(t *testing.T) {
	root := t.TempDir()
	lock, err := TryLock(filepath.Join(root, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	type result struct {
		client *Client
		lock   *Lock
		err    error
	}
	done := make(chan result, 1)
	go func() { c, l, e := ConnectOrReadLock(context.Background(), lock.Path); done <- result{c, l, e} }()
	select {
	case r := <-done:
		if r.lock != nil {
			r.lock.Close()
		}
		t.Fatalf("returned before endpoint publication: %v", r.err)
	case <-time.After(100 * time.Millisecond):
	}
	server, err := Serve(context.Background(), lock, root, func(context.Context, Request) (Response, error) { return Response{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	select {
	case r := <-done:
		if r.lock != nil {
			r.lock.Close()
		}
		if r.err != nil || r.client == nil || r.lock != nil {
			t.Fatalf("startup routing: %+v", r)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("reader did not discover endpoint")
	}
}

// A direct writer waits out a direct reader rather than failing at once,
// as OpenWaiting did before the daemon existed.
func TestWriteLockWaitsForReader(t *testing.T) {
	db := t.TempDir()
	reader, err := TryReadLock(db)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		reader.Close()
	}()
	started := time.Now()
	writer, err := WriteLock(context.Background(), db)
	if err != nil {
		t.Fatalf("writer did not wait for the reader: %v", err)
	}
	defer writer.Close()
	if elapsed := time.Since(started); elapsed < 100*time.Millisecond {
		t.Fatalf("writer took the lock while a reader held it (%s)", elapsed)
	}
}

// A writer still gives up once the wait runs out, reporting the database as owned.
func TestWriteLockGivesUpAfterDeadline(t *testing.T) {
	db := t.TempDir()
	reader, err := TryReadLock(db)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := WriteLock(ctx, db); !errors.Is(err, ErrOwned) {
		t.Fatalf("expected ErrOwned after the deadline, got %v", err)
	}
}
