package embedded

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

const searchProgressKey = "lookup-search-progress\x00v2"

// Keep a whole ordinal block when it fits. Account for keys, bitmap values and
// map overhead; unusually large nodes can still flush within a source. Snapshot
// renewal is independent of flushing, so it does not amplify posting writes.
const searchBackfillBytes = 64 << 20
const searchBackfillSources = 512

type searchProgress struct {
	Phase  string
	Cursor []byte
}
type searchBackfillHooks struct {
	Visit      func([]byte)
	Checkpoint func(searchProgress)
	Container  func(key string, read bool)
	// Test-only controls for interruption and bounded-buffer coverage.
	BufferBytes    int
	Buffered       func(int)
	BeforeProgress func(searchProgress)
}

// The owner must serialize graph writes with this upgrade. Reads remain on
// the legacy path until the completion marker is committed. WriteBatch splits
// individual key writes even when a single node exceeds Badger's txn limit.
func backfillSearchContext(ctx context.Context, db *badger.DB, hooks *searchBackfillHooks) error {
	state := searchProgress{Phase: "nodes"}
	err := db.View(func(txn *badger.Txn) error {
		if _, e := txn.Get([]byte(searchSchemaKey)); e == nil {
			return errSearchComplete
		} else if !errors.Is(e, badger.ErrKeyNotFound) {
			return e
		}
		item, e := txn.Get([]byte(searchProgressKey))
		if errors.Is(e, badger.ErrKeyNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		return item.Value(func(v []byte) error { return json.Unmarshal(v, &state) })
	})
	if errors.Is(err, errSearchComplete) {
		return nil
	}
	if err != nil {
		return err
	}
	if state.Phase != "nodes" && state.Phase != "shared" && state.Phase != "order" {
		return fmt.Errorf("unknown search upgrade phase %q", state.Phase)
	}
	newBatch := func() *badger.WriteBatch { wb := db.NewWriteBatch(); wb.SetMaxPendingTxns(1); return wb }
	wb := newBatch()
	defer func() { wb.Cancel() }()
	blocks := map[string]searchBitmap{}
	bufferBytes, bufferLimit := 0, searchBackfillBytes
	if hooks != nil && hooks.BufferBytes > 0 {
		bufferLimit = hooks.BufferBytes
	}
	// The persisted sequence is an upper bound on containers left by an
	// interrupted batch, including data flushed before its cursor was saved.
	// Never skip merge reads for those blocks. A fresh block needs no reads
	// until the byte bound causes its first partial flush.
	mergeBlock := false
	checkpoint := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Containers are combined in memory rather than read/written per node.
		// A very large node may flush several bounded parts; replay ORs them.
		err := db.View(func(txn *badger.Txn) error {
			for key, block := range blocks {
				if hooks != nil && hooks.Container != nil {
					hooks.Container(key, mergeBlock)
				}
				if mergeBlock {
					item, e := txn.Get([]byte(key))
					if e == nil {
						e = item.Value(func(v []byte) error {
							old, err := decodeSearchBitmap(v)
							if err == nil {
								block = block.or(old)
							}
							return err
						})
					}
					if e != nil && !errors.Is(e, badger.ErrKeyNotFound) {
						return e
					}
				}
				if err := wb.Set([]byte(key), block.encode()); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("search containers: %w", err)
		}
		if err := wb.Flush(); err != nil {
			return fmt.Errorf("search %s flush: %w", state.Phase, err)
		}
		wb = newBatch()
		clear(blocks)
		bufferBytes = 0
		mergeBlock = true
		if hooks != nil && hooks.BeforeProgress != nil {
			hooks.BeforeProgress(state)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if err := db.Update(func(txn *badger.Txn) error { return txn.Set([]byte(searchProgressKey), data) }); err != nil {
			return err
		}
		if hooks != nil && hooks.Checkpoint != nil {
			hooks.Checkpoint(state)
		}
		return ctx.Err()
	}
	add := func(key string, ordinal uint64) error {
		block, exists := blocks[key]
		if !exists {
			// Include conservative map slot and allocation overhead in the cap.
			cost := len(key) + searchBlockSize/8 + 128
			if bufferBytes+cost > bufferLimit && len(blocks) > 0 {
				if err := checkpoint(); err != nil {
					return err
				}
			}
			bufferBytes += cost
		}
		block.set(int(ordinal % searchBlockSize))
		blocks[key] = block
		if hooks != nil && hooks.Buffered != nil {
			hooks.Buffered(bufferBytes)
		}
		return nil
	}
	if state.Phase == "nodes" {
		finish := upgradeTiming("nodes")
		sequences := map[string]uint64{}
		highWater := map[string]uint64{}
		lastBlock := ""
		for more := true; more; {
			more = false
			err = db.View(func(txn *badger.Txn) error {
				opts := badger.DefaultIteratorOptions
				opts.PrefetchSize = 8
				it := txn.NewIterator(opts)
				defer it.Close()
				prefix := []byte(prefixNode)
				start := prefix
				if len(state.Cursor) > 0 {
					start = state.Cursor
				}
				it.Seek(start)
				if it.Valid() && bytes.Equal(it.Item().Key(), state.Cursor) {
					it.Next()
				}
				visited := 0
				for ; it.ValidForPrefix(prefix); it.Next() {
					if err := ctx.Err(); err != nil {
						return err
					}
					key := it.Item().KeyCopy(nil)
					visited++
					if hooks != nil && hooks.Visit != nil {
						hooks.Visit(key)
					}
					var n graph.Node
					if e := it.Item().Value(func(v []byte) error {
						if !json.Valid(v) {
							return nil
						}
						return json.Unmarshal(v, &n)
					}); e != nil {
						return fmt.Errorf("search node %q: %w", key, e)
					}
					if n.ID == "" {
						state.Cursor = key
						if visited >= searchBackfillSources {
							more = true
							return nil
						}
						continue
					}
					scope := strings.TrimSuffix(strings.TrimPrefix(string(key), prefixNode), ":"+n.ID)
					seq, ok := sequences[scope]
					if !ok {
						var e error
						seq, e = searchNumber(txn, searchKey("sequence", scope))
						if e != nil {
							return e
						}
						highWater[scope] = seq
					}
					ordinal, e := searchNumber(txn, searchKey("id", scope, n.ID))
					if e != nil {
						return e
					}
					if ordinal == 0 {
						seq++
						ordinal = seq
					}
					if ordinal > seq {
						seq = ordinal
					}
					sequences[scope] = seq
					blockID := fmt.Sprintf("%016x", ordinal/searchBlockSize)
					if lastBlock != scope+"\x00"+blockID {
						if lastBlock != "" {
							if e := checkpoint(); e != nil {
								return e
							}
						}
						mergeBlock = highWater[scope] > 0 && ordinal/searchBlockSize <= highWater[scope]/searchBlockSize
					}
					lastBlock = scope + "\x00" + blockID
					var buf [8]byte
					binary.BigEndian.PutUint64(buf[:], seq)
					if e := wb.Set(searchKey("sequence", scope), bytes.Clone(buf[:])); e != nil {
						return e
					}
					binary.BigEndian.PutUint64(buf[:], ordinal)
					if e := wb.Set(searchKey("id", scope, n.ID), bytes.Clone(buf[:])); e != nil {
						return e
					}
					if e := wb.Set(searchKey("ordinal", scope, fmt.Sprintf("%016x", ordinal)), []byte(n.ID)); e != nil {
						return e
					}
					for kind, values := range layers.SearchLookupValues(&n) {
						for _, value := range values {
							k := string(searchKey("posting", scope, kind, value, blockID))
							if e := add(k, ordinal); e != nil {
								return e
							}
						}
					}
					for _, valid := range []bool{false, true} {
						kind := "degree-bit"
						if valid {
							kind = "valid-degree-bit"
						}
						degree, e := storedDegreeKind(txn, scope, n.ID, valid)
						if e != nil {
							return e
						}
						for bit := 0; bit < 64; bit++ {
							if degree&(uint64(1)<<uint(bit)) == 0 {
								continue
							}
							k := string(searchKey("posting", scope, kind, fmt.Sprint(bit), blockID))
							if e := add(k, ordinal); e != nil {
								return e
							}
						}
					}
					state.Cursor = key
					if visited >= searchBackfillSources {
						more = true
						return nil
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
			if !more {
				if err := checkpoint(); err != nil {
					return err
				}
			}
		}
		state = searchProgress{Phase: "shared"}
		finish()
		if err := checkpoint(); err != nil {
			return err
		}
	}
	if state.Phase == "shared" {
		finish := upgradeTiming("shared")
		for more := true; more; {
			more = false
			err = db.View(func(txn *badger.Txn) error {
				opts := badger.DefaultIteratorOptions
				opts.PrefetchSize = 8
				it := txn.NewIterator(opts)
				defer it.Close()
				prefix := []byte("sn\x00")
				start := prefix
				if len(state.Cursor) > 0 {
					start = state.Cursor
				}
				it.Seek(start)
				if it.Valid() && bytes.Equal(it.Item().Key(), state.Cursor) {
					it.Next()
				}
				pending := 0
				for ; it.ValidForPrefix(prefix); it.Next() {
					if err := ctx.Err(); err != nil {
						return err
					}
					key := it.Item().KeyCopy(nil)
					if hooks != nil && hooks.Visit != nil {
						hooks.Visit(key)
					}
					var n graph.Node
					if e := it.Item().Value(func(v []byte) error { return json.Unmarshal(v, &n) }); e != nil {
						return e
					}
					for _, k := range sharedLookupKeys(key, &n) {
						if e := wb.Set(k, nil); e != nil {
							return e
						}
					}
					state.Cursor = key
					pending++
					if pending >= 128 {
						more = true
						return nil
					}
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("search shared contributors: %w", err)
			}
			if err := checkpoint(); err != nil {
				return err
			}
		}
		state = searchProgress{Phase: "order"}
		finish()
		if err := checkpoint(); err != nil {
			return err
		}
	}
	if err := backfillSearchOrder(ctx, db); err != nil {
		return err
	}
	if err := backfillSearchPackages(ctx, db); err != nil {
		return err
	}
	return db.Update(func(txn *badger.Txn) error {
		if e := txn.Set([]byte(searchSchemaKey), []byte{1}); e != nil {
			return e
		}
		return txn.Delete([]byte(searchProgressKey))
	})
}

var errSearchComplete = errors.New("search upgrade already complete")
