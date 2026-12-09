package embedded

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/dgraph-io/badger/v4"
)

func TestUpdateBoundsConflicts(t *testing.T) {
	s, err := NewBranchStore(filepath.Join(t.TempDir(), "graph"), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	attempts := 0
	err = s.update(func(*badger.Txn) error { attempts++; return badger.ErrConflict })
	if !errors.Is(err, badger.ErrConflict) || attempts != 32 {
		t.Fatalf("attempts=%d error=%v", attempts, err)
	}
}
