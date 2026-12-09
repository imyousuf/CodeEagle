package parsecache_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestSiteIndexPreservesRepeatedPositionsAndReplacement(t *testing.T) {
	ctx := context.Background()
	store, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	result, err := golang.NewParser().ParseFile("p/a.go", []byte("package p\nimport d \"example.org/dep\"\nfunc Caller(p *d.T){p.M(); p.M()}\n"))
	if err != nil {
		t.Fatal(err)
	}
	bindings := parsecache.CallSiteBindings(result.FilePath, result.CallSites)
	references := make([]embedded.FileIndexEntry, len(bindings))
	for i, binding := range bindings {
		references[i] = embedded.FileIndexEntry(binding)
	}
	if err = store.ReplaceFileWithReferences(ctx, result.FilePath, result.Nodes, result.Edges, references); err != nil {
		t.Fatal(err)
	}
	refs, err := store.ReferencesTo(ctx, "M")
	if err != nil || len(refs) != 2 {
		t.Fatalf("site index %+v %v", refs, err)
	}
	if refs[0].Col == refs[1].Col {
		t.Fatal("same-line calls collapsed")
	}
	for _, r := range refs {
		if r.Line != 3 || r.Qual != "p" || r.QualKind != "param" || r.RecvType != "*d.T" || r.ImportPath != "example.org/dep" {
			t.Fatalf("metadata lost: %+v", r)
		}
	}
	for _, n := range result.Nodes {
		if n.Name == "Caller" {
			n.Properties = nil
			if err = store.UpdateNode(ctx, n); err != nil {
				t.Fatal(err)
			}
		}
	}
	refs, err = store.ReferencesTo(ctx, "M")
	if err != nil || len(refs) != 2 {
		t.Fatalf("update lost sites: %+v %v", refs, err)
	}
	if err = store.ReplaceFile(ctx, result.FilePath, nil, nil); err != nil {
		t.Fatal(err)
	}
	refs, err = store.ReferencesTo(ctx, "M")
	if err != nil || len(refs) != 0 {
		t.Fatalf("replacement left sites: %+v %v", refs, err)
	}
}

type countedParser struct {
	lang  parser.Language
	ext   string
	calls int
}

func (p *countedParser) Language() parser.Language { return p.lang }
func (p *countedParser) Extensions() []string      { return []string{p.ext} }
func (p *countedParser) ParseFile(path string, _ []byte) (*parser.ParseResult, error) {
	p.calls++
	return &parser.ParseResult{FilePath: path, Language: p.lang, Nodes: []*graph.Node{{ID: graph.NewNodeID("File", path, path), Type: graph.NodeFile, Name: path, FilePath: path, Language: string(p.lang)}}}, nil
}

func TestClassifiedUpgradeReparsesOnlyGoAtUnchangedHEAD(t *testing.T) {
	ctx := context.Background()
	repo, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 18, History: 1})
	if err != nil {
		t.Fatal(err)
	}
	id, err := gitutil.ResolveIdentity(repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	gp, py := &countedParser{lang: parser.LangGo, ext: ".go"}, &countedParser{lang: parser.LangPython, ext: ".py"}
	registry := parser.NewRegistry()
	registry.Register(gp)
	registry.Register(py)
	// Publish an actual legacy main inventory, using the same file config keys
	// but classified-v1 language identities, before running the new indexer.
	builder := layers.Builder{Cache: store.LayerStorage().Cache(), RepositoryID: id.RepositoryID, Select: func(path string) (parser.Parser, string, string) {
		p, ok := registry.ParserForFile(path)
		if !ok {
			return nil, "", ""
		}
		version := parser.ClassifiedVersion(p.Language())
		if p.Language() == parser.LangGo {
			version = "go/classified-v1"
		}
		return p, version, "cfg"
	}}
	legacy, err := builder.Main(ctx, repo.Dir, "main", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	legacy.ConfigHash = "cfg"
	if gp.calls == 0 || py.calls == 0 {
		t.Fatal("fixture must include both Go and Python")
	}
	wantGo := gp.calls
	if err = indexer.PublishMainAdvance(ctx, store, legacy); err != nil {
		t.Fatal(err)
	}
	gp.calls, py.calls = 0, 0
	idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: store, LayerStore: store, ParserRegistry: registry, RepoRoots: []string{repo.Dir}, LayerConfigHash: "cfg", Logger: func(string, ...any) {}})
	configDir := t.TempDir()
	if err = indexer.SyncFiles(ctx, idx, []string{repo.Dir}, configDir, false, "main"); err != nil {
		t.Fatal(err)
	}
	if gp.calls != wantGo || py.calls != 0 {
		t.Fatalf("upgrade parses: Go=%d want=%d, Python=%d want=0", gp.calls, wantGo, py.calls)
	}
	files, err := layers.NewStore(store.LayerStorage()).MainFiles(ctx, id.RepositoryID, nil)
	if err != nil {
		t.Fatal(err)
	}
	for path, f := range files {
		switch filepath.Ext(path) {
		case ".go":
			if f.ParserVersion != parser.ClassifiedVersion(parser.LangGo) {
				t.Fatalf("Go not upgraded: %+v", f)
			}
		case ".py":
			if f.ParserVersion != parser.ClassifiedVersion(parser.LangPython) {
				t.Fatalf("Python version changed: %+v", f)
			}
		}
	}
	gp.calls, py.calls = 0, 0
	if err = indexer.SyncFiles(ctx, idx, []string{repo.Dir}, configDir, false, "main"); err != nil {
		t.Fatal(err)
	}
	if gp.calls != 0 || py.calls != 0 {
		t.Fatalf("unchanged repeat reparsed files: Go=%d Python=%d", gp.calls, py.calls)
	}
}
