package gitutil

import (
	"context"
	"os"
	"strings"
)

// WorktreeRoots returns live attached and detached checkouts, including the
// original checkout. Missing/prunable administrative entries are not watches.
func WorktreeRoots(ctx context.Context, root string) ([]string, error) {
	out, err := identityGit(ctx, root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var roots []string
	for _, field := range strings.Split(out, "\x00") {
		if !strings.HasPrefix(field, "worktree ") {
			continue
		}
		path := strings.TrimPrefix(field, "worktree ")
		if st, err := os.Stat(path); err != nil || !st.IsDir() {
			continue
		}
		path, err = canonical(path)
		if err != nil {
			return nil, err
		}
		roots = append(roots, path)
	}
	return roots, nil
}
