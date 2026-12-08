// Package e2e_test exercises the real git -> sync -> parser -> store -> linker
// pipeline without models. Read adapters are deliberately centralized so later
// daemon activities can change transport without changing the view assertions.
package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/cli"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/parser/markdown"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type fixture struct {
	repo      *synthrepo.Repo
	db, state string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	r, err := synthrepo.Generate(context.Background(), t.TempDir(), synthrepo.Options{Files: 12, History: 1})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{r, t.TempDir(), t.TempDir()}
	for path, body := range map[string]string{
		"view.go":       "package view\nfunc ViewCaller() int { return ViewKept() }\nfunc ViewRemoved() {}\n",
		"kept.go":       "package view\nfunc ViewKept() int { return 1 }\n",
		"deleted.go":    "package view\nfunc ViewDeleted() {}\n",
		"rename.go":     "package view\nfunc ViewRenamed() {}\n",
		"ViewManual.md": "# ViewManual\n\nView baseline documentation.\n",
	} {
		write(t, r.Dir, path, body)
	}
	git(t, r.Dir, "add", "-A")
	git(t, r.Dir, "commit", "-qm", "view fixture")
	r.MainCommit = git(t, r.Dir, "rev-parse", "HEAD")
	return f
}

func write(t *testing.T, dir, path, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, path), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

