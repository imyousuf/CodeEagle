package gitutil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
)

func TestWorktreeIdentityAndScopes(t *testing.T) {
	r, err := synthrepo.Generate(context.Background(), t.TempDir(), synthrepo.Options{Files: 12, History: 1, Branches: 2, Worktrees: 3, Detached: 1, DiffSizes: []int{0}})
	if err != nil {
		t.Fatal(err)
	}
	main, err := ResolveIdentity(r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if main.ViewID != "root" {
		t.Fatal(main)
	}
	for i, path := range r.Worktrees {
		id, err := ResolveIdentity(path)
		if err != nil {
			t.Fatal(err)
		}
		if id.RepositoryID != main.RepositoryID || id.CommonDir != main.CommonDir {
			t.Errorf("different repository identity: %+v", id)
		}
		scope, reads, err := ResolveReadBranches([]string{path})
		if err != nil {
			t.Fatal(err)
		}
		if i == 2 && !strings.HasPrefix(scope, "@d/"+main.RepositoryID+"/") {
			t.Fatalf("detached scope=%s", scope)
		}
		if len(reads) == 0 || reads[0] != scope {
			t.Fatal(reads)
		}
	}
	dir := r.Worktrees[2]
	if err := os.WriteFile(filepath.Join(dir, "dirty.go"), []byte("package dirty\n"), 0600); err != nil {
		t.Fatal(err)
	}
	id, err := ResolveIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	scope, reads, err := ResolveReadBranches([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	if scope != id.CommittedScope() || len(reads) == 0 || reads[0] != id.CommittedScope() {
		t.Fatalf("dirty edits must remain in committed scope=%s reads=%v", scope, reads)
	}
	live, err := LiveWorktreeScopes(r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if !live[id.DirtyScope()] || !live[id.CommittedScope()] {
		t.Fatal(live)
	}
}

func TestRejectReservedBranch(t *testing.T) {
	dir := newRepo(t)
	if _, err := runGit(dir, "checkout", "-b", "@reserved"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ResolveReadBranches([]string{dir}); err == nil {
		t.Fatal("reserved branch accepted")
	}
}

func TestIdentityNewlinePath(t *testing.T) {
	dir := newRepo(t)
	odd := filepath.Join(t.TempDir(), "repo\nwith newline")
	if err := os.Rename(dir, odd); err != nil {
		t.Fatal(err)
	}
	id, err := ResolveIdentity(odd)
	if err != nil {
		t.Fatal(err)
	}
	if id.Root != odd || id.CommonDir != filepath.Join(odd, ".git") || id.ViewID != "root" {
		t.Fatalf("ambiguous identity: %+v", id)
	}
}
