package indexer

import (
	"context"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestDirtyFailureAdvancesWorkingPathsAndContinues(t *testing.T) {
	root, s, p := retryFixture(t)
	ctx := context.Background()
	state := &SyncState{}
	if err := syncGitRepo(ctx, retryIndexer(root, s, p), root, state, false, "main"); err != nil {
		t.Fatal(err)
	}
	head := state.GetBranchState("main").LastCommit
	retryWrite(t, root, "bad.go", "package p\nfunc DirtyBad() {}\n")
	retryWrite(t, root, "good.go", "package p\nfunc DirtyGood() {}\n")
	p.fail = true
	p.attempts = nil
	idx := retryIndexer(root, s, p)
	if err := syncGitRepo(ctx, idx, root, state, false, "main"); err != nil {
		t.Fatalf("dirty per-file failure aborted: %v", err)
	}
	bs := state.GetBranchState("main")
	if bs.LastCommit != head || !reflect.DeepEqual(bs.WorkingTreePaths, []string{"bad.go", "good.go"}) || !reflect.DeepEqual(retryStatePaths(t, bs), []string{"bad.go"}) {
		t.Fatalf("dirty progress %+v", bs)
	}
	if !reflect.DeepEqual(p.attempts, []string{"bad.go", "good.go"}) {
		t.Fatalf("did not continue past bad file exactly once: %v", p.attempts)
	}
	if len(idx.Stats().Errors) != 1 {
		t.Fatalf("errors %v", idx.Stats().Errors)
	}
	// Revert both files without changing HEAD. RetryPaths restores the bad file,
	// WorkingTreePaths restores the good file, and both ledgers become empty.
	retryWrite(t, root, "bad.go", "package p\nfunc Bad() {}\n")
	retryWrite(t, root, "good.go", "package p\nfunc Good() {}\n")
	p.fail = false
	p.attempts = nil
	if err := syncGitRepo(ctx, retryIndexer(root, s, p), root, state, false, "main"); err != nil {
		t.Fatal(err)
	}
	if len(retryStatePaths(t, bs)) != 0 || len(bs.WorkingTreePaths) != 0 {
		t.Fatalf("restored state %+v", bs)
	}
	if !reflect.DeepEqual(p.attempts, []string{"bad.go", "good.go"}) {
		t.Fatalf("restored paths %v", p.attempts)
	}
}

func TestWorktreeRecordedPathMatchesMainInMultiRepo(t *testing.T) {
	repo, err := synthrepo.Generate(context.Background(), t.TempDir(), synthrepo.Options{Files: 12, History: 1, Worktrees: 2, Detached: 1})
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	main := NewIndexer(IndexerConfig{RepoRoots: []string{repo.Dir, other}})
	wt := NewIndexer(IndexerConfig{RepoRoots: []string{repo.Worktrees[1], other}})
	if !IsGitRepo(repo.Worktrees[1]) {
		t.Fatal("gitfile worktree rejected")
	}
	path := "packages/p000/entry.go"
	if a, b := main.toRelativePath(filepath.Join(repo.Dir, path)), wt.toRelativePath(filepath.Join(repo.Worktrees[1], path)); a != b {
		t.Fatalf("main=%s worktree=%s", a, b)
	}
}

func TestDetachedCleanupRegistry(t *testing.T) {
	ctx := context.Background()
	repo, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 12, History: 1, Worktrees: 2, Detached: 1})
	if err != nil {
		t.Fatal(err)
	}
	id, err := gitutil.ResolveIdentity(repo.Worktrees[1])
	if err != nil {
		t.Fatal(err)
	}
	scope := id.CommittedScope()
	store, err := embedded.NewBranchStore(t.TempDir(), scope, []string{scope})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.AddNode(ctx, &graph.Node{ID: "kept", Type: graph.NodeFunction}); err != nil {
		t.Fatal(err)
	}
	state := &SyncState{ScopeRegistryReady: true}
	state.GetBranchState(scope).RepositoryID = id.RepositoryID
	if err := CleanupStaleBranches(ctx, store, repo.Dir, state, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetNode(ctx, "kept"); err != nil {
		t.Fatal("deleted live detached scope")
	}
	cmd := exec.Command("git", "worktree", "remove", repo.Worktrees[1])
	cmd.Dir = repo.Dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("remove fixture worktree: %v %s", err, out)
	}
	if err := CleanupStaleBranches(ctx, store, repo.Dir, state, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetNode(ctx, "kept"); err == nil {
		t.Fatal("dead detached scope survived")
	}
}

type noStatsStore struct{ graph.Store }

func (noStatsStore) Stats(context.Context) (*graph.GraphStats, error) { panic("hot path graph scan") }
func TestStatsDoesNotScanGraph(t *testing.T) {
	idx := NewIndexer(IndexerConfig{GraphStore: noStatsStore{}})
	if s := idx.Stats(); s.NodesTotal != -1 || s.EdgesTotal != -1 {
		t.Fatalf("unknown totals must be explicit: %+v", s)
	}
}
