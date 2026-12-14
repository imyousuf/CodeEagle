package embedded

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"strings"
)

// BackupMain streams physical rows from one transaction. The visitor must not
// retain either slice. It excludes sparse layers and operational/queue state.
func (s *BranchStore) BackupMain(ctx context.Context, repo string, visit func([]byte, []byte) error) (state layers.MainState, err error) {
	err = s.Snapshot(ctx, func(ctx context.Context) error {
		manifests := layers.NewStore(s.LayerStorage())
		var e error
		state, e = manifests.MainState(ctx, repo)
		if e != nil {
			return e
		}
		if state.HeadCommit == "" {
			return fmt.Errorf("main inventory missing; run sync before export")
		}
		files, e := manifests.MainFiles(ctx, repo, nil)
		if e != nil {
			return e
		}
		return s.read(ctx, func(txn *badger.Txn) error {
			// A project can share its physical main scope across repositories.
			// Such a DB needs a repository partitioned export, not a scope copy.
			it := txn.NewIterator(badger.DefaultIteratorOptions)
			for it.Seek([]byte("mi\x00")); it.ValidForPrefix([]byte("mi\x00")); it.Next() {
				var other layers.MainState
				if e := it.Item().Value(func(v []byte) error { return gob.NewDecoder(bytes.NewReader(v)).Decode(&other) }); e != nil {
					it.Close()
					return e
				}
				if other.RepositoryID != repo && other.Scope == state.Scope {
					it.Close()
					return fmt.Errorf("main scope is shared by multiple repositories; export a dedicated repository database")
				}
			}
			it.Close()
			for _, k := range [][]byte{publicationKey(state.Scope), []byte("lp\x00" + state.Scope + "\x00")} {
				if _, e := txn.Get(k); e == nil {
					return fmt.Errorf("main publication in progress; retry export after sync")
				} else if !errors.Is(e, badger.ErrKeyNotFound) {
					return e
				}
			}
			emit := func(key []byte, required bool) error {
				item, e := txn.Get(key)
				if errors.Is(e, badger.ErrKeyNotFound) && !required {
					return nil
				}
				if e != nil {
					return e
				}
				return item.Value(func(v []byte) error { return visit(key, v) })
			}
			scan := func(p []byte) error {
				opts := badger.DefaultIteratorOptions
				opts.Prefix = p
				it := txn.NewIterator(opts)
				defer it.Close()
				for it.Seek(p); it.ValidForPrefix(p); it.Next() {
					if e := ctx.Err(); e != nil {
						return e
					}
					item := it.Item()
					if e := item.Value(func(v []byte) error { return visit(item.Key(), v) }); e != nil {
						return e
					}
				}
				return nil
			}
			for _, p := range retiredFamilies(state.Scope) {
				if e := scan(p); e != nil {
					return e
				}
			}
			for _, p := range []string{"mf\x00" + repo + "\x00", "m\x00" + state.Scope + "\x00", "lr\x00" + state.Scope + "\x00" + repo + "\x00"} {
				if e := scan([]byte(p)); e != nil {
					return e
				}
			}
			for _, key := range []string{"mi\x00" + repo + "\x00", "lm\x00" + state.Scope + "\x00", "generation\x00" + state.Scope + "\x00", "repository-identity\x00" + repo} {
				if e := emit([]byte(key), false); e != nil {
					return e
				}
			}
			for path, f := range files {
				if f.Deleted {
					continue
				}
				key, e := layers.CacheKey(layers.Metadata{RepositoryID: repo}, path, f).Bytes()
				if e != nil {
					return e
				}
				if e = emit(key, true); e != nil {
					return fmt.Errorf("main parse artifact %s: %w", path, e)
				}
			}
			return nil
		})
	})
	return state, err
}

// MainBackupKey validates the allowlist when restoring a remote archive.
func MainBackupKey(key []byte, repo, scope string) bool {
	k := string(key)
	for _, p := range retiredFamilies(scope) {
		if strings.HasPrefix(k, string(p)) {
			return true
		}
	}
	for _, p := range []string{"pc\x00" + repo + "\x00", "mf\x00" + repo + "\x00", "m\x00" + scope + "\x00", "lr\x00" + scope + "\x00" + repo + "\x00"} {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	for _, exact := range []string{"mi\x00" + repo + "\x00", "lm\x00" + scope + "\x00", "generation\x00" + scope + "\x00", "repository-identity\x00" + repo} {
		if k == exact {
			return true
		}
	}
	return false
}

// RestoreMainRecords installs a verified snapshot into a fresh, unpublished
// staging database. Failure must discard staging; it never mutates a live DB.
func (s *BranchStore) RestoreMainRecords(ctx context.Context, read func(func([]byte, []byte) error) error) error {
	if err := s.waitSearchWrites(ctx); err != nil {
		return err
	}
	wb := s.db.NewWriteBatch()
	defer wb.Cancel()
	// Archives contain graph rows, not this process's derived lookup state.
	// A fresh staging DB already has a schema marker from its initial open.
	if err := wb.Delete([]byte(lookupSchemaKey)); err != nil {
		return err
	}
	if err := wb.Delete([]byte(packageGroupSchemaKey)); err != nil {
		return err
	}
	if err := wb.Delete([]byte(degreeSchemaKey)); err != nil {
		return err
	}
	if err := wb.Delete([]byte(searchSchemaKey)); err != nil {
		return err
	}
	if err := wb.Delete([]byte(searchProgressKey)); err != nil {
		return err
	}
	err := read(func(k, v []byte) error {
		if e := ctx.Err(); e != nil {
			return e
		}
		if len(k) == 0 || len(k) > 65535 {
			return fmt.Errorf("invalid snapshot graph key")
		}
		if strings.HasPrefix(string(k), "publication\x00") {
			return fmt.Errorf("snapshot contains publication state")
		}
		return wb.Set(k, v)
	})
	if err != nil {
		return err
	}
	if err := wb.Flush(); err != nil {
		return err
	}
	if err := backfillLookups(s.db); err != nil {
		return err
	}
	if err := backfillPackageGroups(s.db); err != nil {
		return err
	}
	return backfillSearchContext(ctx, s.db, nil)
}
