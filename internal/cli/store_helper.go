package cli

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
)

// openBranchStore opens a read-write BranchStore using the config and CLI flags.
//
// Meetings are included as a fallback read scope. They are not branch-scoped —
// a meeting happened, and it belongs to no branch — so they should be visible
// whichever branch is checked out: semantic search, the agents, and `query`
// all benefit from reaching what was said as well as what was written. Writes
// still go to the current branch, so indexing code cannot disturb them.
// Discovered relations are read the same way, for the same reason.
func openBranchStore(cfg *config.Config) (*embedded.BranchStore, string, error) {
	return openLockedBranchStore(cfg, false)
}

// openReadOnlyBranchStore opens a read-only BranchStore for concurrent access.
func openReadOnlyBranchStore(cfg *config.Config) (*embedded.BranchStore, string, error) {
	return openLockedBranchStore(cfg, true)
}

// openRawReadStore is used only by callers already holding the owner lease.
func openRawReadStore(cfg *config.Config) (*embedded.BranchStore, string, error) {
	if branchName != "" {
		if err := validateLayerBranch(branchName); err != nil {
			return nil, "", err
		}
		reads := []string{branchName}
		def := gitutil.DetectDefaultBranch(repoPaths(cfg))
		if def != branchName {
			reads = append(reads, def)
		}
		if mixedLayerRoots(repoPaths(cfg)) && branchName != "default" {
			reads = append(reads, "default")
		}
		s, err := embedded.NewReadOnlyBranchStore(cfg.ResolveDBPath(dbPath), branchName, append(reads, embedded.MeetingScope, embedded.RelationScope))
		return s, branchName, err
	}
	extra := []string{embedded.MeetingScope, embedded.RelationScope}
	if mixedLayerRoots(repoPaths(cfg)) {
		extra = append(extra, "default")
	}
	return embedded.OpenReadOnlyWithScopes(cfg, repoPaths(cfg), dbPath, extra...)
}

func openLockedBranchStore(cfg *config.Config, readOnly bool) (*embedded.BranchStore, string, error) {
	var lock *daemon.Lock
	var err error
	if readOnly {
		lock, err = daemon.ReadLock(context.Background(), cfg.ResolveDBPath(dbPath))
	} else {
		lock, err = daemon.WriteLock(context.Background(), cfg.ResolveDBPath(dbPath))
	}
	if err != nil {
		return nil, "", err
	}
	var store *embedded.BranchStore
	var branch string
	if readOnly {
		store, branch, err = openRawReadStore(cfg)
	} else {
		store, branch, err = embedded.OpenReadWriteWithScopes(cfg, repoPaths(cfg), dbPath, embedded.MeetingScope, embedded.RelationScope)
	}
	if err != nil {
		lock.Close()
		return nil, "", err
	}
	store.OnClose(lock.Close)
	return store, branch, nil
}

// repoPaths extracts repository paths from config.
func repoPaths(cfg *config.Config) []string {
	paths := make([]string, len(cfg.Repositories))
	for i, r := range cfg.Repositories {
		paths[i] = r.Path
	}
	return paths
}