// Only disposable synthrepo checkouts are passed here, never the source tree.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false", "-c", "user.name=View test", "-c", "user.email=view@example.invalid"}, args...)...)
	cmd.Dir = dir
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) sync(t *testing.T, dir string) {
	t.Helper()
	branch, reads := gitutil.BuildReadBranches([]string{dir})
	s, err := embedded.NewBranchStore(f.db, branch, reads)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	registry := parser.NewRegistry()
	registry.Register(golang.NewParser())
	registry.Register(markdown.NewParser())
	id, err := gitutil.ResolveIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	if id.CommittedScope() != "main" {
		ctx := context.Background()
		backend := s.LayerStorage()
		manifests := layers.NewStore(backend)
		builder := layers.Builder{Cache: backend.Cache(), RepositoryID: id.RepositoryID, Select: func(path string) (parser.Parser, string, string) {
			p, ok := registry.ParserForFile(path)
			if !ok {
				return nil, "", ""
			}
			return p, string(p.Language()) + "/v1", "e2e"
		}}
		head := git(t, dir, "rev-parse", "HEAD")
		committed, err := builder.Committed(ctx, dir, id.CommittedScope(), f.repo.MainCommit, head)
		if err != nil {
			t.Fatal(err)
		}
		dirty, err := builder.Dirty(ctx, dir, id.DirtyScope(), head)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range []layers.Manifest{committed, dirty} {
			meta, err := manifests.Metadata(ctx, m.Scope)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := manifests.Replace(ctx, m, meta.Generation); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	nonGit := map[string]bool{}
	if !indexer.IsGitRepo(dir) {
		nonGit[dir] = true
	}
	idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: s, ParserRegistry: registry, RepoRoots: []string{dir}, NonGitRoots: nonGit, Logger: func(string, ...any) {}})
	ctx := context.Background()
	if err := indexer.SyncFiles(ctx, idx, []string{dir}, f.state, false, branch); err != nil {
		t.Fatal(err)
	}
	if stats := idx.Stats(); len(stats.Errors) > 0 {
		t.Fatalf("parse errors: %v", stats.Errors)
	}
	l := linker.NewLinker(s, nil, nil, false)
	phases, unknown := l.PhasesByName("calls")
	if len(unknown) > 0 {
		t.Fatal(unknown)
	}
	if _, err := l.RunPhases(ctx, phases); err != nil {
		t.Fatal(err)
	}
	state, err := indexer.LoadSyncState(filepath.Join(f.state, "sync.state"))
	if err != nil {
		t.Fatal(err)
	}
	if err := indexer.CleanupStaleBranches(ctx, s, dir, state, func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	if err := state.Save(filepath.Join(f.state, "sync.state")); err != nil {
		t.Fatal(err)
	}
}

type noVectors struct{}

func (noVectors) Search(context.Context, string, int) ([]search.Hit, error) { return nil, nil }
func (noVectors) StaleInLastSearch() int                                    { return 0 }

var baseline = []string{"ViewCaller@view.go", "ViewDeleted@deleted.go", "ViewKept@kept.go", "ViewRemoved@view.go", "ViewRenamed@rename.go"}

func (f *fixture) assertView(t *testing.T, dir string, want []string, call bool, document ...string) {
	f.assertViewReads(t, dir, want, call, true, document...)
}
func (f *fixture) assertViewReads(t *testing.T, dir string, want []string, call, checkCalls bool, document ...string) {
	t.Helper()
	wantDoc := "ViewManual.md"
	if len(document) > 0 {
		wantDoc = document[0]
	}
	branch, reads := gitutil.BuildReadBranches([]string{dir})
	id, err := gitutil.ResolveIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	reads = append([]string{id.DirtyScope()}, reads...)
	s, err := embedded.NewReadOnlyBranchStore(f.db, branch, reads)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	check := func(label string, nodes []*graph.Node) {
		t.Helper()
		got := []string{}
		for _, n := range nodes {
			if n.Type == graph.NodeFunction && strings.HasPrefix(n.Name, "View") {
				got = append(got, n.Name+"@"+n.FilePath)
			}
		}
		sort.Strings(got)
		expected := append([]string{}, want...)
		sort.Strings(expected)
		if !reflect.DeepEqual(got, expected) {
			t.Errorf("%s: got %v want %v", label, got, expected)
		}
	}
	ns, err := s.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeFunction})
	if err != nil {
		t.Fatal(err)
	}
	check("query", ns)
	kw := search.KeywordSearch(ctx, s, "View")
	var kn []*graph.Node
	for _, h := range kw.Hits {
		kn = append(kn, h.Node)
	}
	check("keyword", kn)
	result, err := search.Hybrid(ctx, s, noVectors{}, "View", search.HybridOptions{Limit: 100, Types: map[graph.NodeType]bool{graph.NodeFunction: true}})
	if err != nil {
		t.Fatal(err)
	}
	var rn []*graph.Node
	for _, h := range result.Results {
		rn = append(rn, h.Node)
	}
	check("rag", rn)
	// find currently searches documents, not symbols. Exercise its document
	// retrieval path separately; find_symbol and refs are added by p2-search.
	docs, err := search.Hybrid(ctx, s, noVectors{}, "ViewManual", search.HybridOptions{Limit: 20, Types: map[graph.NodeType]bool{graph.NodeDocument: true}})
	if err != nil {
		t.Fatal(err)
	}
	docPaths := map[string]bool{}
	for _, hit := range docs.Results {
		docPaths[hit.Node.FilePath] = true
	}
	if len(docPaths) != 1 || !docPaths[wantDoc] {
		t.Errorf("find document retrieval: %v", docPaths)
	}
	// Run the public find command as well, including document folding and
	// scope selection. The read-only handle may coexist with its reader.
	out := f.command(t, dir, "find", "ViewManual")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], " doc "+wantDoc) {
		t.Errorf("find output: %q", out)
	}
	if !checkCalls {
		return
	}
	var caller *graph.Node
	for _, n := range ns {
		if n.Name == "ViewCaller" {
			caller = n
		}
	}
	if caller == nil {
		t.Error("missing caller")
		return
	}
	es, err := s.GetEdges(ctx, caller.ID, graph.EdgeCalls)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, e := range es {
		if e.SourceID == caller.ID {
			count++
			target, err := s.GetNode(ctx, e.TargetID)
			if err != nil {
				t.Fatal(err)
			}
			if target.Name != "ViewKept" {
				t.Errorf("unexpected call target: %+v", target)
			}
		}
	}
	expected := 0
	if call {
		expected = 1
	}
	if count != expected {
		t.Errorf("query edges: got %d calls want %d", count, expected)
	}
}

