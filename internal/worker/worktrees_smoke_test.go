package worker

import (
	"context"
	"slices"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
)

func TestWatchPathsIncludeLiveWorktrees(t *testing.T) {
	r, err := synthrepo.Generate(context.Background(), t.TempDir(), synthrepo.Options{Files: 12, History: 1, Branches: 2, Worktrees: 3, Detached: 1, DiffSizes: []int{0}})
	if err != nil {
		t.Fatal(err)
	}
	p := Project{Name: "project", Root: r.Dir, Repos: []string{r.Dir}}
	paths := WatchPaths(p)
	for _, root := range r.Worktrees {
		if !slices.Contains(paths, root) {
			t.Errorf("unwatched worktree: %s", root)
		}
	}
}
