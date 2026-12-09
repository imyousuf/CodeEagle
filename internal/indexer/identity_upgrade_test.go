package indexer_test

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type identityParser struct {
	parser.Parser
	calls int
}

func TestDeepenedIndexMigrates(t *testing.T) {
	ctx := context.Background()
	repo, e := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 12, History: 2})
	if e != nil {
		t.Fatal(e)
	}
	shallow := filepath.Join(t.TempDir(), "shallow")
	origin := (&url.URL{Scheme: "file", Path: repo.Dir}).String()
	identityGit(t, repo.Dir, "clone", "--depth=1", origin, shallow)
	old, e := gitutil.ResolveIdentity(shallow)
	if e != nil {
		t.Fatal(e)
	}
	if old.RepositoryIDSource != "origin-url" {
		t.Fatalf("source %s", old.RepositoryIDSource)
	}
	p := &identityParser{Parser: golang.NewParser()}
	registry := parser.NewRegistry()
	registry.Register(p)
	s, e := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	cfg := t.TempDir()
	sync := func() {
		t.Helper()
		idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: s, LayerStore: s, RepoRoots: []string{shallow}, ParserRegistry: registry, LayerConfigHash: "cfg", Logger: func(string, ...any) {}})
		if e := indexer.SyncFiles(ctx, idx, []string{shallow}, cfg, false, "main"); e != nil {
			t.Fatal(e)
		}
	}
	sync()
	if p.calls == 0 {
		t.Fatal("empty fixture")
	}
	answers := identityAnswers(t, s)
	record, e := s.RepositoryIdentity(ctx, old.RepositoryID)
	if e != nil || record.Source != "origin-url" {
		t.Fatalf("missing origin derivation: %+v %v", record, e)
	}
	identityGit(t, shallow, "fetch", "--unshallow")
	next, e := gitutil.ResolveIdentity(shallow)
	if e != nil {
		t.Fatal(e)
	}
	if next.RepositoryIDSource != "root-commits" || next.RepositoryID == old.RepositoryID {
		t.Fatal("identity did not change source")
	}
	p.calls = 0
	sync()
	if p.calls != 0 {
		t.Fatalf("deepening reparsed %d files", p.calls)
	}
	if !reflect.DeepEqual(answers, identityAnswers(t, s)) {
		t.Fatal("deepening changed answers")
	}
	main, e := layers.NewStore(s.LayerStorage()).MainState(ctx, next.RepositoryID)
	if e != nil || main.HeadCommit == "" {
		t.Fatalf("new identity missing: %v", e)
	}
	prior, e := layers.NewStore(s.LayerStorage()).MainState(ctx, old.RepositoryID)
	if e != nil || prior.HeadCommit != "" {
		t.Fatalf("old identity fork remains: %+v %v", prior, e)
	}
	record, e = s.RepositoryIdentity(ctx, next.RepositoryID)
	if e != nil || record.Source != "root-commits" {
		t.Fatalf("missing root derivation: %+v %v", record, e)
	}
}

