package cli

import (
	"context"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"path/filepath"
	"testing"
	"time"
)

func TestOwnerResumesRetirement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	root := t.TempDir()
	cfg := &config.Config{ConfigDir: root, Graph: config.GraphConfig{DBPath: filepath.Join(root, "db")}}
	owner, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	branch := owner.graph.View("feature", []string{"feature"})
	if err := branch.AddNode(ctx, &graph.Node{ID: "old", Name: "Old", Type: graph.NodeFunction, FilePath: "old.go"}); err != nil {
		t.Fatal(err)
	}
	// Simulate the durable logical retirement left by a stopped direct writer.
	if err := branch.LayerStorage().Update(ctx, "feature", func(txn *badger.Txn) error { return txn.Set([]byte("retired-scope\x00feature\x00"), []byte(`{}`)) }); err != nil {
		t.Fatal(err)
	}
	owner.Close()
	owner, err = openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.serve(ctx); err != nil {
		t.Fatal(err)
	}
	for {
		pending, err := owner.graph.HasPendingRetirements(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !pending {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("restart did not resume cleanup")
		case <-time.After(20 * time.Millisecond):
		}
	}
	if err := owner.graph.LayerStorage().Read(ctx, func(txn *badger.Txn) error {
		_, err := txn.Get([]byte("n:feature:old"))
		if err != badger.ErrKeyNotFound {
			t.Fatalf("physical row survived: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
