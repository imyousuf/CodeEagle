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

// Apply commits one transaction without a scope-generation bump or layer
// retirement. Chunked manifest publication uses it for journal and file
// chunks; the flip still goes through Update so retirement runs once.
func (s *LayerStorage) Apply(ctx context.Context, fn func(*badger.Txn) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.store.db.Update(func(txn *badger.Txn) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fn(txn)
	})
}

// OpenLimitedStore opens a store whose Badger batch limit is derived from a
// 1 MiB memtable, the same knob the oversized-retirement tests use. Production
// opens use NewBranchStore.
func OpenLimitedStore(dir, write string, reads []string) (*BranchStore, error) {
	db, err := badger.Open(badger.DefaultOptions(dir).WithLogger(nil).WithMemTableSize(1 << 20).WithValueThreshold(16 << 10))
	if err != nil {
		return nil, err
	}
	return &BranchStore{db: db, notify: newNotifications(), layerRuntime: &layerRuntime{}, writeBranch: write, readBranches: append([]string(nil), reads...), path: dir}, nil
}
