package embedded

import (
	"context"
	"fmt"
	"os"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/layers"
)

// Include only a published dirty manifest. Legacy sync still writes to the
// committed scope until production layer activation in p3-advance.
func (s *BranchStore) includeDirtyLayer(paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	id, err := gitutil.ResolveIdentity(paths[0])
	if err != nil {
		return nil
	}
	meta, err := layers.NewStore(s.LayerStorage()).Metadata(context.Background(), id.DirtyScope())
	if err != nil {
		return err
	}
	if meta.Generation > 0 {
		s.readBranches = appendScopes([]string{id.DirtyScope()}, s.readBranches...)
	}
	return nil
}

// OpenReadOnly opens a read-only BranchStore using the config. It resolves
// the DB path, detects the git branch, and returns the store + branch name.
// The caller must Close() the store when done.
//
// dbPathOverride can be set to override the resolved DB path (e.g. from a CLI flag).
func OpenReadOnly(cfg *config.Config, repoPaths []string, dbPathOverride string) (*BranchStore, string, error) {
	resolvedDBPath := cfg.ResolveDBPath(dbPathOverride)
	if resolvedDBPath == "" {
		return nil, "", fmt.Errorf("no graph database path configured")
	}

	if _, err := os.Stat(resolvedDBPath); os.IsNotExist(err) {
		return nil, "", fmt.Errorf("graph database not found at %s; run 'codeeagle sync' first to build the index", resolvedDBPath)
	}

	currentBranch, readBranches, err := gitutil.ResolveReadBranches(repoPaths)
	if err != nil {
		return nil, "", err
	}
	store, err := NewReadOnlyBranchStore(resolvedDBPath, currentBranch, readBranches)
	if err != nil {
		return nil, "", fmt.Errorf("open graph store (read-only): %w", err)
	}
	if err := store.includeDirtyLayer(repoPaths); err != nil {
		store.Close()
		return nil, "", err
	}
	return store, currentBranch, nil
}

// OpenReadWrite opens a read-write BranchStore using the config. It resolves
// the DB path, detects the git branch, and returns the store + branch name.
// The caller must Close() the store when done.
//
// dbPathOverride can be set to override the resolved DB path (e.g. from a CLI flag).
func OpenReadWrite(cfg *config.Config, repoPaths []string, dbPathOverride string) (*BranchStore, string, error) {
	resolvedDBPath := cfg.ResolveDBPath(dbPathOverride)
	if resolvedDBPath == "" {
		return nil, "", fmt.Errorf("no graph database path; run 'codeeagle init' or use --db-path")
	}

	currentBranch, readBranches, err := gitutil.ResolveReadBranches(repoPaths)
	if err != nil {
		return nil, "", err
	}
	store, err := NewBranchStore(resolvedDBPath, currentBranch, readBranches)
	if err != nil {
		return nil, "", fmt.Errorf("open graph store: %w", err)
	}
	if err := store.includeDirtyLayer(repoPaths); err != nil {
		store.Close()
		return nil, "", err
	}
	return store, currentBranch, nil
}
