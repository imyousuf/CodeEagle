package daemon

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

func TestSymbolFreshTransportAndDirectPreparation(t *testing.T) {
	ctx := WithFresh(context.Background(), true)
	db := t.TempDir()
	prepared := 0
	s := &ReadStore{Database: db, NeedsPrepare: func(context.Context, graph.Store) (bool, error) { return false, nil }, Prepare: func(context.Context) error {
		prepared++
		if lock, err := TryReadLock(db); err == nil {
			lock.Close()
			t.Fatal("fresh preparation lacks writer lease")
		}
		return nil
	}, Open: func(context.Context) (graph.Store, error) { return &preparationReader{}, nil }, SymbolFallback: func(context.Context, graph.Store, kitsearch.SymbolRequest) (*kitsearch.SymbolResult, error) {
		return &kitsearch.SymbolResult{}, nil
	}}
	if _, err := s.SymbolSearch(ctx, kitsearch.SymbolRequest{Method: "find_symbol", Name: "Saved"}); err != nil {
		t.Fatal(err)
	}
	if prepared != 1 {
		t.Fatalf("fresh ignored because manifest already existed: %d", prepared)
	}
	root := t.TempDir()
	lock, err := TryLock(filepath.Join(root, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	server, err := Serve(ctx, lock, root, func(_ context.Context, r Request) (Response, error) {
		if !r.Fresh || r.Operation != "find_symbol" {
			t.Errorf("lost fresh: %+v", r)
		}
		payload, _ := json.Marshal(kitsearch.SymbolResult{})
		return Response{Payload: payload}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := Discover(lock.Path)
	if err != nil {
		t.Fatal(err)
	}
	g := &GraphClient{Client: client}
	if _, err := g.SymbolSearch(ctx, kitsearch.SymbolRequest{Method: "find_symbol", Name: "Saved"}); err != nil {
		t.Fatal(err)
	}
}
