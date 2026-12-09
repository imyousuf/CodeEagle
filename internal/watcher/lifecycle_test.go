package watcher

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestClosedWorktreeReturnsWatchBudget(t *testing.T) {
	budget := NewBudget(1)
	for i := 0; i < 3; i++ {
		root := t.TempDir()
		w, err := NewWatcher(WatcherConfig{Paths: []string{root}, Tiering: &Tiering{Budget: budget}})
		if err != nil {
			t.Fatal(err)
		}
		ch, err := w.Start(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if w.Stats().Watched != 1 {
			t.Fatalf("iteration %d: budget retained after removed worktree: %+v", i, w.Stats())
		}
		if err := os.WriteFile(filepath.Join(root, "saved.go"), []byte("package test\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		for range ch {
		}
	}
}
