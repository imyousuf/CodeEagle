package indexer

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

func TestMainAdvancePinsOnlyItsRepository(t *testing.T) {
	ctx := context.Background()
	g, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	backend := g.LayerStorage()
	manifests := layers.NewStore(backend)
	for _, repo := range []string{"a", "b"} {
		path := repo + "/file.go"
		f := layers.File{RepositoryID: repo, Blob: "old", ParserVersion: "test/v1", ConfigHash: "config"}
		m := layers.Manifest{Metadata: layers.Metadata{Scope: "main", RepositoryID: repo, HeadCommit: "old"}, Files: map[string]layers.File{path: f}}
		if err := backend.Cache().Put(ctx, layers.CacheKey(m.Metadata, path, f), &parsecache.Entry{FilePath: path, Nodes: []*graph.Node{{ID: path, FilePath: path, Name: repo, Type: graph.NodeFunction}}}); err != nil {
			t.Fatal(err)
		}
		if err := PublishMainAdvance(ctx, g, m); err != nil {
			t.Fatal(err)
		}
		if _, err := manifests.ReplaceRepository(ctx, layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: repo, BaseCommit: "old", HeadCommit: "old"}, Files: map[string]layers.File{}}, 0); err != nil {
			t.Fatal(err)
		}
	}
	before, err := manifests.RepositoryState(ctx, "feature", "b")
	if err != nil {
		t.Fatal(err)
	}
	delta := layers.Manifest{Metadata: layers.Metadata{Scope: "main", RepositoryID: "a", HeadCommit: "new"}, Files: map[string]layers.File{"a/file.go": {Deleted: true}}}
	if err := PublishMainAdvance(ctx, g, delta); err != nil {
		t.Fatal(err)
	}
	if n, err := g.GetNode(ctx, "a/file.go"); err == nil && n != nil {
		t.Fatal("deleted main symbol visible")
	}
	branch := g.View("feature", []string{"feature", "main"})
	if n, err := branch.GetNode(ctx, "a/file.go"); err != nil || n == nil {
		t.Fatalf("branch lost pinned symbol: %+v %v", n, err)
	}
	after, err := manifests.RepositoryState(ctx, "feature", "b")
	if err != nil || before != after {
		t.Fatalf("foreign repository changed: %+v %+v %v", before, after, err)
	}
	m, err := manifests.Load(ctx, "feature")
	if err != nil || len(m.Files) != 1 {
		t.Fatalf("pins: %+v %v", m, err)
	}
}

func TestMainAdvanceDoesNotShadowCommittedLayerWithDirtyPin(t *testing.T) {
	ctx := context.Background()
	g, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	backend := g.LayerStorage()
	manifests := layers.NewStore(backend)
	mk := func(scope, blob, name string) layers.Manifest {
		f := layers.File{RepositoryID: "repo", Blob: blob, ParserVersion: "test/v1", ConfigHash: "config"}
		m := layers.Manifest{Metadata: layers.Metadata{Scope: scope, RepositoryID: "repo", HeadCommit: blob}, Files: map[string]layers.File{"file.go": f}}
		if err := backend.Cache().Put(ctx, layers.CacheKey(m.Metadata, "file.go", f), &parsecache.Entry{FilePath: "file.go", Nodes: []*graph.Node{{ID: "symbol", FilePath: "file.go", Name: name, Type: graph.NodeFunction}}}); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if err := PublishMainAdvance(ctx, g, mk("main", "old", "MainVersion")); err != nil {
		t.Fatal(err)
	}
	if _, err := manifests.ReplaceRepository(ctx, mk("feature", "branch", "BranchVersion"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := manifests.ReplaceRepository(ctx, layers.Manifest{Metadata: layers.Metadata{Scope: "@w/repo/view", RepositoryID: "repo", HeadCommit: "branch", ParentScope: "feature"}, Files: map[string]layers.File{}}, 0); err != nil {
		t.Fatal(err)
	}
	if err := PublishMainAdvance(ctx, g, layers.Manifest{Metadata: layers.Metadata{Scope: "main", RepositoryID: "repo", HeadCommit: "new"}, Files: map[string]layers.File{"file.go": {Deleted: true}}}); err != nil {
		t.Fatal(err)
	}
	view := g.View("@w/repo/view", []string{"@w/repo/view", "feature", "main"})
	n, err := view.GetNode(ctx, "symbol")
	if err != nil || n == nil || n.Name != "BranchVersion" {
		t.Fatalf("dirty pin hid committed content: %+v %v", n, err)
	}
}
