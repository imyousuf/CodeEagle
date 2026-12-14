package embedded

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/layers"
)

// RepositoryIdentityRecord records the derivation used on this open. It is
// independent of checkout identity; main's inventory and cache never use ViewID.
type RepositoryIdentityRecord struct{ RepositoryID, Source string }

// RepositoryIdentity reports the portable ID's recorded derivation for export
// manifests and diagnostics, without exposing local worktree paths.
func (s *BranchStore) RepositoryIdentity(ctx context.Context, id string) (RepositoryIdentityRecord, error) {
	var record RepositoryIdentityRecord
	err := s.read(ctx, func(txn *badger.Txn) error {
		item, e := txn.Get([]byte("repository-identity\x00" + id))
		if errors.Is(e, badger.ErrKeyNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		return item.Value(func(b []byte) error { return json.Unmarshal(b, &record) })
	})
	return record, err
}

type identityMigration struct {
	Old, Next, Common string
	Cursor            []byte
}

var identityMigrationKey = []byte("identity-upgrade\x00v1")

// UpgradeRepositoryIdentities runs before readers or sync planners see the
// store. Each bounded transaction moves rows and its cursor together. A crash
// resumes the persisted mapping before inspecting repository catalogs again.
// Callers must own the writer exclusively, as for main publication recovery.
func (s *BranchStore) UpgradeRepositoryIdentities(ctx context.Context, paths []string) error {
	var pending identityMigration
	err := s.db.View(func(txn *badger.Txn) error {
		item, e := txn.Get(identityMigrationKey)
		if errors.Is(e, badger.ErrKeyNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		return item.Value(func(b []byte) error { return json.Unmarshal(b, &pending) })
	})
	if err != nil {
		return err
	}
	if pending.Old != "" {
		if err = s.runIdentityMigration(ctx, pending); err != nil {
			return err
		}
	}
	for _, path := range paths {
		id, e := gitutil.ResolveIdentityContext(ctx, path)
		if e != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		known := false
		e = s.db.View(func(txn *badger.Txn) error {
			_, err := txn.Get([]byte("repository-identity\x00" + id.RepositoryID))
			known = err == nil
			if known {
				if _, e := txn.Get([]byte("identity-alias\x00" + id.RepositoryID)); e == nil {
					known = false
				} else if !errors.Is(e, badger.ErrKeyNotFound) {
					return e
				}
			}
			if errors.Is(err, badger.ErrKeyNotFound) {
				return nil
			}
			return err
		})
		if e != nil {
			return e
		}
		if known {
			continue
		}
		manifests := layers.NewStore(s.LayerStorage())
		if e = manifests.Resume(ctx); e != nil {
			return e
		}
		// Finish main journals before moving their inventory and cache keys.
		var scopes []string
		e = s.db.View(func(txn *badger.Txn) error {
			it := txn.NewIterator(badger.DefaultIteratorOptions)
			defer it.Close()
			p := []byte("publication\x00")
			for it.Seek(p); it.ValidForPrefix(p); it.Next() {
				scope := strings.TrimSuffix(string(it.Item().Key()[len(p):]), "\x00")
				if !strings.ContainsRune(scope, 0) {
					scopes = append(scopes, scope)
				}
			}
			return nil
		})
		if e != nil {
			return e
		}
		for _, scope := range scopes {
			if e = s.PhysicalView(scope, []string{scope}).ResumeMain(ctx); e != nil {
				return e
			}
		}
		oldIDs := map[string]bool{id.LegacyRepositoryID: true}
		states, e := manifests.MainStates()
		if e != nil {
			return e
		}
		// An old CI path cannot be reconstructed locally. The committed inventory
		// proves its history belongs to this repository. This also adopts an origin
		// fallback after deepening, without depending on the current origin spelling.
		for _, m := range states {
			if m.RepositoryID == id.RepositoryID || m.HeadCommit == "" {
				continue
			}
			cmd := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", m.HeadCommit, "HEAD")
			cmd.Dir = id.Root
			if cmd.Run() == nil {
				oldIDs[m.RepositoryID] = true
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		for old := range oldIDs {
			if old == id.RepositoryID {
				continue
			}
			m := identityMigration{Old: old, Next: id.RepositoryID, Common: id.CommonDir}
			if old != id.LegacyRepositoryID {
				m.Common = ""
			}
			if e = s.runIdentityMigration(ctx, m); e != nil {
				return e
			}
		}
		record, _ := json.Marshal(RepositoryIdentityRecord{id.RepositoryID, id.RepositoryIDSource})
		if e = s.db.Update(func(txn *badger.Txn) error { return txn.Set([]byte("repository-identity\x00"+id.RepositoryID), record) }); e != nil {
			return e
		}
	}
	return nil
}

func (m identityMigration) scope(scope string) string {
	for _, family := range []string{"@w/", "@d/"} {
		if view, ok := strings.CutPrefix(scope, family+m.Old+"/"); ok {
			// Old views were root or the worktree admin basename. Already-local views
			// (e.g. an origin ID becoming a root ID) retain their checkout isolation.
			if len(view) >= 25 && view[len(view)-25] == '-' {
				return family + m.Next + "/" + view
			}
			if m.Common == "" {
				return family + m.Next + "/legacy-" + m.Old + "-" + view
			}
			gd := m.Common
			if view != "root" {
				gd = filepath.Join(m.Common, "worktrees", view)
			}
			return family + m.Next + "/" + gitutil.LocalViewID(m.Common, gd)
		}
	}
	return scope
}
func (m identityMigration) rewrite(key, value []byte) ([]byte, []byte, error) {
	k, v, err := layers.RewriteIdentity(key, value, m.Old, m.Next, m.scope)
	if err != nil {
		return nil, nil, err
	}
	for _, prefix := range keyScopePrefixes {
		if strings.HasPrefix(string(k), prefix) {
			sep := ":"
			if strings.HasSuffix(prefix, "\x00") {
				sep = "\x00"
			}
			scope, rest, ok := strings.Cut(string(k)[len(prefix):], sep)
			if ok {
				k = []byte(prefix + m.scope(scope) + sep + rest)
			}
			return k, v, nil
		}
	}
	p := strings.Split(string(k), "\x00")
	if len(p) > 1 {
		switch p[0] {
		case "generation", "retired-scope", "sn", "sf", "se", "ef":
			p[1] = m.scope(p[1])
			k = []byte(strings.Join(p, "\x00"))
		}
	}
	return k, v, nil
}

func (s *BranchStore) runIdentityMigration(ctx context.Context, m identityMigration) error {
	if err := s.WaitSearchUpgrade(ctx); err != nil {
		return err
	}
	// Identity migration rewrites raw rows. Rebuild derived degrees after its
	// durable cursor completes, including after an interrupted migration.
	if err := s.db.Update(func(txn *badger.Txn) error {
		if err := txn.Delete([]byte(searchSchemaKey)); err != nil {
			return err
		}
		if err := txn.Delete([]byte(searchProgressKey)); err != nil {
			return err
		}
		return txn.Delete([]byte(degreeSchemaKey))
	}); err != nil {
		return err
	}
	// A durable cursor makes even large parse caches bounded in memory. Reads
	// are unavailable until completion; normal opens never expose mixed IDs.
	budget := 64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		next := m
		done := false
		err := s.db.Update(func(txn *badger.Txn) error {
			opts := badger.DefaultIteratorOptions
			opts.PrefetchValues = false
			it := txn.NewIterator(opts)
			defer func() {
				if it != nil {
					it.Close()
				}
			}()
			it.Seek(m.Cursor)
			if it.Valid() && bytes.Equal(it.Item().Key(), m.Cursor) {
				it.Next()
			}
			type row struct{ k, v, nk, nv []byte }
			var rows []row
			bytesRead := 0
			for it.Valid() && len(rows) < budget && bytesRead < 4<<20 {
				if err := ctx.Err(); err != nil {
					return err
				}
				item := it.Item()
				k := item.KeyCopy(nil)
				next.Cursor = k
				// Only relevant families are decoded; parse artifacts remain byte-identical.
				v, e := item.ValueCopy(nil)
				if e != nil {
					return e
				}
				bytesRead += len(k) + len(v)
				nk, nv, e := m.rewrite(k, v)
				if e != nil {
					return e
				}
				rows = append(rows, row{k, v, nk, nv})
				it.Next()
			}
			done = !it.Valid()
			it.Close()
			it = nil
			for _, r := range rows {
				if bytes.Equal(r.k, r.nk) && bytes.Equal(r.v, r.nv) {
					continue
				}
				if !bytes.Equal(r.k, r.nk) {
					if existing, e := txn.Get(r.nk); e == nil {
						b, e := existing.ValueCopy(nil)
						if e != nil {
							return e
						}
						if !bytes.Equal(b, r.nv) {
							return fmt.Errorf("repository identity migration conflict at %q", r.nk)
						}
					} else if !errors.Is(e, badger.ErrKeyNotFound) {
						return e
					}
					if json.Valid(r.v) {
						if e := indexNodeMutation(txn, r.k, nil, true); e != nil {
							return e
						}
					}
					if e := txn.Delete(r.k); e != nil {
						return e
					}
				}
				if json.Valid(r.nv) {
					if e := indexNodeMutation(txn, r.nk, r.nv, false); e != nil {
						return e
					}
				}
				if e := txn.Set(r.nk, r.nv); e != nil {
					return e
				}
			}
			if done {
				if err := txn.Delete([]byte("identity-alias\x00" + m.Next)); err != nil {
					return err
				}
				alias := m
				alias.Cursor = nil
				data, _ := json.Marshal(alias)
				if err := txn.Set([]byte("identity-alias\x00"+m.Old), data); err != nil {
					return err
				}
				return txn.Delete(identityMigrationKey)
			}
			b, _ := json.Marshal(next)
			return txn.Set(identityMigrationKey, b)
		})
		if errors.Is(err, badger.ErrTxnTooBig) && budget > 1 {
			budget = max(1, budget/2)
			continue
		}
		if err != nil {
			return err
		}
		if done {
			if err := backfillDegrees(s.db); err != nil {
				return err
			}
			return backfillSearch(s.db)
		}
		m = next
	}
}

// UpgradedIdentity maps external sync bookkeeping through the same durable
// mappings used for manifests. Chains also cover a later shallow-to-full change.
func (s *BranchStore) UpgradedIdentity(scope, repo string) (string, string, error) {
	err := s.db.View(func(txn *badger.Txn) error {
		for i := 0; i < 32; i++ {
			item, e := txn.Get([]byte("identity-alias\x00" + repo))
			if errors.Is(e, badger.ErrKeyNotFound) {
				return nil
			}
			if e != nil {
				return e
			}
			var m identityMigration
			if e = item.Value(func(b []byte) error { return json.Unmarshal(b, &m) }); e != nil {
				return e
			}
			scope = m.scope(scope)
			repo = m.Next
		}
		return fmt.Errorf("repository identity alias cycle")
	})
	return scope, repo, err
}

// ensureIdentityUpgrade temporarily takes the writer only when the identity
// catalog is absent or obsolete. Normal read-only opens remain read-only.
func ensureIdentityUpgrade(path string, paths []string) error {
	s, err := NewReadOnlyBranchStore(path, "default", []string{"default"})
	if err != nil {
		return err
	}
	needed := false
	err = s.db.View(func(txn *badger.Txn) error {
		if _, e := txn.Get(identityMigrationKey); e == nil {
			needed = true
		} else if !errors.Is(e, badger.ErrKeyNotFound) {
			return e
		}
		for _, p := range paths {
			id, e := gitutil.ResolveIdentity(p)
			if e != nil {
				continue
			}
			if _, e = txn.Get([]byte("repository-identity\x00" + id.RepositoryID)); errors.Is(e, badger.ErrKeyNotFound) {
				needed = true
			} else if e != nil {
				return e
			}
			if _, e = txn.Get([]byte("identity-alias\x00" + id.RepositoryID)); e == nil {
				needed = true
			} else if !errors.Is(e, badger.ErrKeyNotFound) {
				return e
			}
		}
		return nil
	})
	closeErr := s.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if !needed {
		return nil
	}
	s, err = NewBranchStore(path, "default", []string{"default"})
	if err != nil {
		return fmt.Errorf("upgrade repository identity (requires exclusive writer): %w", err)
	}
	defer s.Close()
	return s.UpgradeRepositoryIdentities(context.Background(), paths)
}
