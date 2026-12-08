package daemon

import (
	"context"
	"encoding/json"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"path/filepath"
	"testing"
)

type preparationReader struct {
	graph.Store
	closed bool
}

func (r *preparationReader) Close() error { r.closed = true; return nil }
func (r *preparationReader) Stats(context.Context) (*graph.GraphStats, error) {
	return &graph.GraphStats{}, nil
}

func TestReadStorePreparesAfterClosingReader(t *testing.T) {
	db := t.TempDir()
	ready := false
	var opened []*preparationReader
	s := &ReadStore{Database: db, Open: func(context.Context) (graph.Store, error) {
		r := &preparationReader{}
		opened = append(opened, r)
		return r, nil
	}, NeedsPrepare: func(context.Context, graph.Store) (bool, error) { return !ready, nil }, Prepare: func(context.Context) error {
		for _, r := range opened {
			if !r.closed {
				t.Fatal("preparation retains a reader")
			}
		}
		if lock, err := TryReadLock(db); err == nil {
			lock.Close()
			t.Fatal("preparation lacks exclusive lease")
		}
		ready = true
		return nil
	}}
	if _, err := s.Stats(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !ready || len(opened) < 2 {
		t.Fatal("did not prepare and reopen")
	}
	for _, r := range opened {
		if !r.closed {
			t.Fatal("reader leaked")
		}
	}
	if _, err := s.Stats(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestGraphClientCarriesBranchAndRejectsOldDaemon(t *testing.T) {
	for _, echo := range []bool{false, true} {
		t.Run(map[bool]string{false: "old", true: "branch-aware"}[echo], func(t *testing.T) {
			root := t.TempDir()
			lock, err := TryLock(filepath.Join(root, "db"))
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			server, err := Serve(context.Background(), lock, root, func(_ context.Context, r Request) (Response, error) {
				if r.Branch != "feature" {
					t.Errorf("branch lost: %q", r.Branch)
				}
				b, _ := json.Marshal(&graph.GraphStats{})
				out := Response{Payload: b}
				if echo {
					out.Branch = r.Branch
				}
				return out, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			client, err := Discover(lock.Path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = (&GraphClient{Client: client, Branch: "feature"}).Stats(context.Background())
			if (err == nil) != echo {
				t.Fatalf("echo=%v error=%v", echo, err)
			}
		})
	}
}
