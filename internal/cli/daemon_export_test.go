package cli

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/snapshot"
	"github.com/imyousuf/CodeEagle/internal/snapshot/remote"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"path/filepath"
	"testing"
)

func TestIndexExportWhileDaemonOwnsDatabase(t *testing.T) {
	ctx := context.Background()
	repo, e := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 12, History: 1})
	if e != nil {
		t.Fatal(e)
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), Repositories: []config.RepositoryConfig{{Path: repo.Dir}}}
	cfg.Graph.DBPath = filepath.Join(cfg.ConfigDir, "graph.db")
	o, e := openDaemonOwner(cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer o.Close()
	o.command = serveCommand
	id, e := gitutil.ResolveIdentity(repo.Dir)
	if e != nil {
		t.Fatal(e)
	}
	p := golang.NewParser()
	b := layers.Builder{Cache: o.graph.LayerStorage().Cache(), RepositoryID: id.RepositoryID, Select: func(path string) (parser.Parser, string, string) {
		if filepath.Ext(path) != ".go" {
			return nil, "", ""
		}
		return p, parser.ClassifiedVersion(parser.LangGo), "cfg"
	}}
	main, e := b.Main(ctx, repo.Dir, "main", "HEAD")
	if e != nil {
		t.Fatal(e)
	}
	main.ConfigHash = "cfg"
	if e = indexer.PublishMainAdvance(ctx, o.graph, main); e != nil {
		t.Fatal(e)
	}
	if e = o.serve(ctx); e != nil {
		t.Fatal(e)
	}
	to := t.TempDir()
	cmd := newIndexCmd()
	cmd.SetContext(context.WithValue(ctx, commandConfigKey{}, cfg))
	cmd.SetArgs([]string{"export", "--to", to})
	if e = cmd.Execute(); e != nil {
		t.Fatal(e)
	}
	store, e := remote.Open(ctx, to)
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	m, e := snapshot.Choose(ctx, store, id.RepositoryID, "", func(string) bool { return true })
	if e != nil || m.Commit != main.HeadCommit || m.SHA256 == "" {
		t.Fatalf("export %+v %v", m, e)
	}
}
