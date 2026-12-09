package gitutil

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultBranchNoResolvableRef(t *testing.T) {
	repo := newRepo(t)
	for _, args := range [][]string{{"branch", "-m", "develop"}, {"checkout", "--detach"}} {
		if _, err := runGit(repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err := ResolveDefaultBranch(repo)
	if err == nil || !strings.Contains(err.Error(), "no resolvable default branch") {
		t.Fatalf("missing resolution error: %v", err)
	}
}

func TestDefaultBranchSmokeShapes(t *testing.T) {
	for _, name := range []string{"feature", "develop"} {
		t.Run(name, func(t *testing.T) {
			origin := newRepo(t)
			if _, err := runGit(origin, "branch", "-m", name); err != nil {
				t.Fatal(err)
			}
			if got := DetectDefaultBranch([]string{origin}); got != name {
				t.Fatalf("current branch fallback: %q", got)
			}
			clone := filepath.Join(t.TempDir(), "clone")
			if _, err := runGit(origin, "clone", "--branch", name, "--", origin, clone); err != nil {
				t.Fatal(err)
			}
			if got := DetectDefaultBranch([]string{clone}); got != name {
				t.Fatalf("default = %q, want %q", got, name)
			}
			// Keep origin/HEAD, but check out a different branch and remove the local default.
			if _, err := runGit(clone, "checkout", "-b", "other"); err != nil {
				t.Fatal(err)
			}
			if _, err := runGit(clone, "branch", "-D", name); err != nil {
				t.Fatal(err)
			}
			if got := DetectDefaultBranch([]string{clone}); got != name {
				t.Fatalf("remote default = %q, want %q", got, name)
			}
			_, reads := BuildReadBranches([]string{clone})
			if len(reads) != 2 || reads[1] != name {
				t.Fatalf("read order = %v", reads)
			}
		})
	}
}
