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
	"time"

	"github.com/imyousuf/CodeEagle/internal/cli"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/parser/manifest"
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

func (f *fixture) sync(t *testing.T, dir string, allowErrors ...bool) indexer.IndexStats {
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
	registry.Register(manifest.NewParser())
	nonGit := map[string]bool{}
	if !indexer.IsGitRepo(dir) {
		nonGit[dir] = true
	}
	idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: s, LayerStore: s, ParserRegistry: registry, RepoRoots: []string{dir}, NonGitRoots: nonGit, Logger: func(string, ...any) {}})
	ctx := context.Background()
	if err := indexer.SyncFiles(ctx, idx, []string{dir}, f.state, false, branch); err != nil {
		t.Fatal(err)
	}
	if stats := idx.Stats(); len(stats.Errors) > 0 && (len(allowErrors) == 0 || !allowErrors[0]) {
		t.Fatalf("parse errors: %v", stats.Errors)
	}
	return idx.Stats()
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
	// A checkout may need to acquire its dirty layer for a new parent. Let
	// the public command do that before holding this fixture's read handle.
	out := f.command(t, dir, "find", "ViewManual")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], " doc "+wantDoc) {
		t.Errorf("find output: %q", out)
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
	// Exercise the structured symbol API for both live and removed names.
	names := map[string]bool{"ViewCaller": true, "ViewKept": true, "ViewRemoved": true, "ViewDeleted": true, "ViewRenamed": true, "ViewAdded": true, "ViewBranchOnly": true}
	for _, expected := range want {
		name, _, _ := strings.Cut(expected, "@")
		names[name] = true
	}
	var symbols []*graph.Node
	for name := range names {
		found, err := search.Symbols(ctx, s, search.SymbolRequest{Method: "find_symbol", Name: name, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		for _, hit := range found.Results {
			symbols = append(symbols, &graph.Node{Type: hit.Type, Name: hit.Name, FilePath: hit.FilePath})
		}
	}
	check("find_symbol", symbols)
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
	// Exercise find's document retrieval path separately from symbols.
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
	for _, method := range []string{"refs", "callers"} {
		wantReference := call
		if method == "refs" {
			kept := false
			for _, name := range want {
				kept = kept || strings.HasPrefix(name, "ViewKept@")
			}
			// Deleting kept.go leaves the call's text in view.go. refs must
			// retain that unresolved evidence; callers must have no edge.
			wantReference = call || !kept
		}
		result, err := search.Symbols(ctx, s, search.SymbolRequest{Method: method, Name: "ViewKept", Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]bool{}
		for _, hit := range result.Results {
			if hit.Type == graph.NodeFunction && strings.HasPrefix(hit.Name, "View") {
				found[hit.ID] = true
				if !call && hit.Resolved {
					t.Errorf("%s resolved a call to a missing target", method)
				}
			}
		}
		if (wantReference && (len(found) != 1 || !found[caller.ID])) || (!wantReference && len(found) != 0) {
			t.Errorf("%s: unexpected callers %v (call=%t)", method, found, call)
		}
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
	return f.commandRoots(t, dir, []string{dir}, args...)
}
func (f *fixture) commandRoots(t *testing.T, dir string, roots []string, args ...string) string {
	t.Helper()
	configDir := t.TempDir()
	repositories := []map[string]string{}
	for _, root := range roots {
		repositories = append(repositories, map[string]string{"path": root})
	}
	data, err := json.Marshal(map[string]any{
		"repositories": repositories,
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

func TestMixedRepositoryViews(t *testing.T) {
	f := newFixture(t)
	docs := t.TempDir()
	write(t, docs, "SharedMixedManual.md", "# SharedMixedManual\n\nShared documentation.\n")
	roots := []string{f.repo.Dir, docs}
	f.commandRoots(t, f.repo.Dir, roots, "sync")
	git(t, f.repo.Dir, "checkout", "-qb", "feature")
	write(t, f.repo.Dir, "mixed.go", "package view\nfunc ViewMixedBranch(){}\n")
	git(t, f.repo.Dir, "add", "-A")
	git(t, f.repo.Dir, "commit", "-qm", "mixed branch")
	f.commandRoots(t, f.repo.Dir, roots, "sync")
	for _, name := range []string{"ViewMixedBranch", "ViewKept", "SharedMixedManual"} {
		out := f.commandRoots(t, f.repo.Dir, roots, "query", "--name", name)
		if !strings.Contains(out, name) {
			t.Fatalf("missing %s: %s", name, out)
		}
		if name == "ViewMixedBranch" && !strings.Contains(out, filepath.Base(f.repo.Dir)+"/mixed.go") {
			t.Fatalf("mixed config changed documented prefix: %s", out)
		}
	}
	write(t, docs, "SharedMixedManual.md", "# UpdatedMixedManual\n\nUpdated shared documentation.\n")
	f.commandRoots(t, f.repo.Dir, roots, "sync")
	for _, branch := range []string{"main", "feature"} {
		out := f.commandRoots(t, f.repo.Dir, roots, "--branch", branch, "query", "--name", "UpdatedMixedManual")
		if !strings.Contains(out, "UpdatedMixedManual") {
			t.Fatalf("%s missed shared edit: %s", branch, out)
		}
	}
}

func TestSharedDatabaseMigratesMissingRepositoryOnRead(t *testing.T) {
	a, b := newFixture(t), newFixture(t)
	b.db = a.db
	// Establish proven main inventories, while the feature scope still has
	// the old materialized representation from both configurations.
	a.sync(t, a.repo.Dir)
	b.sync(t, b.repo.Dir)
	for _, entry := range []struct {
		f    *fixture
		name string
	}{{a, "LegacyOnlyA"}, {b, "LegacyOnlyB"}} {
		git(t, entry.f.repo.Dir, "checkout", "-qb", "feature")
		write(t, entry.f.repo.Dir, entry.name+".go", "package view\nfunc "+entry.name+"(){}\n")
		git(t, entry.f.repo.Dir, "add", "-A")
		git(t, entry.f.repo.Dir, "commit", "-qm", "legacy branch")
	}
	s, err := embedded.NewBranchStore(a.db, "feature", []string{"feature", "main"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"LegacyOnlyA", "LegacyOnlyB"} {
		if err := s.AddNode(context.Background(), &graph.Node{ID: name, Name: name, Type: graph.NodeFunction, FilePath: name + ".go"}); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	a.command(t, a.repo.Dir, "sync")
	pending := a.command(t, a.repo.Dir, "status")
	if !strings.Contains(pending, "LegacyOnlyB.go") {
		t.Fatalf("missing pending B hint: %s", pending)
	}
	out := b.command(t, b.repo.Dir, "query", "--name", "LegacyOnlyB")
	if !strings.Contains(out, "LegacyOnlyB") {
		t.Fatalf("B read main fallback: %s", out)
	}
	pending = b.command(t, b.repo.Dir, "status")
	if strings.Contains(pending, "unresolved legacy path LegacyOnlyB.go") {
		t.Fatalf("B hint not resolved: %s", pending)
	}
}

func TestRepositoryPrefixChangeRebuildsView(t *testing.T) {
	a, b := newFixture(t), newFixture(t)
	b.db = a.db
	newRoot := filepath.Join(b.repo.Root, "other")
	if err := os.Rename(b.repo.Dir, newRoot); err != nil {
		t.Fatal(err)
	}
	b.repo.Dir = newRoot
	a.commandRoots(t, a.repo.Dir, []string{a.repo.Dir, b.repo.Dir}, "sync")
	out := a.command(t, a.repo.Dir, "query", "--name", "ViewKept")
	if !strings.Contains(out, "ViewKept") {
		t.Fatalf("missing rebuilt symbol: %s", out)
	}
	status := a.command(t, a.repo.Dir, "status")
	if !strings.Contains(status, "rebuilt for graph-path prefix") {
		t.Fatalf("prefix change not reported: %s", status)
	}
}

func TestMainSyncView(t *testing.T) {
	f := newFixture(t)
	f.sync(t, f.repo.Dir)
	f.assertView(t, f.repo.Dir, baseline, true)
	f.sync(t, f.repo.Dir)
	f.assertView(t, f.repo.Dir, baseline, true)
}

func TestFirstSeenParseFailureMasksMainAndRetries(t *testing.T) {
	f := newFixture(t)
	f.sync(t, f.repo.Dir)
	git(t, f.repo.Dir, "branch", "feature")
	dir, err := f.repo.Worktree(context.Background(), "invalid", "feature", false)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, "view.go", "package view\nfunc (")
	stats := f.sync(t, dir, true)
	if len(stats.Errors) != 1 {
		t.Fatalf("file errors: %v", stats.Errors)
	}
	want := []string{"ViewDeleted@deleted.go", "ViewKept@kept.go", "ViewRenamed@rename.go"}
	f.assertViewReads(t, dir, want, false, false)
	f.assertView(t, f.repo.Dir, baseline, true)
	write(t, dir, "view.go", "package view\nfunc ViewCaller() int {return ViewKept()}\nfunc ViewRemoved(){}\n")
	f.sync(t, dir)
	f.assertView(t, dir, baseline, true)
}

func TestBranchQueryBuildsLayerWithoutCheckout(t *testing.T) {
	f := newFixture(t)
	f.sync(t, f.repo.Dir)
	git(t, f.repo.Dir, "checkout", "-qb", "feature")
	write(t, f.repo.Dir, "branch_added.go", "package view\nfunc ViewBranchOnly(){}\n")
	git(t, f.repo.Dir, "add", "-A")
	git(t, f.repo.Dir, "commit", "-qm", "branch addition")
	git(t, f.repo.Dir, "checkout", "-q", "main")
	out := f.command(t, f.repo.Dir, "--branch", "feature", "query", "--name", "ViewBranchOnly")
	if !strings.Contains(out, "ViewBranchOnly") {
		t.Fatalf("lazy branch query: %s", out)
	}
	if head := git(t, f.repo.Dir, "branch", "--show-current"); head != "main" {
		t.Fatalf("query switched checkout: %s", head)
	}
	f.assertView(t, f.repo.Dir, baseline, true)
}

func TestBranchFindBuildsLayerWithoutCheckout(t *testing.T) {
	f := newFixture(t)
	f.sync(t, f.repo.Dir)
	git(t, f.repo.Dir, "checkout", "-qb", "feature")
	write(t, f.repo.Dir, "BranchOnlyManual.md", "# BranchOnlyManual\n\nA branch-only manual about branchonlyquartz.\n")
	git(t, f.repo.Dir, "add", "-A")
	git(t, f.repo.Dir, "commit", "-qm", "branch manual")
	git(t, f.repo.Dir, "checkout", "-q", "main")
	out := f.command(t, f.repo.Dir, "--branch", "feature", "find", "BranchOnlyManual")
	if !strings.Contains(out, "BranchOnlyManual.md") {
		t.Fatalf("lazy branch find: %s", out)
	}
	if head := git(t, f.repo.Dir, "branch", "--show-current"); head != "main" {
		t.Fatalf("find switched checkout: %s", head)
	}
	main := f.command(t, f.repo.Dir, "find", "BranchOnlyManual")
	if strings.Contains(main, "BranchOnlyManual.md") {
		t.Fatalf("branch manual leaked into main: %s", main)
	}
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

func TestCrossPackageCallersAcrossViews(t *testing.T) {
	for _, mode := range []string{"branch", "attached", "detached", "dirty"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			for _, dir := range []string{"relapi", "relclient"} {
				if err := os.MkdirAll(filepath.Join(f.repo.Dir, dir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			write(t, f.repo.Dir, "relapi/api.go", "package relapi\nfunc Target() {}\n")
			write(t, f.repo.Dir, "relclient/caller.go", "package client\nimport \"example.com/synth/relapi\"\nfunc RelCaller(){\n relapi.Target()\n}\n")
			git(t, f.repo.Dir, "add", "-A")
			git(t, f.repo.Dir, "commit", "-qm", "cross-package fixture")
			f.sync(t, f.repo.Dir)
			git(t, f.repo.Dir, "branch", "feature")
			dir := f.repo.Dir
			if mode == "branch" {
				git(t, dir, "checkout", "-q", "feature")
			} else {
				var err error
				dir, err = f.repo.Worktree(context.Background(), "cross-callers", "feature", mode == "detached")
				if err != nil {
					t.Fatal(err)
				}
			}
			write(t, dir, "relclient/caller.go", "package client\nimport \"example.com/synth/relapi\"\nfunc BranchCaller(){\n relapi.Target()\n relapi.Target()\n}\n")
			if mode != "dirty" {
				git(t, dir, "add", "-A")
				git(t, dir, "commit", "-qm", "add branch cross-package call")
			}
			f.sync(t, dir)
			branch, reads := gitutil.BuildReadBranches([]string{dir})
			identity, err := gitutil.ResolveIdentity(dir)
			if err != nil {
				t.Fatal(err)
			}
			reads = append([]string{identity.DirtyScope()}, reads...)
			s, err := embedded.NewBranchStore(f.db, branch, reads)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			result, err := search.Symbols(context.Background(), s, search.SymbolRequest{Method: "callers", Name: "relapi.Target", Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			resolved := 0
			for _, hit := range result.Results {
				if !hit.Resolved {
					continue
				}
				resolved++
				if hit.Name != "BranchCaller" || !reflect.DeepEqual(hit.Lines, []int{4, 5}) {
					t.Fatalf("%s callers: %+v", mode, result)
				}
			}
			if resolved != 1 {
				t.Fatalf("missing cross-package caller in %s: %+v", mode, result)
			}
			refs, err := search.Symbols(context.Background(), s, search.SymbolRequest{Method: "refs", Name: "relapi.Target", Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			for _, hit := range refs.Results {
				if hit.Line == 1 || hit.Type == graph.NodePackage {
					t.Fatalf("package clause reported as reference: %+v", hit)
				}
			}
		})
	}
}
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

func TestUnchangedWorktreeCallersTiming(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 64; i++ {
		var body strings.Builder
		body.WriteString("package view\n")
		for j := 0; j < 8; j++ {
			fmt.Fprintf(&body, "func Extra%d_%d() int { return ViewKept() }\n", i, j)
		}
		write(t, f.repo.Dir, fmt.Sprintf("extra%d.go", i), body.String())
	}
	git(t, f.repo.Dir, "add", "-A")
	git(t, f.repo.Dir, "commit", "-qm", "large unchanged view")
	f.sync(t, f.repo.Dir)
	// Use the same parser/configuration for main and worktree acquisition;
	// the first CLI invocation may migrate the fixture's smaller registry.
	f.command(t, f.repo.Dir, "find_symbol", "ViewKept")
	branch, reads := gitutil.BuildReadBranches([]string{f.repo.Dir})
	callers := func(view *embedded.BranchStore) time.Duration {
		start := time.Now()
		r, err := search.Symbols(context.Background(), view, search.SymbolRequest{Method: "callers", Name: "ViewKept", Limit: 200})
		if err != nil || len(r.Results) != 200 {
			t.Fatalf("callers: %v %v", r, err)
		}
		return time.Since(start)
	}
	var deltas, warmTimes []time.Duration
	for i := 0; i < 3; i++ {
		dir, err := f.repo.Worktree(context.Background(), fmt.Sprintf("cold%d", i), "main", true)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		f.command(t, dir, "find_symbol", "ViewKept")
		acquisition := time.Since(start)
		s, err := embedded.NewReadOnlyBranchStore(f.db, branch, reads)
		if err != nil {
			t.Fatal(err)
		}
		callers(s)
		warm := callers(s)
		b, rs := gitutil.BuildReadBranches([]string{dir})
		id, err := gitutil.ResolveIdentity(dir)
		if err != nil {
			t.Fatal(err)
		}
		view := s.View(b, append([]string{id.DirtyScope()}, rs...))
		start = time.Now()
		if _, err := search.Symbols(context.Background(), view, search.SymbolRequest{Method: "find_symbol", Name: "ViewKept"}); err != nil {
			t.Fatal(err)
		}
		load := time.Since(start)
		if err := view.Snapshot(context.Background(), func(ctx context.Context) error {
			materialized, err := view.MaterializedReadView(ctx)
			if err == nil && !reflect.DeepEqual(materialized.ReadBranches(), s.ReadBranches()) {
				t.Errorf("unchanged worktree retained overlay scopes: %v vs main %v", materialized.ReadBranches(), s.ReadBranches())
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		cold := callers(view)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		t.Logf("worktree=%d acquisition=%s view_load=%s warm_main=%s post_acquisition_callers=%s", i, acquisition, load, warm, cold)
		deltas = append(deltas, cold-warm)
		warmTimes = append(warmTimes, warm)
	}
	// Independent fresh views, not repeated warm branch calls. Compare medians
	// so a single GC/scheduler pause cannot fail the timing assertion. Allow
	// 10% plus 25ms for timing noise (including race instrumentation).
	sort.Slice(deltas, func(i, j int) bool { return deltas[i] < deltas[j] })
	sort.Slice(warmTimes, func(i, j int) bool { return warmTimes[i] < warmTimes[j] })
	margin := 25*time.Millisecond + warmTimes[1]/10
	if deltas[1] > margin {
		t.Fatalf("median post-acquisition callers overhead %s exceeds margin %s", deltas[1], margin)
	}
}

func TestMainDeletionPreservesBranchSymbolAndCall(t *testing.T) {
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
