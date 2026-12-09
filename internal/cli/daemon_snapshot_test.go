package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestResponseGenerationMatchesConcurrentPublication(t *testing.T) {
	root := t.TempDir()
	cfg := &config.Config{ConfigDir: root, Graph: config.GraphConfig{DBPath: filepath.Join(root, "db")}}
	o, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := o.serve(ctx); err != nil {
		t.Fatal(err)
	}
	publish := func(n int) error {
		return o.graph.ReplaceFile(ctx, "a.go", []*graph.Node{{ID: "a", Name: fmt.Sprint(n), FilePath: "a.go", Type: graph.NodeFunction}}, nil)
	}
	if err := publish(1); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		for i := 2; i < 100; i++ {
			if err := publish(i); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	client, err := daemon.Discover(cfg.Graph.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		response, err := client.Call(ctx, daemon.Request{Operation: "query"})
		if err != nil {
			t.Fatal(err)
		}
		var nodes []*graph.Node
		if err := json.Unmarshal(response.Payload, &nodes); err != nil {
			t.Fatal(err)
		}
		if len(nodes) != 1 {
			t.Fatalf("nodes: %d", len(nodes))
		}
		n, err := strconv.ParseUint(nodes[0].Name, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if n != response.Generation {
			t.Fatalf("node publication %d stamped as %d", n, response.Generation)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
