package embedded

import (
	"context"
	"errors"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
)

// LayerStorage is created once per owner (or direct command) and shared across
// its layer builders. It borrows the owner's handle and never closes it.
func (s *BranchStore) LayerStorage() *LayerStorage {
	return &LayerStorage{store: s, cache: parsecache.New(s.db)}
}

type LayerStorage struct {
	store *BranchStore
	cache *parsecache.Cache
}

func (s *LayerStorage) Cache() *parsecache.Cache { return s.cache }
func (s *LayerStorage) Read(ctx context.Context, fn func(*badger.Txn) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.store.read(ctx, fn)
}
func (s *LayerStorage) Update(ctx context.Context, scope string, fn func(*badger.Txn) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	update := func(eager bool) error {
		return s.store.View(scope, []string{scope}).updateTracked(func(txn *badger.Txn) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := fn(txn); err != nil {
				return err
			}
			return retireLayerInTxn(ctx, txn, scope, eager)
		})
	}
	err := update(true)
	if errors.Is(err, badger.ErrTxnTooBig) {
		return update(false)
	}
	return err
}
