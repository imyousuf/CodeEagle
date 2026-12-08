package layers_test

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

func TestRepositoryPublicationsAndLegacyManifest(t *testing.T) {
	ctx := context.Background()
	g, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	backend := g.LayerStorage()
	s := layers.NewStore(backend)
	makeManifest := func(repo, path, blob string) layers.Manifest {
		m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: repo, BaseCommit: "base-" + repo, HeadCommit: blob}, Files: map[string]layers.File{path: {Blob: blob, ParserVersion: "test/v1", ConfigHash: "cfg"}}}
		if err := backend.Cache().Put(ctx, layers.CacheKey(m.Metadata, path, m.Files[path]), &parsecache.Entry{FilePath: path, Nodes: []*graph.Node{{ID: path, Name: repo, Type: graph.NodeFunction, FilePath: path}}}); err != nil {
			t.Fatal(err)
		}
		return m
	}
	// Publish the old single-repository format, with no File.RepositoryID.
	a := makeManifest("repo-a", "a/f.go", "a1")
	a, err = s.Replace(ctx, a, 0)
	if err != nil {
		t.Fatal(err)
	}
	b := makeManifest("repo-b", "b/f.go", "b1")
	b, err = s.ReplaceRepository(ctx, b, 0)
	if err != nil {
		t.Fatal(err)
	}
	combined, err := s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if len(combined.Files) != 2 || combined.Generation != 2 {
		t.Fatalf("combined %+v", combined)
	}
	idx, err := layers.BuildIndex(ctx, backend.Cache(), combined)
	if err != nil {
		t.Fatal(err)
	}
	if idx.Node("a/f.go") == nil || idx.Node("b/f.go") == nil {
		t.Fatal("repository overwritten")
	}
	// A's expected version remains valid after B publishes independently.
	a.Files = map[string]layers.File{"a/deleted.go": {Deleted: true}}
	a, err = s.ReplaceRepository(ctx, a, a.Generation)
	if err != nil {
		t.Fatal(err)
	}
	combined, err = s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if len(combined.Files) != 2 || combined.Files["b/f.go"].Blob != "b1" || !combined.Files["a/deleted.go"].Deleted {
		t.Fatalf("replacement %+v", combined)
	}
	bm, err := s.LoadRepository(ctx, "feature", "repo-b")
	if err != nil {
		t.Fatal(err)
	}
	if bm.HeadCommit != b.HeadCommit || bm.Generation != b.Generation || len(bm.Files) != 1 {
		t.Fatalf("repository metadata %+v", bm)
	}
	// Repository identity cannot be used to claim another repository's path.
	a.Files = map[string]layers.File{"b/f.go": {Deleted: true}}
	if _, err := s.ReplaceRepository(ctx, a, a.Generation); err == nil {
		t.Fatal("foreign path overwritten")
	}
}

func TestMainPinningIsRepositoryLocal(t *testing.T) {
	ctx := context.Background()
	g, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	backend := g.LayerStorage()
	s := layers.NewStore(backend)
	for _, repo := range []string{"a", "b"} {
		m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: repo, BaseCommit: "base-" + repo, HeadCommit: "head-" + repo}, Files: map[string]layers.File{repo + "/deleted.go": {Deleted: true}}}
		if _, err := s.ReplaceRepository(ctx, m, 0); err != nil {
			t.Fatal(err)
		}
	}
	bBefore, err := s.RepositoryState(ctx, "feature", "b")
	if err != nil {
		t.Fatal(err)
	}
	old := layers.File{Blob: "old-a", ParserVersion: "test/v1", ConfigHash: "cfg"}
	if err := s.PinRepository(ctx, "feature", "a", map[string]layers.File{"a/kept.go": old}); err == nil {
		t.Fatal("pin accepted a missing artifact")
	}
	if err := backend.Cache().Put(ctx, layers.CacheKey(layers.Metadata{RepositoryID: "a"}, "a/kept.go", old), &parsecache.Entry{FilePath: "a/kept.go"}); err != nil {
		t.Fatal(err)
	}
	if err := s.PinRepository(ctx, "feature", "a", map[string]layers.File{"a/kept.go": old, "a/new.go": {Deleted: true}}); err != nil {
		t.Fatal(err)
	}
	m, err := s.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	if m.Files["a/kept.go"].Blob != "old-a" || !m.Files["a/new.go"].Deleted || len(m.Files) != 4 {
		t.Fatalf("pins %+v", m)
	}
	if err := s.FinishAdvance(ctx, "feature", "a", "new-base-a", map[string]layers.File{"a/kept.go": {Deleted: true}, "a/new.go": {Deleted: true}}); err != nil {
		t.Fatal(err)
	}
	a, err := s.LoadRepository(ctx, "feature", "a")
	if err != nil {
		t.Fatal(err)
	}
	if a.BaseCommit != "new-base-a" || a.HeadCommit != "head-a" || a.Files["a/kept.go"].Blob != "old-a" {
		t.Fatalf("advanced %+v", a)
	}
	if _, ok := a.Files["a/new.go"]; ok {
		t.Fatal("equal entry retained")
	}
	bAfter, err := s.RepositoryState(ctx, "feature", "b")
	if err != nil || bBefore != bAfter {
		t.Fatalf("other repo changed %+v %+v %v", bBefore, bAfter, err)
	}
}
