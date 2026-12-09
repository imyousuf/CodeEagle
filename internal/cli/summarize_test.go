package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon/summaries"
	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/internal/embedding"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/internal/vectorstore"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestPackageCardIncludesBlobsAndLeavesEmbeddingTextUntouched(t *testing.T) {
	root := t.TempDir()
	os.Mkdir(filepath.Join(root, "p"), 0755)
	os.WriteFile(filepath.Join(root, "p", "README.md"), []byte("# P\n\nPurpose of P.\n\nMore detail."), 0644)
	cfg := &config.Config{ConfigDir: root}
	s, err := embedded.NewBranchStore(filepath.Join(root, "graph"), "default", []string{"default"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	pkg := &graph.Node{ID: "pkg", Name: "p", Package: "p", Type: graph.NodePackage, FilePath: "p/p.go", DocComment: "Package p."}
	nodes := []*graph.Node{pkg, {ID: "file", Type: graph.NodeFile, FilePath: "p/p.go", Properties: map[string]string{"content_hash": "one"}}, {ID: "f", Name: "Run", Type: graph.NodeFunction, FilePath: "p/p.go", Package: "p", Signature: "func Run()", Exported: true}}
	for _, n := range nodes {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	before := vectorstore.EmbeddableText(pkg)
	if err := publishPackageCards(ctx, cfg, s, []string{root}, nil, false, ""); err != nil {
		t.Fatal(err)
	}
	current, err := s.GetNode(ctx, "pkg")
	if err != nil {
		t.Fatal(err)
	}
	var card indexer.PackageCard
	if err := json.Unmarshal([]byte(current.Properties["package_card"]), &card); err != nil {
		t.Fatal(err)
	}
	if card.README != "Purpose of P." || len(card.Signatures) != 1 || current.Properties["body_digest"] == "sha256:4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945" {
		t.Fatalf("card incomplete: %+v", current)
	}
	if vectorstore.EmbeddableText(current) != before {
		t.Fatal("card changed embedding text")
	}
	old, _ := savedPackages(ctx, s)
	if err := s.AddNode(ctx, pkg); err != nil {
		t.Fatal(err)
	} // parser overwrites package properties
	if err := publishPackageCards(ctx, cfg, s, []string{root}, old, false, ""); err != nil {
		t.Fatal(err)
	}
	current, _ = s.GetNode(ctx, "pkg")
	if current.Properties["stale_since"] != old["pkg"].Properties["stale_since"] {
		t.Fatal("parser replacement reset stale age")
	}
}

func TestBranchWorktreeCardsNeverWriteFallbackNodes(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	ctx := context.Background()
	root := t.TempDir()
	repo, err := synthrepo.Generate(ctx, filepath.Join(root, "fixture"), synthrepo.Options{Seed: 42, Files: 60, Packages: 3, Branches: 2, Worktrees: 2, DiffSizes: []int{5}})
	if err != nil {
		t.Fatal(err)
	}
	embedding.RegisterProvider("summary-branch-offline", func(embedding.Config) (embedding.Provider, error) { return postingsEmbedder{}, nil })
	docs.RegisterProvider("summary-branch-offline", func(docs.Config) (docs.Provider, error) { return nil, nil })
	cfg := &config.Config{ConfigDir: filepath.Join(root, "index"), Repositories: []config.RepositoryConfig{{Path: repo.Dir}}}
	cfg.Graph.DBPath = filepath.Join(cfg.ConfigDir, "graph.db")
	cfg.Agents.EmbeddingProvider = "summary-branch-offline"
	cfg.Docs.Provider = "summary-branch-offline"
	cfg.Agents.AutoSummarize = true
	off := false
	cfg.Relations.Enabled = &off
	cfg.Watch.Exclude = []string{".git", "**/.git/**"}
	quiet := func(string, ...any) {}
	if err := RunSync(ctx, cfg, repoPaths(cfg), false, false, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	main, err := embedded.NewBranchStore(cfg.Graph.DBPath, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	packages, _ := main.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodePackage})
	for _, n := range packages {
		n.Properties["summary_text"] = "Main summary"
		if err := main.UpdateNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := main.Generation(ctx)
	nodes, _ := main.QueryNodes(ctx, graph.NodeFilter{})
	dump, _ := json.Marshal(nodes)
	main.Close()
	branchCfg := *cfg
	branchCfg.Repositories = []config.RepositoryConfig{{Path: repo.Worktrees[1]}}
	if err := RunSync(ctx, &branchCfg, repoPaths(&branchCfg), false, false, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	branch, err := embedded.NewBranchStore(cfg.Graph.DBPath, repo.Branches[1], []string{repo.Branches[1], "main"})
	if err != nil {
		t.Fatal(err)
	}
	defer branch.Close()
	main = branch.View("main", []string{"main"})
	after, _ := main.Generation(ctx)
	nodes, _ = main.QueryNodes(ctx, graph.NodeFilter{})
	current, _ := json.Marshal(nodes)
	if before != after || string(dump) != string(current) {
		t.Fatal("branch sync mutated main")
	}
	own, _ := branch.View(repo.Branches[1], []string{repo.Branches[1]}).QueryNodes(ctx, graph.NodeFilter{Type: graph.NodePackage})
	for _, n := range own {
		if n.Properties["summary_text"] != "" || n.Properties["approximate"] != "" {
			t.Fatalf("branch stored view/LLM facts: %+v", n)
		}
	}
	symbols, _ := branch.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeFunction, Language: "go"})
	if len(symbols) == 0 {
		t.Fatal("missing Go symbols")
	}
	raw, _ := json.Marshal(map[string]any{"Results": []any{map[string]any{"Node": symbols[0], "Score": .75}}})
	var result struct{ Results []struct{ Node *graph.Node } }
	if err := branch.Snapshot(ctx, func(ctx context.Context) error {
		stamped, _ := stampPackageResults(ctx, branch, raw, "rag", "main", true)
		return json.Unmarshal(stamped, &result)
	}); err != nil {
		t.Fatal(err)
	}
	if result.Results[0].Node.Properties["approximate"] != "true" {
		t.Fatal("main summary was not marked approximate at read time")
	}
}

type boundedCardStore struct {
	graph.Store
	scope         string
	queries       int
	forbidPackage bool
}

func TestCardCacheTracksPrivateEditsReadmesAndDeletes(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "p"), 0755); err != nil {
		t.Fatal(err)
	}
	readme := filepath.Join(root, "p", "README.md")
	if err := os.WriteFile(readme, []byte("# P\n\nOriginal purpose."), 0644); err != nil {
		t.Fatal(err)
	}
	s, err := embedded.NewBranchStore(filepath.Join(root, "graph"), "default", []string{"default"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.WithValue(context.Background(), summaryPrimaryKey{}, true)
	cfg := &config.Config{ConfigDir: root}
	nodes := func(path, name, hash string) []*graph.Node {
		return []*graph.Node{
			{ID: "pkg-" + path, Type: graph.NodePackage, Package: "p", Name: "p", FilePath: path, Language: "go"},
			{ID: "fn-" + path, Type: graph.NodeFunction, Package: "p", Name: name, FilePath: path, Language: "go", Signature: "func " + name + "()", Exported: true},
			{ID: graph.NewNodeID(string(graph.NodeFile), path, path), Type: graph.NodeFile, FilePath: path, Language: "go", Properties: map[string]string{"content_hash": hash}},
		}
	}
	for _, path := range []string{"p/a.go", "p/b.go"} {
		if err := os.WriteFile(filepath.Join(root, path), []byte("package p"), 0644); err != nil {
			t.Fatal(err)
		}
		for _, n := range nodes(path, filepath.Base(path), "one") {
			if err := s.AddNode(ctx, n); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := publishPackageCards(ctx, cfg, s, []string{root}, nil, false, ""); err != nil {
		t.Fatal(err)
	}
	owner := func() *graph.Node {
		n, e := s.GetNode(ctx, "pkg-p/a.go")
		if e != nil {
			t.Fatal(e)
		}
		return n
	}
	before := owner()
	strict := &boundedCardStore{Store: s, scope: "default", forbidPackage: true}
	changes := summaries.Capture(strict, []string{root})
	if err := changes.ReplaceFile(ctx, "p/a.go", nodes("p/a.go", "a.go", "two"), nil); err != nil {
		t.Fatal(err)
	}
	publish := func() {
		paths, e := changes.CardPaths(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if e := publishPackageCards(ctx, cfg, strict, []string{root}, changes.Old, false, "", paths, changes.ImporterPaths(), changes.StablePaths()); e != nil {
			t.Fatal(e)
		}
	}
	publish()
	after := owner()
	if after.Properties["surface_digest"] != before.Properties["surface_digest"] || after.Properties["body_digest"] == before.Properties["body_digest"] {
		t.Fatal("private edit did not preserve surface/update body")
	}
	strict.forbidPackage = false
	changes.Reset()
	if err := os.WriteFile(readme, []byte("# P\n\nNew purpose."), 0644); err != nil {
		t.Fatal(err)
	}
	if err := changes.ReplaceFile(ctx, "p/README.md", []*graph.Node{{ID: "readme", Type: graph.NodeFile, FilePath: "p/README.md"}}, nil); err != nil {
		t.Fatal(err)
	}
	publish()
	var card indexer.PackageCard
	if err := json.Unmarshal([]byte(owner().Properties["package_card"]), &card); err != nil {
		t.Fatal(err)
	}
	if card.README != "New purpose." {
		t.Fatalf("README cache stale: %+v", card)
	}
	changes.Reset()
	if err := os.WriteFile(readme, []byte("# P\n\nUpdated purpose."), 0644); err != nil {
		t.Fatal(err)
	}
	// Same parse facts, different prose: publicFacts alone cannot prove reuse.
	if err := changes.ReplaceFile(ctx, "p/README.md", []*graph.Node{{ID: "readme", Type: graph.NodeFile, FilePath: "p/README.md"}}, nil); err != nil {
		t.Fatal(err)
	}
	publish()
	if err := json.Unmarshal([]byte(owner().Properties["package_card"]), &card); err != nil {
		t.Fatal(err)
	}
	if card.README != "Updated purpose." {
		t.Fatalf("unchanged parse facts hid README edit: %+v", card)
	}
	changes.Reset()
	if err := changes.DeleteByFile(ctx, "p/b.go"); err != nil {
		t.Fatal(err)
	}
	publish()
	card = indexer.PackageCard{}
	if err := json.Unmarshal([]byte(owner().Properties["package_card"]), &card); err != nil {
		t.Fatal(err)
	}
	if len(card.Signatures) != 1 {
		t.Fatalf("deleted signature remains: %+v", card.Signatures)
	}
}

func TestIncrementalCardsUseOnlyFileAndPackageQueries(t *testing.T) {
	ctx := context.Background()
	s, err := embedded.NewBranchStore(filepath.Join(t.TempDir(), "graph"), "default", []string{"default"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	n := &graph.Node{ID: "p", Type: graph.NodePackage, Package: "p", Name: "p", FilePath: "p/p.go", Language: "go"}
	fn := &graph.Node{ID: "f", Type: graph.NodeFunction, Package: "p", Name: "Run", FilePath: "p/p.go", Language: "go", Signature: "func Run()", Exported: true}
	for _, v := range []*graph.Node{n, fn, {ID: "file", Type: graph.NodeFile, FilePath: "p/p.go", Language: "go", Properties: map[string]string{"content_hash": "one"}}} {
		if err := s.AddNode(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{ConfigDir: t.TempDir()}
	if err := publishPackageCards(ctx, cfg, s, nil, nil, false, ""); err != nil {
		t.Fatal(err)
	}
	before, _ := s.GetNode(ctx, "p")
	for j := 0; j < 100; j++ {
		if err := s.AddNode(ctx, &graph.Node{ID: fmt.Sprint("other-", j), Type: graph.NodePackage, Package: fmt.Sprint("other", j), FilePath: fmt.Sprintf("other%d/file.go", j)}); err != nil {
			t.Fatal(err)
		}
	}
	strict := &boundedCardStore{Store: s, scope: "default"}
	capture := summaries.Capture(strict, nil)
	fn.Signature = "func Run(value int)"
	if err := capture.ReplaceFile(ctx, "p/p.go", []*graph.Node{n, fn, {ID: "file", Type: graph.NodeFile, FilePath: "p/p.go", Language: "go", Properties: map[string]string{"content_hash": "two"}}}, nil); err != nil {
		t.Fatal(err)
	}
	paths, e := capture.CardPaths(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if err := publishPackageCards(ctx, cfg, strict, nil, capture.Old, false, "", paths, capture.ImporterPaths()); err != nil {
		t.Fatal(err)
	}
	after, _ := s.GetNode(ctx, "p")
	if after.Properties["surface_digest"] == before.Properties["surface_digest"] || after.Properties["body_digest"] == before.Properties["body_digest"] {
		t.Fatal("card did not follow changed parse output")
	}
	if strict.queries > 12 {
		t.Fatalf("unbounded incremental queries: %d", strict.queries)
	}
}

func (s *boundedCardStore) WriteBranch() string { return s.scope }
func (s *boundedCardStore) ReplaceFile(ctx context.Context, path string, ns []*graph.Node, es []*graph.Edge) error {
	return s.Store.(interface {
		ReplaceFile(context.Context, string, []*graph.Node, []*graph.Edge) error
	}).ReplaceFile(ctx, path, ns, es)
}

func BenchmarkSummaryPhaseTimings(b *testing.B) {
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git unavailable")
	}
	b.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	b.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	b.Setenv("CODEEAGLE_TIMINGS_JSON", "1")
	embedding.RegisterProvider("summary-timing-offline", func(embedding.Config) (embedding.Provider, error) { return postingsEmbedder{}, nil })
	docs.RegisterProvider("summary-timing-offline", func(docs.Config) (docs.Provider, error) { return nil, nil })
	root := b.TempDir()
	repo, err := synthrepo.Generate(context.Background(), filepath.Join(root, "fixture"), synthrepo.Options{Seed: 42, Files: 256, Packages: 6, History: 3})
	if err != nil {
		b.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: root, Repositories: []config.RepositoryConfig{{Path: repo.Dir}}}
	cfg.Agents.EmbeddingProvider = "summary-timing-offline"
	cfg.Agents.EmbeddingModel = "bow32-v1"
	cfg.Docs.Provider = "summary-timing-offline"
	off := false
	cfg.Relations.Enabled = &off
	cfg.Watch.Exclude = []string{".git", "**/.git/**"}
	quiet := func(string, ...any) {}
	if err := RunSync(context.Background(), cfg, repoPaths(cfg), false, false, quiet, quiet); err != nil {
		b.Fatal(err)
	}
	for _, count := range []int{1, 20, 200} {
		for _, path := range repo.Sources[:count] {
			f, e := os.OpenFile(filepath.Join(repo.Dir, path), os.O_APPEND|os.O_WRONLY, 0)
			if e != nil {
				b.Fatal(e)
			}
			comment := "//"
			if filepath.Ext(path) == ".py" {
				comment = "#"
			}
			fmt.Fprintf(f, "\n%s timing edit %d\n", comment, count)
			f.Close()
		}
		b.Logf("changed paths %d", count)
		if err := RunSync(context.Background(), cfg, repoPaths(cfg), false, false, quiet, quiet); err != nil {
			b.Fatal(err)
		}
	}
}
func (s *boundedCardStore) QueryNodes(ctx context.Context, f graph.NodeFilter) ([]*graph.Node, error) {
	s.queries++
	if s.forbidPackage && f.Package != "" {
		return nil, fmt.Errorf("private edit expanded entire package: %+v", f)
	}
	if f.FilePath == "" && f.Package == "" {
		return nil, fmt.Errorf("unscoped card query: %+v", f)
	}
	return s.Store.QueryNodes(ctx, f)
}

func TestSearchSummaryMetadataUsesRequestSnapshotAfterRanking(t *testing.T) {
	s, err := embedded.NewBranchStore(filepath.Join(t.TempDir(), "graph"), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	pkg := &graph.Node{ID: "p", Type: graph.NodePackage, Package: "p", FilePath: "p/p.go", Properties: map[string]string{"package_card": "{}", "summary_text": "old explanation", "summary_version": "1", "stale": "true"}}
	function := &graph.Node{ID: "f", Type: graph.NodeFunction, Package: "p", FilePath: "p/p.go", Name: "Run"}
	if err := s.AddNode(ctx, pkg); err != nil {
		t.Fatal(err)
	}
	if err := s.AddNode(ctx, function); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"Results": []any{map[string]any{"Node": function, "Score": .75}}})
	raw, _ := json.Marshal(map[string]any{"Out": string(body)})
	if err := s.Snapshot(ctx, func(snapshot context.Context) error {
		pkg.Properties["stale"] = "false"
		pkg.Properties["summary_text"] = "new explanation"
		if err := s.UpdateNode(ctx, pkg); err != nil {
			return err
		}
		enriched, hits := stampPackageResults(snapshot, s, raw, "rag", "main", false)
		var command struct{ Out string }
		if err := json.Unmarshal(enriched, &command); err != nil {
			return err
		}
		var results struct {
			Results []struct {
				Node  *graph.Node
				Score float64
			}
		}
		if err := json.Unmarshal([]byte(command.Out), &results); err != nil {
			return err
		}
		got := results.Results[0]
		if got.Score != .75 || got.Node.Properties["stale"] != "true" || got.Node.Properties["summary_text"] != "old explanation" || hits["p"] != 1 {
			t.Fatalf("snapshot/ranking changed: %+v hits %v", got, hits)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSummarizeUsesOwnerAndStampsAfterPublication(t *testing.T) {
	cfg, model := modelsEnv(t)
	cfg.Agents.AutoLink = false
	quiet := func(string, ...any) {}
	if err := RunSync(context.Background(), cfg, repoPaths(cfg), false, false, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	owner, err := openDaemonOwner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.serve(context.Background()); err != nil {
		t.Fatal(err)
	}
	client, err := daemon.Discover(cfg.ResolveDBPath(""))
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(packageSummaryRequest{Force: true})
	before, _ := owner.graph.Generation(context.Background())
	reply, err := client.Call(context.Background(), daemon.Request{Operation: "summarize", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	after, _ := owner.graph.Generation(context.Background())
	if model.chats.Load() == 0 || after <= before || reply.Generation != after {
		t.Fatalf("summary publication not stamped: before %d after %d reply %d calls %d", before, after, reply.Generation, model.chats.Load())
	}
	// The actual CLI must discover the owner rather than try opening Badger.
	runKitCmd(t, newSummarizeCmd(), "--force")
}
