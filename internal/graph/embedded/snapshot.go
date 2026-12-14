package embedded

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type snapshotKey struct{}
type snapshotTxn struct {
	db            *badger.DB
	txn           *badger.Txn
	nodes         map[*maskedView][]*graph.Node
	pointNodes    map[*maskedView]map[string]*graph.Node
	sharedReaders map[string]*badger.Iterator
}

func (held snapshotTxn) closeReaders() {
	for _, it := range held.sharedReaders {
		it.Close()
	}
}

func (s *BranchStore) snapshotContext(ctx context.Context) (context.Context, func()) {
	if held, ok := ctx.Value(snapshotKey{}).(snapshotTxn); ok && held.db == s.db {
		return ctx, func() {}
	}
	txn := s.db.NewTransaction(false)
	ctx = s.withSnapshot(ctx, txn)
	held := ctx.Value(snapshotKey{}).(snapshotTxn)
	return ctx, func() {
		held.closeReaders()
		txn.Discard()
	}
}

func (s *BranchStore) withSnapshot(ctx context.Context, txn *badger.Txn) context.Context {
	return parsecache.WithReadTransaction(context.WithValue(ctx, snapshotKey{}, snapshotTxn{db: s.db, txn: txn, nodes: map[*maskedView][]*graph.Node{}, pointNodes: map[*maskedView]map[string]*graph.Node{}, sharedReaders: map[string]*badger.Iterator{}}), s.db, txn)
}

// Snapshot shares one read transaction across all reads of this database in
// fn. The context must not escape fn or be used concurrently by its callers.
func (s *BranchStore) Snapshot(ctx context.Context, fn func(context.Context) error) error {
	if held, ok := ctx.Value(snapshotKey{}).(snapshotTxn); ok && held.db == s.db {
		return fn(ctx)
	}
	return s.db.View(func(txn *badger.Txn) error {
		ctx := s.withSnapshot(ctx, txn)
		defer ctx.Value(snapshotKey{}).(snapshotTxn).closeReaders()
		return fn(ctx)
	})
}
func (s *BranchStore) read(ctx context.Context, fn func(*badger.Txn) error) error {
	if held, ok := ctx.Value(snapshotKey{}).(snapshotTxn); ok && held.db == s.db {
		return fn(held.txn)
	}
	return s.db.View(fn)
}
func generationKey(scope string) []byte { return []byte("generation\x00" + scope + "\x00") }
func readGeneration(txn *badger.Txn, scope string) (uint64, error) {
	item, err := txn.Get(generationKey(scope))
	if errors.Is(err, badger.ErrKeyNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var n uint64
	err = item.Value(func(b []byte) error {
		if len(b) != 8 {
			return fmt.Errorf("invalid generation")
		}
		n = binary.BigEndian.Uint64(b)
		return nil
	})
	return n, err
}
func (s *BranchStore) bumpGeneration(txn *badger.Txn) error {
	n, err := readGeneration(txn, s.writeBranch)
	if err != nil {
		return err
	}
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], n+1)
	return txn.Set(generationKey(s.writeBranch), b[:])
}
func (s *BranchStore) update(fn func(*badger.Txn) error) error {
	return s.updateChanges(fn, nil)
}
func (s *BranchStore) updateTracked(fn func(*badger.Txn) error, ms ...fileMutation) error {
	if ms == nil {
		ms = []fileMutation{}
	}
	return s.updateChanges(fn, ms)
}
func (s *BranchStore) updateChanges(fn func(*badger.Txn) error, ms []fileMutation) error {
	if err := s.waitSearchWrites(context.Background()); err != nil {
		return err
	}
	unlock := s.lockNotifications()
	defer unlock()
	// Contended generation keys must not trap a caller in an unbounded
	// retry loop. The scheduler/caller can retry after this bounded attempt.
	for attempt := 0; attempt < 32; attempt++ {
		txn := s.db.NewTransaction(true)
		err := func() error {
			if err := s.bumpGeneration(txn); err != nil {
				return err
			}
			if err := fn(txn); err != nil {
				return err
			}
			return s.commitNotified(txn, ms)
		}()
		txn.Discard()
		if !errors.Is(err, badger.ErrConflict) {
			return err
		}
	}
	return badger.ErrConflict
}

// Generation includes publications in fallback scopes visible to this view.
func (s *BranchStore) Generation(ctx context.Context) (uint64, error) {
	var n uint64
	err := s.read(ctx, func(txn *badger.Txn) error {
		seen := map[string]bool{}
		for _, scope := range s.readBranches {
			if seen[scope] {
				continue
			}
			seen[scope] = true
			g, err := readGeneration(txn, scope)
			if err != nil {
				return err
			}
			n += g
		}
		return nil
	})
	return n, err
}
