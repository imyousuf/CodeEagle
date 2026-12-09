package synthrepo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func generate(t *testing.T, opts Options) *Repo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	r, err := Generate(context.Background(), t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func gitTest(t *testing.T, r *Repo, dir string, args ...string) string {
	t.Helper()
	out, err := r.git(context.Background(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

func TestDeterministicHistoryAndContent(t *testing.T) {
	opts := Options{Seed: 42, Files: 40, Packages: 6, History: 4}
	a, b := generate(t, opts), generate(t, opts)
	if a.MainCommit != b.MainCommit {
		t.Fatal("same seed produced different commit histories")
	}
	if got := gitTest(t, a, a.Dir, "rev-list", "--count", "main"); got != "4" {
		t.Fatalf("history length = %s", got)
	}
	if got := strings.Fields(gitTest(t, a, a.Dir, "ls-files")); len(got) != 40 {
		t.Fatalf("tracked files = %d", len(got))
	}
	for _, path := range []string{"packages/p000/README.md", "packages/p000/entry.go", "packages/p000/helper.go", "packages/p001/entry.py", "packages/p002/entry.ts"} {
		if _, err := os.Stat(filepath.Join(a.Dir, path)); err != nil {
			t.Error(err)
		}
	}
	c := generate(t, Options{Seed: 43, Files: 40, Packages: 6, History: 4})
	if a.MainCommit == c.MainCommit {
		t.Fatal("different seed should change content")
	}
}

func TestBranchesWorktreesAndDirtyEdits(t *testing.T) {
	ctx := context.Background()
	r := generate(t, Options{Seed: 7, Files: 50})
	changes := Changes{Edits: 2, Adds: 3, Deletes: 1, Renames: 2}
	branch, err := r.Branch(ctx, "feature/test", changes)
	if err != nil {
		t.Fatal(err)
	}
	diff := gitTest(t, r, r.Dir, "diff", "--no-renames", "--name-only", "main", branch)
	if got := len(strings.Fields(diff)); got != changes.Size() {
		t.Fatalf("diff paths = %d, want %d: %s", got, changes.Size(), diff)
	}
	status := gitTest(t, r, r.Dir, "diff", "--name-status", "-M", "main", branch)
	for _, want := range []string{"M\t", "A\t", "D\t", "R100\t"} {
		if !strings.Contains(status, want) {
			t.Errorf("missing %q in %s", want, status)
		}
	}
	attached, err := r.Worktree(ctx, "attached", branch, false)
	if err != nil {
		t.Fatal(err)
	}
	detached, err := r.Worktree(ctx, "detached", branch, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitTest(t, r, attached, "symbolic-ref", "--short", "HEAD"); got != branch {
		t.Fatalf("attached HEAD = %s", got)
	}
	if got := gitTest(t, r, detached, "rev-parse", "--abbrev-ref", "HEAD"); got != "HEAD" {
		t.Fatalf("detached HEAD = %s", got)
	}
	if err := r.Dirty(ctx, detached, Changes{Edits: 1, Adds: 1, Deletes: 1, Renames: 1}); err != nil {
		t.Fatal(err)
	}
	if got := gitTest(t, r, detached, "status", "--porcelain", "--untracked-files=all"); len(strings.Split(got, "\n")) != 5 {
		t.Fatalf("dirty paths: %s", got)
	}
	for _, dir := range []string{r.Dir, attached} {
		if got := gitTest(t, r, dir, "status", "--porcelain"); got != "" {
			t.Fatalf("another checkout changed: %s", got)
		}
	}
	if info, err := os.Stat(filepath.Join(detached, ".git")); err != nil || info.IsDir() {
		t.Fatalf("worktree .git should be a file: %v", err)
	}
}

func TestScaleAndDeterministicBranches(t *testing.T) {
	opts := Options{Seed: 9, Files: 40, Branches: 5, Worktrees: 5, Detached: 2, DiffSizes: []int{1, 5, 9}}
	a, b := generate(t, opts), generate(t, opts)
	if len(a.Branches) != 5 || len(a.Worktrees) != 5 {
		t.Fatalf("wrong shape: %+v", a)
	}
	if left, right := gitTest(t, a, a.Dir, "show-ref", "--heads"), gitTest(t, b, b.Dir, "show-ref", "--heads"); left != right {
		t.Fatalf("branch histories differ:\n%s\n%s", left, right)
	}
	for i, branch := range a.Branches[1:] {
		got := strings.Fields(gitTest(t, a, a.Dir, "diff", "--no-renames", "--name-only", "main", branch))
		if len(got) != opts.DiffSizes[i%len(opts.DiffSizes)] {
			t.Errorf("branch %s: %d changed paths", branch, len(got))
		}
	}
	if listing := gitTest(t, a, a.Dir, "worktree", "list", "--porcelain"); strings.Count(listing, "\ndetached") != 2 {
		t.Fatalf("expected two detached worktrees: %s", listing)
	}
	for _, r := range []*Repo{a, b} {
		if err := r.Dirty(context.Background(), r.Worktrees[4], MixedChanges(5)); err != nil {
			t.Fatal(err)
		}
	}
	if gitTest(t, a, a.Worktrees[4], "diff", "--no-ext-diff") != gitTest(t, b, b.Worktrees[4], "diff", "--no-ext-diff") {
		t.Fatal("dirty content differs")
	}
	path := "packages/p000/added_5_0.go"
	left, err := os.ReadFile(filepath.Join(a.Worktrees[4], path))
	if err != nil {
		t.Fatal(err)
	}
	right, err := os.ReadFile(filepath.Join(b.Worktrees[4], path))
	if err != nil || string(left) != string(right) {
		t.Fatalf("dirty additions differ: %v", err)
	}
	target := TargetScale(1)
	if target.Files != 36000 || target.Branches != 300 || target.Worktrees != 250 || target.Detached != 84 {
		t.Fatalf("wrong target preset: %+v", target)
	}
}

func TestInvalidOptionsDoNotCreateRepo(t *testing.T) {
	for _, opts := range []Options{{Files: -1}, {Files: 5}, {Packages: -1}, {History: -1}, {Branches: 1, Worktrees: 3}, {Worktrees: 2, Detached: 2}, {DiffSizes: []int{-1}}} {
		root := t.TempDir()
		if _, err := Generate(context.Background(), root, opts); err == nil {
			t.Errorf("accepted invalid options: %+v", opts)
		}
		entries, err := os.ReadDir(root)
		if err != nil || len(entries) != 0 {
			t.Fatalf("invalid options modified root: %v %v", entries, err)
		}
	}
}

func TestHelpersRejectInvalidRequests(t *testing.T) {
	r := generate(t, Options{})
	ctx := context.Background()
	for _, name := range []string{"bad:name", "../escape", "-option"} {
		if _, err := r.Branch(ctx, name, Changes{}); err == nil {
			t.Errorf("accepted branch %q", name)
		}
	}
	for _, changes := range []Changes{{Edits: -1}, {Adds: -1}, {Renames: len(r.Sources) + 1}} {
		if _, err := r.Branch(ctx, "invalid", changes); err == nil {
			t.Errorf("accepted changes %+v", changes)
		}
	}
	if _, err := r.Worktree(ctx, "../escape", "main", true); err == nil {
		t.Fatal("accepted escaping worktree path")
	}
	if err := r.Dirty(ctx, t.TempDir(), Changes{Adds: 1}); err == nil {
		t.Fatal("accepted an unrelated directory")
	}
	if got := gitTest(t, r, r.Dir, "status", "--porcelain"); got != "" {
		t.Fatalf("invalid requests dirtied main: %s", got)
	}
}
