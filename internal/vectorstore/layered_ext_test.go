package vectorstore_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/vectorstore"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type layerQueryCounter struct {
	*fakeEmbedder
	queries int
}

func (e *layerQueryCounter) EmbedQuery(ctx context.Context, q string) ([]float32, error) {
	e.queries++
	return e.fakeEmbedder.EmbedQuery(ctx, q)
}

func TestLayerVectorsSnapshotCachePrecedenceAndMainIsolation(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	g, err := embedded.NewBranchStore(filepath.Join(root, "graph"), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	old := &graph.Node{ID: "same", Type: graph.NodeFunction, Name: "Run", FilePath: "a.go", DocComment: "old behavior"}
	if err := g.AddNode(ctx, old); err != nil {
		t.Fatal(err)
	}
	emb := &layerQueryCounter{fakeEmbedder: newFakeEmbedder()}
	p := newPaths(t)
	vs, err := vectorstore.New(g, emb, "main", p.idx, p.db)
	if err != nil {
		t.Fatal(err)
	}
	defer vs.Close()
	if err := vs.IndexNode(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := vs.Save(); err != nil {
		t.Fatal(err)
	}
	mainLen := vs.Len()
	mainHash, _ := vs.Vector("same")
	backend := g.LayerStorage()
	manifests := layers.NewStore(backend)
	publish := func(scope, path, blob, text string, expected uint64) {
		t.Helper()
		n := *old
		n.FilePath = path
		n.DocComment = text
		f := layers.File{Blob: blob, ParserVersion: "test/v1", ConfigHash: "cfg"}
		m := layers.Manifest{Metadata: layers.Metadata{Scope: scope, RepositoryID: "repo"}, Files: map[string]layers.File{path: f, "deleted.go": {Deleted: true}}}
		if path != "a.go" {
			m.Files["a.go"] = layers.File{Deleted: true}
		}
		if err := backend.Cache().Put(ctx, layers.CacheKey(m.Metadata, path, f), &parsecache.Entry{FilePath: path, Nodes: []*graph.Node{&n}}); err != nil {
			t.Fatal(err)
		}
		if _, err := manifests.Replace(ctx, m, expected); err != nil {
			t.Fatal(err)
		}
	}
	publish("feature", "a.go", "b1", "branch behavior", 0)
	branch := g.View("feature", []string{"feature", "main"})
	request, report := vectorstore.WithSearchReport(ctx)
	before := emb.embedded()
	hits, err := vs.SearchInView(request, branch, "query", 10)
	if err != nil || len(hits) != 0 {
		t.Fatalf("cold layer %+v %v", hits, err)
	}
	missing, _ := report.Counts()
	if missing != 1 || emb.embedded() != before || emb.queries != 1 {
		t.Fatalf("read did more than query embed: pending %d calls %d", missing, emb.embedded()-before)
	}
	if _, err := vs.FillViewCache(ctx, branch, 0); err != nil {
		t.Fatal(err)
	}
	if vs.Len() != mainLen {
		t.Fatal("layer changed main HNSW")
	}
	if vs.Dirty() {
		t.Fatal("layer dirtied main persistence")
	}
	nowHash, _ := vs.Vector("same")
	if len(mainHash) != len(nowHash) || mainHash[0] != nowHash[0] {
		t.Fatal("main vector overwritten")
	}
	if err := branch.Snapshot(ctx, func(snapshot context.Context) error {
		publish("feature", "renamed.go", "b2", "new committed behavior", 1)
		if _, err := vs.FillViewCache(ctx, branch, 0); err != nil {
			return err
		}
		hits, err := vs.SearchInView(snapshot, branch, "query", 10)
		if err != nil {
			return err
		}
		if len(hits) != 1 || hits[0].Node.FilePath != "a.go" || hits[0].Node.DocComment != "branch behavior" {
			t.Fatalf("mixed old snapshot: %+v", hits)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	hits, err = vs.SearchInView(ctx, branch, "query", 10)
	if err != nil || len(hits) != 1 || hits[0].Node.FilePath != "renamed.go" {
		t.Fatalf("new snapshot %+v %v", hits, err)
	}
	publish("@w/repo/view", "renamed.go", "b3", "dirty behavior", 0)
	dirty := g.View("@w/repo/view", []string{"@w/repo/view", "feature", "main"})
	if _, err := vs.FillViewCache(ctx, dirty, 0); err != nil {
		t.Fatal(err)
	}
	before = emb.embedded()
	queries := emb.queries
	hits, err = vs.SearchInView(ctx, dirty, "query", 10)
	if err != nil || len(hits) != 1 || hits[0].Node.DocComment != "dirty behavior" || emb.embedded() != before || emb.queries != queries+1 {
		t.Fatalf("dirty precedence %+v %v calls %d", hits, err, emb.embedded()-before)
	}
	before = emb.embedded()
	if _, err := vs.FillViewCache(ctx, dirty, 0); err != nil {
		t.Fatal(err)
	}
	if emb.embedded() != before {
		t.Fatal("warm text re-embedded")
	}
	if _, _, err := vs.SweepEmbeddingCache(ctx, nil, 1000); err != nil {
		t.Fatal(err)
	}
	n, err := dirty.GetNode(ctx, "same")
	if err != nil {
		t.Fatal(err)
	}
	_, miss, err := vs.PrepareSegment(ctx, []*graph.Node{n})
	if err != nil || len(miss) != 0 {
		t.Fatalf("GC dropped live layer embedding: %v %v", miss, err)
	}
	if err := vs.Close(); err != nil {
		t.Fatal(err)
	}
	// A detached CLI reader retains prepared immutable segments when a
	// later command reattaches a graph handle for the same manifest.
	reader, err := vectorstore.NewReadOnly(dirty, emb, "feature", p.idx, p.db)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if loaded, err := reader.Load(); err != nil || !loaded {
		t.Fatalf("load detached %v %v", loaded, err)
	}
	if err := reader.Detach(); err != nil {
		t.Fatal(err)
	}
	reader.UseGraph(g.View("@w/repo/view", []string{"@w/repo/view", "feature", "main"}))
	hits, err = reader.Search(ctx, "query", 10)
	if err != nil || len(hits) != 1 || hits[0].Node.DocComment != "dirty behavior" {
		t.Fatalf("detached layer %+v %v", hits, err)
	}
}
