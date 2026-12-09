package cli

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestOwnerSession(t *testing.T) {
	root := t.TempDir()
	cfg := &config.Config{ConfigDir: root, Graph: config.GraphConfig{DBPath: filepath.Join(root, "db")}}
	owner, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	ctx := context.Background()
	entered, finish := make(chan struct{}), make(chan struct{})
	var finishOnce sync.Once
	unblock := func() { finishOnce.Do(func() { close(finish) }) }
	defer unblock()
	owner.index = func(ctx context.Context, cfg *config.Config, _ []string) error {
		store, _, err := ownerSyncStore(ctx, cfg, nil)
		if err != nil {
			return err
		}
		defer store.Close()
		close(entered)
		<-finish
		return store.AddNode(ctx, &graph.Node{ID: "node", Name: "Visible", Type: graph.NodeFunction})
	}
	if err := owner.serve(ctx); err != nil {
		t.Fatal(err)
	}
	client, err := daemon.Discover(cfg.Graph.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := client.Call(ctx, daemon.Request{Operation: "index"}); done <- err }()
	<-entered
	// A running index request does not serialize graph readers.
	response, err := client.Call(ctx, daemon.Request{Operation: "status"})
	if err != nil {
		t.Fatal(err)
	}
	var stats graph.GraphStats
	if err := json.Unmarshal(response.Payload, &stats); err != nil {
		t.Fatal(err)
	}
	if stats.NodeCount != 0 {
		t.Fatalf("unexpected nodes: %d", stats.NodeCount)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	remote := &daemon.GraphClient{Client: client}
	nodes, err := remote.QueryNodes(ctx, graph.NodeFilter{NameMatch: func(name string) bool { return name == "Visible" }})
	if err != nil || len(nodes) != 1 {
		t.Fatalf("remote query: %+v %v", nodes, err)
	}
	if err := remote.DeleteNode(ctx, "node"); !errors.Is(err, daemon.ErrReadOnly) {
		t.Fatal(err)
	}
	alias := *cfg
	alias.ConfigDir = filepath.Join(root, "another-config")
	if second, err := openDaemonOwner(&alias); !errors.Is(err, daemon.ErrOwned) {
		if second != nil {
			second.Close()
		}
		t.Fatalf("second config owner: %v", err)
	}
	owner.Close()
	// Owner shutdown releases both Badger and daemon.lock in the right order.
	reopened, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	reopened.Close()
}
