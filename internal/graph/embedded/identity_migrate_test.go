package embedded

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
)

func TestIdentityMigrationResume(t *testing.T) {
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m := identityMigration{Old: "old-id", Next: "portable-id", Common: "/test/repo/.git"}
	expected := map[string][]byte{}
	err = s.db.Update(func(txn *badger.Txn) error {
		for i := 0; i < 200; i++ {
			key, e := (parsecache.Key{RepositoryID: m.Old, ParserVersion: "test-v1", ConfigHash: "cfg", Path: fmt.Sprintf("f%03d.go", i), Blob: "hash"}).Bytes()
			if e != nil {
				return e
			}
			value := []byte("immutable old-id artifact payload")
			nk, nv, e := m.rewrite(key, value)
			if e != nil {
				return e
			}
			expected[string(nk)] = nv
			// Model a process exit after a committed first chunk, with a durable cursor.
			if i < 30 {
				if e = txn.Set(nk, nv); e != nil {
					return e
				}
				m.Cursor = key
			} else if e = txn.Set(key, value); e != nil {
				return e
			}
		}
		for _, key := range []string{"generation\x00@w/old-id/root\x00", "n:@w/old-id/root:node-id", "idx:ref\x00@d/old-id/root\x00name\x00f.go"} {
			b := []byte("unchanged-value")
			nk, nv, e := m.rewrite([]byte(key), b)
			if e != nil {
				return e
			}
			expected[string(nk)] = nv
			if e = txn.Set([]byte(key), b); e != nil {
				return e
			}
		}
		// Restart scanning before the graph scope families, as a real first chunk
		// would. Previously moved cache entries are harmless on replay.
		m.Cursor = nil
		b, _ := json.Marshal(m)
		return txn.Set(identityMigrationKey, b)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.UpgradeRepositoryIdentities(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	err = s.db.View(func(txn *badger.Txn) error {
		for key, want := range expected {
			item, e := txn.Get([]byte(key))
			if e != nil {
				return fmt.Errorf("%q: %w", key, e)
			}
			got, e := item.ValueCopy(nil)
			if e != nil {
				return e
			}
			if !bytes.Equal(got, want) {
				return fmt.Errorf("changed payload %q", key)
			}
		}
		if _, e := txn.Get(identityMigrationKey); e != badger.ErrKeyNotFound {
			return fmt.Errorf("marker remains: %v", e)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestForeignLegacyViewNotAdopted(t *testing.T) {
	m := identityMigration{Old: "old", Next: "new"}
	if got := m.scope("@w/old/root"); got != "@w/new/legacy-old-root" {
		t.Fatal(got)
	}
}
