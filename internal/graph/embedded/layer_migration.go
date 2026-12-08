package embedded

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"strings"
)

// PendingLayerMigration records only proven repository identities. Old stores
// without provenance retain exact path hints until a later inventory proves
// their ownership; a directory name alone never establishes repository identity.
type PendingLayerMigration struct {
	Scope        string
	RepositoryID string `json:",omitempty"`
	PathHint     string `json:",omitempty"`
}

func migrationPrefix(scope string) []byte { return []byte("migration\x00" + scope + "\x00") }
func migrationKey(p PendingLayerMigration) []byte {
	kind, value := "path", p.PathHint
	if p.RepositoryID != "" {
		kind, value = "repo", p.RepositoryID
	}
	return []byte(string(migrationPrefix(p.Scope)) + kind + "\x00" + value)
}
func (s *BranchStore) PendingLayerMigrations(ctx context.Context) ([]PendingLayerMigration, error) {
	var out []PendingLayerMigration
	err := s.read(ctx, func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		p := []byte("migration\x00")
		for it.Seek(p); it.ValidForPrefix(p); it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var entry PendingLayerMigration
			if err := it.Item().Value(func(b []byte) error { return json.Unmarshal(b, &entry) }); err != nil {
				return err
			}
			out = append(out, entry)
		}
		return nil
	})
	return out, err
}

func retireLayerInTxn(ctx context.Context, txn *badger.Txn, scope string, eager bool) error {
	item, err := txn.Get([]byte("lm\x00" + scope + "\x00"))
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var meta layers.Metadata
	if err := item.Value(func(b []byte) error { return gob.NewDecoder(bytes.NewReader(b)).Decode(&meta) }); err != nil {
		return err
	}
	// The common path has neither physical rows nor pending migration hints.
	options := badger.DefaultIteratorOptions
	options.PrefetchValues = false
	probe := txn.NewIterator(options)
	present := false
	for _, p := range [][]byte{[]byte(prefixNode + scope + ":"), []byte(prefixEdge + scope + ":"), migrationPrefix(scope)} {
		probe.Seek(p)
		present = present || probe.ValidForPrefix(p)
	}
	probe.Close()
	if !present {
		return nil
	}
	_, retiredErr := txn.Get(retiredKey(scope))
	wasRetired := retiredErr == nil
	if retiredErr != nil && !errors.Is(retiredErr, badger.ErrKeyNotFound) {
		return retiredErr
	}
	owners := map[string]string{}
	claim := func(path, repo string) {
		if old, ok := owners[path]; ok && old != repo {
			owners[path] = ""
		} else {
			owners[path] = repo
		}
	}
	it := txn.NewIterator(badger.DefaultIteratorOptions)
	p := []byte("mf\x00")
	var repositories []string
	for it.Seek(p); it.ValidForPrefix(p); {
		if err := ctx.Err(); err != nil {
			it.Close()
			return err
		}
		parts := strings.SplitN(string(it.Item().Key()), "\x00", 3)
		if len(parts) == 3 {
			repositories = append(repositories, parts[1])
			// Skip this repository's whole inventory; only pending paths are
			// point-read below, never all main files on each branch save.
			it.Seek([]byte("mf\x00" + parts[1] + "\x01"))
		} else {
			it.Next()
		}
	}
	it.Close()
	owner := func(path string) (string, error) {
		if repo, ok := owners[path]; ok {
			return repo, nil
		}
		for _, repo := range repositories {
			if _, err := txn.Get([]byte("mf\x00" + repo + "\x00" + path)); err == nil {
				claim(path, repo)
			} else if !errors.Is(err, badger.ErrKeyNotFound) {
				return "", err
			}
		}
		if item, err := txn.Get([]byte("m\x00" + scope + "\x00" + path)); err == nil {
			var f layers.File
			if err := item.Value(func(b []byte) error { return gob.NewDecoder(bytes.NewReader(b)).Decode(&f) }); err != nil {
				return "", err
			}
			claim(path, layers.FileRepository(meta, f))
		} else if !errors.Is(err, badger.ErrKeyNotFound) {
			return "", err
		}
		if _, ok := owners[path]; !ok {
			owners[path] = ""
		}
		return owners[path], nil
	}
	ready := func(repo string) bool {
		if repo == "" {
			return false
		}
		_, err := txn.Get([]byte("lr\x00" + scope + "\x00" + repo + "\x00"))
		return err == nil || (!meta.Partitioned && meta.RepositoryID == repo)
	}
	pending := map[string]PendingLayerMigration{}
	var obsolete [][]byte
	it = txn.NewIterator(badger.DefaultIteratorOptions)
	p = migrationPrefix(scope)
	for it.Seek(p); it.ValidForPrefix(p); it.Next() {
		var entry PendingLayerMigration
		if err := it.Item().Value(func(b []byte) error { return json.Unmarshal(b, &entry) }); err != nil {
			it.Close()
			return err
		}
		obsolete = append(obsolete, it.Item().KeyCopy(nil))
		if entry.RepositoryID == "" {
			var err error
			entry.RepositoryID, err = owner(entry.PathHint)
			if err != nil {
				it.Close()
				return err
			}
		}
		if !ready(entry.RepositoryID) {
			pending[string(migrationKey(entry))] = entry
		}
	}
	it.Close()
	it = txn.NewIterator(badger.DefaultIteratorOptions)
	p = []byte(prefixNode + scope + ":")
	for it.Seek(p); !wasRetired && it.ValidForPrefix(p); it.Next() {
		if err := ctx.Err(); err != nil {
			it.Close()
			return err
		}
		var n graph.Node
		if err := it.Item().Value(func(b []byte) error { return json.Unmarshal(b, &n) }); err != nil {
			it.Close()
			return err
		}
		repo, err := owner(n.FilePath)
		if err != nil {
			it.Close()
			return err
		}
		if n.FilePath != "" && !ready(repo) {
			entry := PendingLayerMigration{Scope: scope, RepositoryID: repo, PathHint: n.FilePath}
			if entry.RepositoryID != "" {
				entry.PathHint = ""
			}
			pending[string(migrationKey(entry))] = entry
		}
	}
	it.Close()
	families := retiredFamilies(scope)
	if eager && !wasRetired {
		for _, p := range families {
			it := txn.NewIterator(options)
			for it.Seek(p); it.ValidForPrefix(p); it.Next() {
				if err := ctx.Err(); err != nil {
					it.Close()
					return err
				}
				obsolete = append(obsolete, it.Item().KeyCopy(nil))
			}
			it.Close()
		}
	}
	for _, key := range obsolete {
		if err := txn.Delete(key); err != nil {
			return err
		}
	}
	for key, entry := range pending {
		b, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		if err := txn.Set([]byte(key), b); err != nil {
			return err
		}
	}
	if !wasRetired {
		marker := retiredScope{Complete: eager}
		data, err := json.Marshal(marker)
		if err != nil {
			return err
		}
		return txn.Set(retiredKey(scope), data)
	}
	return nil
}

// RetireMaterializedLayer runs after manifest publication. Readers already
// use that manifest, so chunked removal of obsolete physical keys cannot expose
// a half-deleted graph. Manifest/cache families and other scopes are untouched.
func (s *BranchStore) RetireMaterializedLayer(ctx context.Context, scope string) error {
	meta, err := layers.NewStore(s.LayerStorage()).Metadata(ctx, scope)
	if err != nil {
		return err
	}
	if meta.Generation == 0 {
		return errors.New("cannot retire scope without a published manifest")
	}
	// Replacement already publishes retirement. Never run the potentially
	// large physical cleanup on the indexing lane.
	return ctx.Err()
}
