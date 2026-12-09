package layers_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type countingParser struct{ calls atomic.Int64 }

func (*countingParser) Language() parser.Language { return parser.LangGo }
func (*countingParser) Extensions() []string      { return []string{".go"} }
func (p *countingParser) ParseFile(path string, content []byte) (*parser.ParseResult, error) {
	p.calls.Add(1)
	return &parser.ParseResult{FilePath: path, Nodes: []*graph.Node{{ID: path, FilePath: path, Type: graph.NodeFunction, Name: "Symbol", QualifiedName: "pkg::Symbol", DocComment: string(content), Properties: map[string]string{"unresolved_calls": "pkg::Target"}}}}, nil
}
func TestCacheHitBranchBuildAndTimings(t *testing.T) {
	for _, size := range []int{140, 1800} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			ctx := context.Background()
			repo, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: size + 30, History: 1})
			if err != nil {
				t.Fatal(err)
			}
			branch, err := repo.Branch(ctx, "feature", synthrepo.Changes{Edits: size})
			if err != nil {
				t.Fatal(err)
			}
			g, err := embedded.NewBranchStore(filepath.Join(t.TempDir(), "db"), "main", []string{"main"})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			backend := g.LayerStorage()
			store := layers.NewStore(backend)
			p := &countingParser{}
			b := layers.Builder{Cache: backend.Cache(), RepositoryID: "repo", Select: func(string) (parser.Parser, string, string) { return p, "test/v1", "config" }}
			m, err := b.Committed(ctx, repo.Dir, branch, repo.MainCommit, branch)
			if err != nil {
				t.Fatal(err)
			}
			if len(m.Files) != size || p.calls.Load() != int64(size) {
				t.Fatalf("files=%d calls=%d", len(m.Files), p.calls.Load())
			}
			before := p.calls.Load()
			start := time.Now()
			m, err = b.Committed(ctx, repo.Dir, "new-branch", repo.MainCommit, branch)
			if err != nil {
				t.Fatal(err)
			}
			m, err = store.Replace(ctx, m, 0)
			if err != nil {
				t.Fatal(err)
			}
			index, err := layers.BuildIndex(ctx, backend.Cache(), m)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("warm diff + manifest publication + index: paths=%d elapsed=%s", size, time.Since(start))
			if p.calls.Load() != before {
				t.Fatal("cache-hit branch parsed again")
			}
			if len(index.Symbols("pkg::Symbol")) != size || len(index.References("pkg::Target")) != size || len(index.ByType(graph.NodeFunction)) != size {
				t.Fatal("missing index entries")
			}
			nodes := index.ByType(graph.NodeFunction)
			nodes[0].Name = "mutated"
			if index.Node(nodes[0].ID).Name != "Symbol" {
				t.Fatal("index was mutable")
			}
			stats, err := g.PhysicalView("new-branch", []string{"new-branch"}).Stats(ctx)
			if err != nil || stats.NodeCount != 0 || stats.EdgeCount != 0 {
				t.Fatalf("materialized layer: %+v %v", stats, err)
			}
		})
	}
}

