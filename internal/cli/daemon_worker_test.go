package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/worker"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestWorkerOwnerStartup(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".CodeEagle")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, config.ProjectConfigFile), []byte("repositories:\n  - path: .\n"), 0600); err != nil {
		t.Fatal(err)
	}
	p := worker.Project{Name: "example", Root: root, ConfigDir: dir}
	runner, closeAll, err := prepareWorkerOwners(context.Background(), []worker.Project{p}, func(ctx context.Context, cfg *config.Config, paths []string) error {
		s, _, err := ownerSyncStore(ctx, cfg, paths)
		if err != nil {
			return err
		}
		defer s.Close()
		return s.AddNode(ctx, &graph.Node{ID: "test", Type: graph.NodeFunction, Name: "test"})
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll()
	if err := runner.Sync(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(filepath.Join(dir, config.ProjectConfigFile), root)
	if err != nil {
		t.Fatal(err)
	}
	store := daemonReadStore(cfg)
	if _, err := store.GetNode(context.Background(), "test"); err != nil {
		t.Fatalf("non-git view read: %v", err)
	}
	closeAll()
	lock, err := daemon.TryLock(cfg.ResolveDBPath(""))
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	// Two registered configs naming one DB fail startup and release the first
	// owner instead of publishing partially initialized services.
	_, _, err = prepareWorkerOwners(context.Background(), []worker.Project{p, p}, nil, nil)
	if !errors.Is(err, daemon.ErrOwned) {
		t.Fatalf("duplicate database: %v", err)
	}
	lock, err = daemon.TryLock(cfg.ResolveDBPath(""))
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
}
