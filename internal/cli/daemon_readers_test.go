package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestDirectReadersShareLease(t *testing.T) {
	cfg := &config.Config{Graph: config.GraphConfig{DBPath: t.TempDir()}}
	writer, _, err := openBranchStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	writer.Close()
	first, _, err := openReadOnlyBranchStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, _, err := openReadOnlyBranchStore(cfg)
	if err != nil {
		t.Fatalf("second reader: %v", err)
	}
	defer second.Close()
	query := newQueryCmd()
	query.SetContext(context.WithValue(context.Background(), commandConfigKey{}, cfg))
	query.SetOut(&bytes.Buffer{})
	if err := query.RunE(query, nil); err != nil {
		t.Fatalf("routed CLI query with concurrent readers: %v", err)
	}
	// MCP fallback must coexist with both open CLI readers.
	if _, err := daemonReadStore(cfg).Stats(context.Background()); err != nil {
		t.Fatalf("MCP reader: %v", err)
	}
	if w, _, err := openBranchStore(cfg); !errors.Is(err, daemon.ErrOwned) {
		if w != nil {
			w.Close()
		}
		t.Fatalf("writer admitted with readers: %v", err)
	}
}

func TestReaderWaitsForDirectWriter(t *testing.T) {
	for _, mcp := range []bool{false, true} {
		t.Run(map[bool]string{false: "CLI", true: "MCP"}[mcp], func(t *testing.T) {
			cfg := &config.Config{Graph: config.GraphConfig{DBPath: t.TempDir()}}
			writer, _, err := openBranchStore(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			done := make(chan error, 1)
			go func() {
				if mcp {
					_, err := daemonReadStore(cfg).Stats(context.Background())
					done <- err
				} else {
					s, _, err := openReadOnlyBranchStore(cfg)
					if s != nil {
						s.Close()
					}
					done <- err
				}
			}()
			select {
			case err := <-done:
				t.Fatalf("reader returned before writer closed: %v", err)
			case <-time.After(150 * time.Millisecond):
			}
			writer.Close()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("reader did not resume")
			}
		})
	}
}

func TestLiveOwnerRoutesReaderAndRefusesWriter(t *testing.T) {
	root := t.TempDir()
	cfg := &config.Config{ConfigDir: root, Graph: config.GraphConfig{DBPath: filepath.Join(root, "db")}}
	owner, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.graph.AddNode(context.Background(), &graph.Node{ID: "owner", Name: "owner", Type: graph.NodeFunction}); err != nil {
		t.Fatal(err)
	}
	if err := owner.serve(context.Background()); err != nil {
		t.Fatal(err)
	}
	store := &daemon.ReadStore{Database: cfg.Graph.DBPath, Open: func(context.Context) (graph.Store, error) {
		t.Error("live owner bypassed")
		return (*embedded.BranchStore)(nil), errors.New("unexpected fallback")
	}}
	if _, err := store.GetNode(context.Background(), "owner"); err != nil {
		t.Fatal(err)
	}
	if w, _, err := openBranchStore(cfg); !errors.Is(err, daemon.ErrOwned) {
		if w != nil {
			w.Close()
		}
		t.Fatalf("direct writer: %v", err)
	}
}