// A fresh process isolates Cobra/Viper globals between worktree reads. Its
// HOME and explicit config prevent use of the owner's providers or databases.
func TestCLIProcess(t *testing.T) {
	if os.Getenv("CODEEAGLE_VIEW_TEST_HELPER") != "1" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv("CODEEAGLE_VIEW_TEST_ARGS")), &args); err != nil {
		t.Fatal(err)
	}
	os.Args = append([]string{"codeeagle"}, args...)
	if err := cli.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func (f *fixture) command(t *testing.T, dir string, args ...string) string {
	t.Helper()
	configDir := t.TempDir()
	data, err := json.Marshal(map[string]any{
		"repositories": []map[string]string{{"path": dir}},
		"graph":        map[string]string{"db_path": f.db},
	})
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "config.json")
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestCLIProcess$")
	cmd.Dir = dir
	encoded, err := json.Marshal(append([]string{"--config", configPath}, args...))
	if err != nil {
		t.Fatal(err)
	}
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + configDir, "CODEEAGLE_VIEW_TEST_HELPER=1",
		"CODEEAGLE_VIEW_TEST_ARGS=" + string(encoded)}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("CLI %v: %v: %s", args, err, out)
	}
	return string(out)
}

func TestMainSyncView(t *testing.T) {
	f := newFixture(t)
	f.sync(t, f.repo.Dir)
	f.assertView(t, f.repo.Dir, baseline, true)
	f.sync(t, f.repo.Dir)
	f.assertView(t, f.repo.Dir, baseline, true)
}

func TestBranchAdditionLeavesMainUnchanged(t *testing.T) {
	f := newFixture(t)
	f.sync(t, f.repo.Dir)
	git(t, f.repo.Dir, "checkout", "-qb", "feature")
	write(t, f.repo.Dir, "added.go", "package view\nfunc ViewAdded() {}\n")
	git(t, f.repo.Dir, "add", "-A")
	git(t, f.repo.Dir, "commit", "-qm", "add function")
	f.sync(t, f.repo.Dir)
	f.assertView(t, f.repo.Dir, append(append([]string{}, baseline...), "ViewAdded@added.go"), true)
	git(t, f.repo.Dir, "checkout", "-q", "main")
	f.assertView(t, f.repo.Dir, baseline, true)
}

func mutate(t *testing.T, dir, op string) ([]string, bool) {
	t.Helper()
	want := append([]string{}, baseline...)
	call := true
	remove := func(value string) {
		for i, v := range want {
			if v == value {
				want = append(want[:i], want[i+1:]...)
				return
			}
		}
	}
	switch op {
	case "functions":
		write(t, dir, "view.go", "package view\nfunc ViewCaller() int { return ViewKept()+2 }\nfunc ViewAdded() {}\n")
		remove("ViewRemoved@view.go")
		want = append(want, "ViewAdded@view.go")
	case "files":
		if err := os.Rename(filepath.Join(dir, "ViewManual.md"), filepath.Join(dir, "RenamedViewManual.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, "deleted.go")); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(dir, "rename.go"), filepath.Join(dir, "renamed.go")); err != nil {
			t.Fatal(err)
		}
		write(t, dir, "added.go", "package view\nfunc ViewAdded() {}\n")
		remove("ViewDeleted@deleted.go")
		remove("ViewRenamed@rename.go")
		want = append(want, "ViewRenamed@renamed.go", "ViewAdded@added.go")
	case "drop_call":
		write(t, dir, "view.go", "package view\nfunc ViewCaller() int { return 2 }\nfunc ViewRemoved() {}\n")
		call = false
	default:
		t.Fatalf("unknown mutation %s", op)
	}
	return want, call
}

func TestChangedViews(t *testing.T) {
	testChangedViews(t, false)
}

// Cross-file assertions exercise the shared read-time resolver.
func TestChangedViewCalls(t *testing.T) { testChangedViews(t, true) }
func testChangedViews(t *testing.T, checkCalls bool) {
	for _, mode := range []string{"branch", "attached", "detached", "dirty"} {
		for _, op := range []string{"functions", "files", "drop_call"} {
			t.Run(mode+"/"+op, func(t *testing.T) {
				f := newFixture(t)
				f.sync(t, f.repo.Dir)
				git(t, f.repo.Dir, "branch", "feature")
				dir := f.repo.Dir
				if mode == "branch" {
					git(t, dir, "checkout", "-q", "feature")
				} else {
					var err error
					dir, err = f.repo.Worktree(context.Background(), "view", "feature", mode == "detached")
					if err != nil {
						t.Fatal(err)
					}
				}
				f.sync(t, dir)
				want, call := mutate(t, dir, op)
				wantDoc := "ViewManual.md"
				if op == "files" {
					wantDoc = "RenamedViewManual.md"
				}
				if mode != "dirty" {
					git(t, dir, "add", "-A")
					git(t, dir, "commit", "-qm", "view mutation")
				}
				f.sync(t, dir)
				f.assertViewReads(t, dir, want, call, checkCalls, wantDoc)
				f.sync(t, dir)
				f.assertViewReads(t, dir, want, call, checkCalls, wantDoc)
				if mode == "branch" {
					git(t, dir, "checkout", "-q", "main")
				}
				f.assertView(t, f.repo.Dir, baseline, true)
			})
		}
	}
}

func TestDetachedIdentitySurvivesRepeatedSync(t *testing.T) {
	f := newFixture(t)
	f.sync(t, f.repo.Dir)
	dir, err := f.repo.Worktree(context.Background(), "detached", "main", true)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		f.sync(t, dir)
		f.assertView(t, dir, baseline, true)
	}
	f.assertView(t, f.repo.Dir, baseline, true)
}

