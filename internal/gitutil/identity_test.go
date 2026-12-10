package gitutil

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	if !strings.HasPrefix(main.ViewID, "root-") {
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
	if id.Root != odd || id.CommonDir != filepath.Join(odd, ".git") || !strings.HasPrefix(id.ViewID, "root-") {
		t.Fatalf("ambiguous identity: %+v", id)
	}
}

func portableGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGit(dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

func portableRepo(t *testing.T, label string) string {
	t.Helper()
	dir := t.TempDir()
	portableGit(t, dir, "init", "-q", "-b", "main")
	portableGit(t, dir, "config", "user.name", "Identity Test")
	portableGit(t, dir, "config", "user.email", "identity@example.invalid")
	portableGit(t, dir, "config", "commit.gpgsign", "false")
	write(t, dir, "README", label+"\n")
	commit(t, dir, "root")
	return dir
}

func TestPortableRepositoryIdentityAcrossClones(t *testing.T) {
	source := portableRepo(t, "first independent history")
	write(t, source, "later.txt", "later\n")
	commit(t, source, "later")
	var ids []*Identity
	for _, name := range []string{"clone-a", "clone-b"} {
		parent := t.TempDir()
		clone := filepath.Join(parent, name)
		portableGit(t, parent, "clone", "-q", "--no-local", source, clone)
		wt := filepath.Join(parent, "worktree")
		portableGit(t, clone, "worktree", "add", "--detach", wt, "HEAD")
		for _, path := range []string{clone, wt} {
			id, err := ResolveIdentity(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(id.RepositoryID) != 24 || id.RepositoryIDSource != "root-commits" {
				t.Fatalf("identity %+v", id)
			}
			ids = append(ids, id)
			live, err := LiveWorktreeScopes(clone)
			if err != nil || !live[id.DirtyScope()] {
				t.Fatalf("live=%v err=%v", live, err)
			}
		}
	}
	views := map[string]bool{}
	for _, id := range ids {
		if id.RepositoryID != ids[0].RepositoryID {
			t.Fatalf("clone identity differs: %+v", ids)
		}
		if views[id.DirtyScope()] {
			t.Fatal("independent checkouts share dirty scope")
		}
		views[id.DirtyScope()] = true
	}
	other, err := ResolveIdentity(portableRepo(t, "second independent history"))
	if err != nil {
		t.Fatal(err)
	}
	if other.RepositoryID == ids[0].RepositoryID {
		t.Fatal("unrelated histories share identity")
	}
}

func TestShallowPortableIdentityFallback(t *testing.T) {
	source := portableRepo(t, "shallow source")
	write(t, source, "tip.txt", "tip\n")
	commit(t, source, "tip")
	origin := (&url.URL{Scheme: "file", Path: source}).String()
	var prior string
	for i := 0; i < 2; i++ {
		parent := t.TempDir()
		clone := filepath.Join(parent, "shallow")
		portableGit(t, parent, "clone", "-q", "--depth=1", origin, clone)
		id, err := ResolveIdentity(clone)
		if err != nil {
			t.Fatal(err)
		}
		if id.RepositoryIDSource != "origin-url" {
			t.Fatalf("shallow source %+v", id)
		}
		if prior != "" && prior != id.RepositoryID {
			t.Fatal("shallow clones disagree")
		}
		prior = id.RepositoryID
		portableGit(t, clone, "remote", "remove", "origin")
		fallback, err := ResolveIdentity(clone)
		if err != nil {
			t.Fatal(err)
		}
		if fallback.RepositoryIDSource != "git-common-dir" || fallback.RepositoryID != fallback.LegacyRepositoryID {
			t.Fatalf("undocumented path fallback: %+v", fallback)
		}
	}
}

func TestOriginNormalization(t *testing.T) {
	want := normalizedOrigin("git@EXAMPLE.com:team/project.git", "/unused")
	for _, remote := range []string{"https://user:secret@example.com/team/project.git/", "ssh://git@example.com:22/team/project.git", "https://example.com:443/team/project"} {
		if got := normalizedOrigin(remote, "/unused"); got != want {
			t.Fatalf("%s normalized=%s want=%s", remote, got, want)
		}
	}
}

// Root commits are listed once per HEAD commit: later resolutions, in this
// process or another, read them from the cache instead of walking history.
func TestRootCommitsAreCachedPerHead(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("HOME", cache)
	defer func(d time.Duration) { persistRootsAfter = d }(persistRootsAfter)
	persistRootsAfter = 0
	repo := portableRepo(t, "cached identity")
	first, err := ResolveIdentity(repo)
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(cache, "codeeagle", "identity", "*"))
	if len(files) != 1 {
		t.Fatalf("cache files = %v, want one", files)
	}
	// A cached answer is used as is: prove it by planting a different root
	// list and dropping the in-memory copy.
	planted := strings.Repeat("a", 40)
	if err := os.WriteFile(files[0], []byte(planted+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rootCache.Clear()
	again, err := ResolveIdentity(repo)
	if err != nil {
		t.Fatal(err)
	}
	if again.RepositoryID != identityDigest("git-roots-v1\x00"+planted) {
		t.Fatalf("cache not used: %s vs first %s", again.RepositoryID, first.RepositoryID)
	}
	// A new HEAD is a new key; its roots are listed again and are the real ones.
	write(t, repo, "next.txt", "next\n")
	commit(t, repo, "next")
	rootCache.Clear()
	moved, err := ResolveIdentity(repo)
	if err != nil {
		t.Fatal(err)
	}
	if moved.RepositoryID != first.RepositoryID {
		t.Fatalf("after a new commit id=%s, want %s", moved.RepositoryID, first.RepositoryID)
	}
	// A corrupt cache entry is ignored.
	files, _ = filepath.Glob(filepath.Join(cache, "codeeagle", "identity", "*"))
	for _, f := range files {
		os.WriteFile(f, []byte("not-an-oid\n"), 0o644)
	}
	rootCache.Clear()
	fixed, err := ResolveIdentity(repo)
	if err != nil {
		t.Fatal(err)
	}
	if fixed.RepositoryID != first.RepositoryID {
		t.Fatalf("corrupt cache was trusted: %s", fixed.RepositoryID)
	}
}