func (p *identityParser) ParseFile(path string, b []byte) (*parser.ParseResult, error) {
	p.calls++
	return p.Parser.ParseFile(path, b)
}
func identityGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("git %v: %s %v", args, b, e)
	}
}
func identityAnswers(t *testing.T, s *embedded.BranchStore) []string {
	t.Helper()
	nodes, e := s.QueryNodes(context.Background(), graph.NodeFilter{})
	if e != nil {
		t.Fatal(e)
	}
	var out []string
	for _, n := range nodes {
		b, e := json.Marshal(n)
		if e != nil {
			t.Fatal(e)
		}
		out = append(out, string(b))
	}
	sort.Strings(out)
	return out
}
func identityCopy(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		rel, e := filepath.Rel(src, path)
		if e != nil {
			return e
		}
		to := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(to, 0700)
		}
		in, e := os.Open(path)
		if e != nil {
			return e
		}
		defer in.Close()
		out, e := os.Create(to)
		if e != nil {
			return e
		}
		_, e = io.Copy(out, in)
		ce := out.Close()
		if e != nil {
			return e
		}
		return ce
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPortableIndexAndLegacyUpgrade(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "portable-copy", true: "old-format-copy"}[legacy], func(t *testing.T) {
			ctx := context.Background()
			repo, e := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 12, History: 1})
			if e != nil {
				t.Fatal(e)
			}
			a := repo.Dir
			b := filepath.Join(t.TempDir(), "different-clone-name")
			identityGit(t, a, "clone", "--no-local", a, b)
			ia, e := gitutil.ResolveIdentity(a)
			if e != nil {
				t.Fatal(e)
			}
			ib, e := gitutil.ResolveIdentity(b)
			if e != nil {
				t.Fatal(e)
			}
			if ia.RepositoryID != ib.RepositoryID || ia.DirtyScope() == ib.DirtyScope() {
				t.Fatal("repository/view isolation failed")
			}
			p := &identityParser{Parser: golang.NewParser()}
			registry := parser.NewRegistry()
			registry.Register(p)
			db := filepath.Join(t.TempDir(), "source-db")
			s, e := embedded.NewBranchStore(db, "main", []string{"main"})
			if e != nil {
				t.Fatal(e)
			}
			cfg := t.TempDir()
			sync := func(root string) {
				t.Helper()
				idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: s, LayerStore: s, RepoRoots: []string{root}, ParserRegistry: registry, LayerConfigHash: "cfg", Logger: func(string, ...any) {}})
				if e := indexer.SyncFiles(ctx, idx, []string{root}, cfg, false, "main"); e != nil {
					t.Fatal(e)
				}
			}
			if legacy {
				// The pre-upgrade writer used the path hash in every artifact key and
				// inventory field. Publish that wire format without using the new opener.
				builder := layers.Builder{Cache: s.LayerStorage().Cache(), RepositoryID: ia.LegacyRepositoryID, Select: func(path string) (parser.Parser, string, string) {
					q, ok := registry.ParserForFile(path)
					if !ok {
						return nil, "", ""
					}
					return q, parser.ClassifiedVersion(q.Language()), "cfg"
				}}
				batch, e := builder.Main(ctx, a, "main", "HEAD")
				if e != nil {
					t.Fatal(e)
				}
				batch.ConfigHash = "cfg"
				if e = indexer.PublishMainAdvance(ctx, s, batch); e != nil {
					t.Fatal(e)
				}
			} else {
				sync(a)
			}
			if p.calls == 0 {
				t.Fatal("fixture did not parse")
			}
			before := identityAnswers(t, s)
			if len(before) == 0 {
				t.Fatal("empty fixture")
			}
			if e = s.Close(); e != nil {
				t.Fatal(e)
			}
			copyDB := filepath.Join(t.TempDir(), "downloaded-index")
			identityCopy(t, db, copyDB)
			// Opening the copy from B must adopt even an unknown CI path hash.
			read, _, err := embedded.OpenReadOnlyWithScopes(&config.Config{}, []string{b}, copyDB)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, identityAnswers(t, read)) {
				t.Fatal("read-only open changed answers")
			}
			if err = read.Close(); err != nil {
				t.Fatal(err)
			}
			s, _, e = embedded.OpenReadWriteWithScopes(&config.Config{}, []string{b}, copyDB)
			if e != nil {
				t.Fatal(e)
			}
			defer s.Close()
			if got := identityAnswers(t, s); !reflect.DeepEqual(before, got) {
				t.Fatalf("open changed answers: %d -> %d", len(before), len(got))
			}
			p.calls = 0
			cfg = t.TempDir() // Developer downloads only the database, no CI sync state.
			sync(b)
			if p.calls != 0 {
				t.Fatalf("unchanged copy reparsed %d files", p.calls)
			}
			if got := identityAnswers(t, s); !reflect.DeepEqual(before, got) {
				t.Fatal("sync changed answers")
			}
			files, e := layers.NewStore(s.LayerStorage()).MainFiles(ctx, ib.RepositoryID, nil)
			if e != nil || len(files) == 0 {
				t.Fatalf("portable inventory missing: %v", e)
			}
		})
	}
}
