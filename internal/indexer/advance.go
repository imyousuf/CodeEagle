package indexer

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/layers"
)

// PublishMainAdvance pins repository-local fallback versions before publishing
// nodes, links and inventory together. Callers serialize preparation/publication
// against other code jobs and cache maintenance for this database.
func PublishMainAdvance(ctx context.Context, graph *embedded.BranchStore, changes layers.Manifest, before ...func(context.Context, embedded.MainBatch) error) error {
	return publishMainAdvance(ctx, graph, changes, nil, before...)
}

func publishMainAdvance(ctx context.Context, graph *embedded.BranchStore, changes layers.Manifest, captureFile func(context.Context, embedded.FileReplacement) error, before ...func(context.Context, embedded.MainBatch) error) error {
	main := graph.PhysicalView(changes.Scope, []string{changes.Scope})
	if err := main.ResumeMain(ctx); err != nil {
		return err
	}
	manifests := layers.NewStore(main.LayerStorage())
	if err := manifests.Resume(ctx); err != nil {
		return err
	}
	paths := make([]string, 0, len(changes.Files))
	for p := range changes.Files {
		paths = append(paths, p)
	}
	old, err := manifests.MainFiles(ctx, changes.RepositoryID, paths)
	if err != nil {
		return err
	}
	states, err := manifests.Repositories(ctx)
	if err != nil {
		return err
	}
	// A layer that did not exist before main's first publication, or whose
	// base is that empty inventory, has nothing to preserve. Pinning a deleted
	// sentinel for every new path would hide main and overflow one transaction.
	mainState, err := manifests.MainState(ctx, changes.RepositoryID)
	if err != nil {
		return err
	}
	if mainState.HeadCommit != "" {
		for _, state := range states {
			if state.RepositoryID != changes.RepositoryID || state.Scope == changes.Scope {
				continue
			}
			if state.ParentScope != "" && state.ParentScope != changes.Scope {
				continue
			}
			if err := manifests.PinRepository(ctx, state.Scope, state.RepositoryID, old); err != nil {
				return err
			}
		}
	}
	prepare := main.PrepareMainStreaming
	// Capture hooks retain the historical fully materialized batch contract.
	for _, capture := range before {
		if capture != nil {
			prepare = main.PrepareMain
			break
		}
	}
	batch, err := prepare(ctx, changes)
	if err != nil {
		return err
	}
	batch.CaptureFile = captureFile
	for _, capture := range before {
		if capture != nil {
			if err := capture(ctx, batch); err != nil {
				return err
			}
		}
	}
	batch.Inventory, err = layers.InventoryMutations(layers.MainState{RepositoryID: changes.RepositoryID, Scope: changes.Scope, HeadCommit: changes.HeadCommit, ConfigHash: changes.ConfigHash, RetryPaths: changes.RetryPaths, PathPrefix: changes.PathPrefix, PreviousPrefix: changes.PreviousPrefix, PrefixChanged: changes.PrefixChanged}, changes.Files)
	if err != nil {
		return err
	}
	if err := main.PublishMain(ctx, batch); err != nil {
		return err
	}
	for _, state := range states {
		if state.RepositoryID != changes.RepositoryID || state.Scope == changes.Scope {
			continue
		}
		if state.ParentScope != "" && state.ParentScope != changes.Scope {
			continue
		}
		if err := manifests.FinishAdvance(ctx, state.Scope, state.RepositoryID, changes.HeadCommit, changes.Files); err != nil {
			return err
		}
	}
	return nil
}
