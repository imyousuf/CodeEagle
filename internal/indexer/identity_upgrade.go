package indexer

import (
	"context"
)

func (idx *Indexer) upgradeRepositoryIdentities(ctx context.Context, paths []string) error {
	if idx.layerStore == nil {
		return nil
	}
	return idx.layerStore.UpgradeRepositoryIdentities(ctx, paths)
}

func (idx *Indexer) upgradeIdentityState(state *SyncState) error {
	for scope, bs := range state.BranchStates {
		next, repo, err := idx.layerStore.UpgradedIdentity(scope, bs.RepositoryID)
		if err != nil {
			return err
		}
		bs.RepositoryID = repo
		if next != scope {
			if _, exists := state.BranchStates[next]; !exists {
				state.BranchStates[next] = bs
				delete(state.BranchStates, scope)
			}
		}
	}
	return nil
}
