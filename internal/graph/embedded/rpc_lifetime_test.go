package embedded

import (
	"errors"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"testing"
)

func TestOwnerLeaseSurvivesBorrowedView(t *testing.T) {
	path := t.TempDir()
	lock, err := daemon.TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewBranchStore(path, "main", []string{"main"})
	if err != nil {
		lock.Close()
		t.Fatal(err)
	}
	s.OnClose(lock.Close)
	defer s.Close()
	if err := s.View("feature", []string{"feature", "main"}).Close(); err != nil {
		t.Fatal(err)
	}
	if second, err := daemon.TryLock(path); !errors.Is(err, daemon.ErrOwned) {
		if second != nil {
			second.Close()
		}
		t.Fatalf("borrowed close released lock: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := daemon.TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	reopened, err := NewBranchStore(path, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	reopened.Close()
}
