package embedded

import (
	"context"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/badgerutil"
	"os"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/layers"
)

// graphWriterOptions bounds bulk-write working memory independently of host
// RAM. Both direct and daemon writers reach this profile via NewBranchStore.
// A fixed table size also bounds builders in deeper-level compactions.
func graphWriterOptions(path string) badger.Options {
	opts := badgerutil.TunedOptions(path, badgerutil.DBRolePrimary)
	opts.MemTableSize = 16 << 20
	opts.NumMemtables = 3
	opts.NumCompactors = 2
	opts.BlockCacheSize = min(opts.BlockCacheSize, 64<<20)
	opts.IndexCacheSize = min(opts.IndexCacheSize, 64<<20)
	opts.BaseTableSize = 4 << 20
	opts.TableSizeMultiplier = 1
	return opts
}

// Include only a published dirty manifest belonging to this checkout.
func (s *BranchStore) includeDirtyLayer(paths []string) error {
	v, err := s.WithDirtyLayers(context.Background(), paths)
	if err == nil {
		s.readBranches = v.readBranches
	}
	return err
}

// WithDirtyLayers selects only published dirty layers belonging to the current
// checkout's parent. It is snapshot-aware and never mutates the owner's view.
func (s *BranchStore) WithDirtyLayers(ctx context.Context, paths []string) (*BranchStore, error) {
	v := s.View(s.writeBranch, s.readBranches)
	for _, path := range paths {
		id, err := gitutil.ResolveIdentity(path)
		if err != nil {
			continue
		}
		meta, err := layers.NewStore(s.LayerStorage()).RepositoryState(ctx, id.DirtyScope(), id.RepositoryID)
		if err != nil {
			return nil, err
		}
		if meta.Generation > 0 && (meta.ParentScope == "" || meta.ParentScope == id.CommittedScope()) {
			v.readBranches = appendScopes([]string{id.DirtyScope()}, v.readBranches...)
		}
	}
	return v, nil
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
	if err := ensureIdentityUpgrade(resolvedDBPath, repoPaths); err != nil {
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
	if err := store.UpgradeRepositoryIdentities(context.Background(), repoPaths); err != nil {
		store.Close()
		return nil, "", err
	}
	if err := store.includeDirtyLayer(repoPaths); err != nil {
		store.Close()
		return nil, "", err
	}
	return store, currentBranch, nil
}
