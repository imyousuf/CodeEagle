package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/embedding"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/internal/vectorstore"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type snapshotCountParser struct {
	parser.Parser
	calls int
}

func (p *snapshotCountParser) ParseFile(path string, b []byte) (*parser.ParseResult, error) {
	p.calls++
	return p.Parser.ParseFile(path, b)
}

type snapshotEmbedder struct{}

func (snapshotEmbedder) Name() string      { return "snapshot-test" }
func (snapshotEmbedder) ModelName() string { return "test-v1" }
func (snapshotEmbedder) Dimensions() int   { return 2 }
func (snapshotEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{1, 0.5}
	}
	return out, nil
}
func (snapshotEmbedder) EmbedQuery(context.Context, string) ([]float32, error) {
	return []float32{1, 0.5}, nil
}
func snapshotGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("git %v: %s %v", args, b, e)
	}
}

func TestIndexPullOnlyChangedFilesAndRepairsVectorGap(t *testing.T) {
	ctx := context.Background()
	repo, e := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 12, History: 1})
	if e != nil {
		t.Fatal(e)
	}
	source := &config.Config{ConfigDir: t.TempDir(), Repositories: []config.RepositoryConfig{{Path: repo.Dir}}}
	source.Graph.DBPath = filepath.Join(source.ConfigDir, "graph.db")
	source.Agents.EmbeddingProvider = "snapshot-test"
	source.Agents.EmbeddingModel = "test-v1"
	embedding.RegisterProvider("snapshot-test", func(embedding.Config) (embedding.Provider, error) { return snapshotEmbedder{}, nil })
	id, e := gitutil.ResolveIdentity(repo.Dir)
	if e != nil {
		t.Fatal(e)
	}
	s, e := embedded.NewBranchStore(source.Graph.DBPath, "main", []string{"main"})
	if e != nil {
		t.Fatal(e)
	}
	cp := &snapshotCountParser{Parser: golang.NewParser()}
	registry := parser.NewRegistry()
	registry.Register(cp)
	builder := layers.Builder{Cache: s.LayerStorage().Cache(), RepositoryID: id.RepositoryID, Select: func(path string) (parser.Parser, string, string) {
		p, ok := registry.ParserForFile(path)
		if !ok {
			return nil, "", ""
		}
		return p, parser.ClassifiedVersion(p.Language()), "cfg"
	}}
	main, e := builder.Main(ctx, repo.Dir, "main", "HEAD")
	if e != nil {
		t.Fatal(e)
	}
	main.ConfigHash = "cfg"
	if e = indexer.PublishMainAdvance(ctx, s, main); e != nil {
		t.Fatal(e)
	}
	doc := &graph.Node{ID: "gap-doc", Type: graph.NodeDocument, Name: "gap.md", FilePath: "gap.md", DocComment: "Snapshot vector gap recovery reference"}
	if e = s.AddNode(ctx, doc); e != nil {
		t.Fatal(e)
	}
	v, e := vectorstore.New(s, snapshotEmbedder{}, "main", filepath.Join(source.ConfigDir, "vec.idx"), filepath.Join(source.ConfigDir, "vec.db"))
	if e != nil {
		t.Fatal(e)
	}
	if e = v.Rebuild(ctx); e != nil {
		t.Fatal(e)
	}
	if e = v.Save(); e != nil {
		t.Fatal(e)
	}
	v.Close()
	s.Close()
	// Model a snapshot captured with a vector gap: chunks gone, HNSW still old.
	vp, e := vectorstore.OpenBadger(filepath.Join(source.ConfigDir, "vec.db"), filepath.Join(source.ConfigDir, "vec.idx"), false)
	if e != nil {
		t.Fatal(e)
	}
	if e = vp.DeleteNode(doc.ID); e != nil {
		t.Fatal(e)
	}
	vp.Close()
	store := t.TempDir()
	manifest, e := exportIndex(ctx, source, store, 3)
	if e != nil {
		t.Fatal(e)
	}
	if manifest.Embedding.Model != "test-v1" {
		t.Fatal(manifest)
	}
	clone := filepath.Join(t.TempDir(), "another-clone")
	snapshotGit(t, repo.Dir, "clone", "--no-local", repo.Dir, clone)
	snapshotGit(t, clone, "config", "user.email", "snapshot@example.invalid")
	snapshotGit(t, clone, "config", "user.name", "Snapshot Test")
	snapshotGit(t, clone, "config", "commit.gpgsign", "false")
	if e = os.WriteFile(filepath.Join(clone, "changed.go"), []byte("package added\nfunc Added() {}\n"), 0600); e != nil {
		t.Fatal(e)
	}
	snapshotGit(t, clone, "add", "changed.go")
	snapshotGit(t, clone, "commit", "-qm", "one change")
	dest := *source
	dest.ConfigDir = t.TempDir()
	dest.Graph.DBPath = filepath.Join(dest.ConfigDir, "graph.db")
	dest.Repositories = []config.RepositoryConfig{{Path: clone}}
	cp.calls = 0
	pulled, e := pullIndex(ctx, &dest, store, "", false, func(ctx context.Context, cfg *config.Config) error {
		db, e := embedded.NewBranchStore(cfg.Graph.DBPath, "main", []string{"main"})
		if e != nil {
			return e
		}
		idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: db, LayerStore: db, RepoRoots: []string{clone}, ParserRegistry: registry, LayerConfigHash: "cfg", Logger: func(string, ...any) {}})
		e = indexer.SyncFiles(ctx, idx, []string{clone}, cfg.ConfigDir, false, "main")
		ce := db.Close()
		if e != nil {
			return e
		}
		if ce != nil {
			return ce
		}
		return reconcilePulledVectors(ctx, cfg, "main", func(string, ...any) {})
	})
	if e != nil {
		t.Fatal(e)
	}
	if pulled.Commit != main.HeadCommit || cp.calls != 1 {
		t.Fatalf("snapshot %s, parses %d (want 1)", pulled.Commit, cp.calls)
	}
	db, e := embedded.NewReadOnlyBranchStore(dest.Graph.DBPath, "main", []string{"main"})
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	restored, e := vectorstore.NewReadOnly(db, snapshotEmbedder{}, "main", filepath.Join(dest.ConfigDir, "vec.idx"), filepath.Join(dest.ConfigDir, "vec.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer restored.Close()
	if _, e = restored.Load(); e != nil {
		t.Fatal(e)
	}
	if _, ok := restored.Vector(doc.ID); !ok {
		t.Fatal("sync did not repair vector gap")
	}
	if _, e = pullIndex(ctx, &dest, store, "", false, func(context.Context, *config.Config) error { return nil }); e == nil {
		t.Fatal("existing index overwritten without force")
	}
}
