package embedded

import (
	"context"
	"errors"
	"fmt"

	"github.com/dgraph-io/badger/v4"
)

type searchUpgradeState struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

func (s *BranchStore) indexReady(ctx context.Context, key string) (bool, error) {
	err := s.read(ctx, func(txn *badger.Txn) error { _, e := txn.Get([]byte(key)); return e })
	if errors.Is(err, badger.ErrKeyNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s *BranchStore) SearchIndexReady(ctx context.Context) (bool, error) {
	return s.indexReady(ctx, searchSchemaKey)
}

func (s *BranchStore) startSearchUpgrade() error {
	return s.startSearchUpgradeWithHooks(nil)
}

func (s *BranchStore) startSearchUpgradeWithHooks(hooks *searchBackfillHooks) error {
	ready, err := s.SearchIndexReady(context.Background())
	if err != nil || ready {
		return err
	}
	empty := false
	err = s.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()
		it.Seek([]byte(prefixNode))
		empty = !it.ValidForPrefix([]byte(prefixNode))
		return nil
	})
	if err != nil {
		return err
	}
	if empty {
		return s.db.Update(func(txn *badger.Txn) error { return txn.Set([]byte(searchSchemaKey), []byte{1}) })
	}
	ctx, cancel := context.WithCancel(context.Background())
	state := &searchUpgradeState{cancel: cancel, done: make(chan struct{})}
	s.searchUpgrade = state
	// Publish the barrier before returning the owner. Mutations wait on it;
	// reads and worker notification subscriptions remain available.
	go func() {
		defer close(state.done)
		state.err = backfillSearchContext(ctx, s.db, hooks)
	}()
	return nil
}

// WaitSearchUpgrade lets the worker/explicit upgrader report build failures.
// Read-only stores do not start a build; their callers use legacy reads.
func (s *BranchStore) WaitSearchUpgrade(ctx context.Context) error {
	if s.searchUpgrade == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.searchUpgrade.done:
		return s.searchUpgrade.err
	}
}

func (s *BranchStore) waitSearchWrites(ctx context.Context) error {
	if err := s.WaitSearchUpgrade(ctx); err != nil {
		return fmt.Errorf("search index upgrade incomplete: %w", err)
	}
	return nil
}