func TestDirtyLayerUsesContentHash(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo, err := synthrepo.Generate(ctx, root, synthrepo.Options{Files: 15, History: 1})
	if err != nil {
		t.Fatal(err)
	}
	g, err := embedded.NewBranchStore(filepath.Join(t.TempDir(), "db"), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	backend := g.LayerStorage()
	p := &countingParser{}
	b := layers.Builder{Cache: backend.Cache(), RepositoryID: "repo", Select: func(string) (parser.Parser, string, string) { return p, "test/v1", "config" }}
	path := repo.Sources[0]
	if err := os.WriteFile(filepath.Join(repo.Dir, path), []byte("dirty content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo.Dir, repo.Sources[1])); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo.Dir, "new.go"), []byte("untracked content"), 0600); err != nil {
		t.Fatal(err)
	}
	dirty, err := b.Dirty(ctx, repo.Dir, "@w/repo/root", repo.MainCommit)
	if err != nil {
		t.Fatal(err)
	}
	if !dirty.Files[repo.Sources[1]].Deleted || dirty.Files[path].Blob == "" {
		t.Fatalf("bad dirty manifest: %+v", dirty)
	}
	if dirty.Files["new.go"].Blob == "" {
		t.Fatal("untracked file missing")
	}
	calls := p.calls.Load()
	if _, err := b.Dirty(ctx, repo.Dir, "@w/repo/root", repo.MainCommit); err != nil {
		t.Fatal(err)
	}
	if p.calls.Load() != calls {
		t.Fatal("unchanged dirty file reparsed")
	}
}

func TestCommittedDeletesAndRenames(t *testing.T) {
	ctx := context.Background()
	repo, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 30, History: 1})
	if err != nil {
		t.Fatal(err)
	}
	branch, err := repo.Branch(ctx, "feature", synthrepo.Changes{Edits: 1, Adds: 1, Deletes: 1, Renames: 1})
	if err != nil {
		t.Fatal(err)
	}
	g, err := embedded.NewBranchStore(filepath.Join(t.TempDir(), "db"), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	bk := g.LayerStorage()
	p := &countingParser{}
	b := layers.Builder{Cache: bk.Cache(), RepositoryID: "repo", Select: func(string) (parser.Parser, string, string) { return p, "test/v1", "config" }}
	m, err := b.Committed(ctx, repo.Dir, branch, repo.MainCommit, branch)
	if err != nil {
		t.Fatal(err)
	}
	deleted := 0
	for _, f := range m.Files {
		if f.Deleted {
			deleted++
		}
	}
	if len(m.Files) != 5 || deleted != 2 || p.calls.Load() != 3 || m.HeadCommit == branch {
		t.Fatalf("bad diff manifest: %+v parses %d", m, p.calls.Load())
	}
	store := layers.NewStore(bk)
	published, err := store.Replace(ctx, m, 0)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load(ctx, branch)
	if err != nil || loaded.Generation != published.Generation || len(loaded.Files) != 5 {
		t.Fatalf("load: %+v %v", loaded, err)
	}
	m.Scope = "bad:scope"
	if _, err := store.Replace(ctx, m, 0); err == nil {
		t.Fatal("colon scope accepted")
	}
}

// A dirty path that is not a regular file (a symlink, a nested checkout) has no
// content to parse, so it masks main's version of that path instead of failing
// the build: one such path must not keep a worktree's edits out of the index.
func TestDirtyLayerMasksNonRegularPaths(t *testing.T) {
	ctx := context.Background()
	repo, err := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 15, History: 1})
	if err != nil {
		t.Fatal(err)
	}
	g, err := embedded.NewBranchStore(filepath.Join(t.TempDir(), "db"), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	backend := g.LayerStorage()
	p := &countingParser{}
	b := layers.Builder{Cache: backend.Cache(), RepositoryID: "repo", Select: func(string) (parser.Parser, string, string) { return p, "test/v1", "config" }}
	replaced := repo.Sources[0]
	if err := os.Remove(filepath.Join(repo.Dir, replaced)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo.Sources[1], filepath.Join(repo.Dir, replaced)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo.Sources[1], filepath.Join(repo.Dir, "link.go")); err != nil {
		t.Fatal(err)
	}
	edited := repo.Sources[2]
	if err := os.WriteFile(filepath.Join(repo.Dir, edited), []byte("dirty content"), 0600); err != nil {
		t.Fatal(err)
	}
	dirty, err := b.Dirty(ctx, repo.Dir, "@w/repo/root", repo.MainCommit)
	if err != nil {
		t.Fatalf("a symlink failed the dirty layer: %v", err)
	}
	if !dirty.Files[replaced].Deleted || !dirty.Files["link.go"].Deleted {
		t.Fatalf("symlinks must mask main: %+v", dirty.Files)
	}
	if dirty.Files[edited].Blob == "" {
		t.Fatal("the regular edit beside the symlinks was not indexed")
	}
}