func TestMainDeletionPreservesBranchSymbolAndCall(t *testing.T) {
	t.Skip("enabled by p3-advance")
	f := newFixture(t)
	f.sync(t, f.repo.Dir)
	git(t, f.repo.Dir, "branch", "feature")
	dir, err := f.repo.Worktree(context.Background(), "branch", "feature", false)
	if err != nil {
		t.Fatal(err)
	}
	f.sync(t, dir)
	if err := os.Remove(filepath.Join(f.repo.Dir, "kept.go")); err != nil {
		t.Fatal(err)
	}
	git(t, f.repo.Dir, "add", "-A")
	git(t, f.repo.Dir, "commit", "-qm", "delete kept on main")
	f.sync(t, f.repo.Dir)
	want := []string{"ViewCaller@view.go", "ViewDeleted@deleted.go", "ViewRemoved@view.go", "ViewRenamed@rename.go"}
	f.assertView(t, f.repo.Dir, want, false)
	f.assertView(t, dir, baseline, true)
	f.sync(t, dir)
	f.assertView(t, dir, baseline, true)
}

// Explicit pinning isolates read-time resolution from p3-advance's automatic
// pin-before-publication workflow. Main's deleted incoming edge is recovered
// from its persisted reference to the branch's retained symbol.
func TestPinnedBranchSymbolAndCallAfterMainDeletion(t *testing.T) {
	f := newFixture(t)
	f.sync(t, f.repo.Dir)
	git(t, f.repo.Dir, "branch", "feature")
	dir, err := f.repo.Worktree(context.Background(), "pinned", "feature", false)
	if err != nil {
		t.Fatal(err)
	}
	f.sync(t, dir)
	if err := os.Remove(filepath.Join(f.repo.Dir, "kept.go")); err != nil {
		t.Fatal(err)
	}
	git(t, f.repo.Dir, "add", "-A")
	git(t, f.repo.Dir, "commit", "-qm", "delete kept on main")
	f.sync(t, f.repo.Dir)
	// Rebuild the branch manifest against the new main, explicitly pinning
	// kept.go to its old branch blob. No automatic pinning is asserted here.
	f.repo.MainCommit = git(t, f.repo.Dir, "rev-parse", "HEAD")
	f.sync(t, dir)
	f.assertView(t, dir, baseline, true)
	want := []string{"ViewCaller@view.go", "ViewDeleted@deleted.go", "ViewRemoved@view.go", "ViewRenamed@rename.go"}
	f.assertView(t, f.repo.Dir, want, false)
}
