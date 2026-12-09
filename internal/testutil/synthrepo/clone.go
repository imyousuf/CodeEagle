package synthrepo

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

// CloneBranch makes a normal clone with only the requested local branch.
// origin/HEAD names the source checkout's default, which can differ from it.
func (r *Repo) CloneBranch(ctx context.Context, name, branch string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\\`) {
		return "", fmt.Errorf("invalid clone name")
	}
	dir := filepath.Join(r.Root, name)
	_, err := r.git(ctx, r.Root, "clone", "-q", "--branch", branch, "--", r.Dir, dir)
	return dir, err
}
