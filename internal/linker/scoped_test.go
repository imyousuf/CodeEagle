package linker_test

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	. "github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/parser/python"
	"github.com/imyousuf/CodeEagle/internal/parser/typescript"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/internal/watcher"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// Pin the original cross-file rule and the independent parser evidence before
// introducing scoped execution: the mutable property is not the ref index.
func TestCallEvidenceSurvivesLegacyLinking(t *testing.T) {
	ctx := context.Background()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	caller := &graph.Node{ID: "caller", Type: graph.NodeFunction, Name: "Caller", FilePath: "p/a.go", Language: "go", Package: "p", Properties: map[string]string{"unresolved_calls": "Target,Missing"}}
	target := &graph.Node{ID: "target", Type: graph.NodeFunction, Name: "Target", FilePath: "p/b.go", Language: "go", Package: "p"}
	for _, n := range []*graph.Node{caller, target} {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := NewLinker(s, nil, nil, false).RunAll(ctx); err != nil {
		t.Fatal(err)
	}
	edges, err := s.GetEdges(ctx, "caller", graph.EdgeCalls)
	if err != nil || len(edges) != 1 || edges[0].TargetID != "target" {
		t.Fatalf("calls=%v err=%v", edges, err)
	}
	refs, err := s.FileReferences(ctx, "p/a.go")
	if err != nil || len(refs) != 2 {
		t.Fatalf("refs=%v err=%v", refs, err)
	}
}

func TestScopedCallsFollowChangedTargetsAndKeepParserEdges(t *testing.T) {
	ctx := context.Background()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	replace := func(c *Changes, path, id, name, calls string) {
		n := &graph.Node{ID: id, Type: graph.NodeFunction, FilePath: path, Name: name, Package: "p", Language: "go", Properties: map[string]string{"unresolved_calls": calls}}
		if err := c.ReplaceFile(ctx, path, []*graph.Node{n}, nil); err != nil {
			t.Fatal(err)
		}
	}
	run := func(c *Changes) {
		paths, err := c.Sources(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := NewLinker(s, nil, nil, false).RunScoped(ctx, paths); err != nil {
			t.Fatal(err)
		}
	}
	c := CaptureChanges(s)
	replace(c, "p/a.go", "caller", "Caller", "Target,Missing")
	replace(c, "p/b.go", "old", "Target", "")
	run(c)
	es, err := s.GetEdges(ctx, "caller", graph.EdgeCalls)
	if err != nil || len(es) != 1 || es[0].TargetID != "old" {
		t.Fatalf("initial %v %v", es, err)
	}
	// Legacy linking clears the mutable property; persisted refs still relink.
	if err := NewLinker(s, nil, nil, false).RunAll(ctx); err != nil {
		t.Fatal(err)
	}
	c = CaptureChanges(s)
	if err := c.DeleteByFile(ctx, "p/b.go"); err != nil {
		t.Fatal(err)
	}
	run(c)
	es, err = s.GetEdges(ctx, "caller", graph.EdgeCalls)
	if err != nil || len(es) != 0 {
		t.Fatalf("delete-only %v %v", es, err)
	}
	c = CaptureChanges(s)
	replace(c, "p/c.go", "new", "Target", "")
	run(c)
	es, err = s.GetEdges(ctx, "caller", graph.EdgeCalls)
	if err != nil || len(es) != 1 || es[0].TargetID != "new" {
		t.Fatalf("new target %v %v", es, err)
	}
	if es[0].Properties["owner_path"] != "p/a.go" {
		t.Fatal("caller does not own reference")
	}
	c = CaptureChanges(s)
	replace(c, "p/d.go", "missing", "Missing", "")
	run(c)
	es, err = s.GetEdges(ctx, "caller", graph.EdgeCalls)
	if err != nil || len(es) != 2 {
		t.Fatalf("previous unresolved name %v %v", es, err)
	}
	c = CaptureChanges(s)
	replace(c, "p/a.go", "caller", "Caller", "")
	run(c)
	es, err = s.GetEdges(ctx, "caller", graph.EdgeCalls)
	if err != nil || len(es) != 0 {
		t.Fatalf("dropped calls %v %v", es, err)
	}
}

type pointOnlyGraph struct {
	*embedded.BranchStore
	queries int
}

func (s *pointOnlyGraph) QueryNodes(ctx context.Context, f graph.NodeFilter) ([]*graph.Node, error) {
	s.queries++
	if f.FilePath == "" {
		return nil, fmt.Errorf("unexpected target scan: %+v", f)
	}
	return s.BranchStore.QueryNodes(ctx, f)
}
func TestResolverUsesPointSymbolLookup(t *testing.T) {
	ctx := context.Background()
	base, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	for _, n := range []*graph.Node{{ID: "caller", Type: graph.NodeFunction, Name: "Caller", FilePath: "p/caller.go", Package: "p", Language: "go", Properties: map[string]string{"unresolved_calls": "Target"}}, {ID: "target", Type: graph.NodeFunction, Name: "Target", FilePath: "p/target.go", Package: "p", Language: "go"}, {ID: "other", Type: graph.NodeFunction, Name: "Unrelated", FilePath: "q/other.go", Package: "q", Language: "go"}} {
		if err := base.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	s := &pointOnlyGraph{BranchStore: base}
	r, err := NewResolver(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	es, err := r.ResolveFile(ctx, "p/caller.go")
	if err != nil || len(es) != 1 || es[0].TargetID != "target" {
		t.Fatalf("edges %v err %v", es, err)
	}
	if s.queries != 1 {
		t.Fatalf("expected one source-file read, got %d", s.queries)
	}
	n, err := base.GetNode(ctx, "caller")
	if err != nil || n.Properties["unresolved_calls"] != "Target" {
		t.Fatalf("resolver mutated graph: %v %v", n, err)
	}
}

func TestScopedAndBackgroundMatchCleanRunAll(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	for _, tc := range []struct {
		name string
		c    synthrepo.Changes
	}{{"edit", synthrepo.Changes{Edits: 2}}, {"target_rename", synthrepo.Changes{}}, {"add", synthrepo.Changes{Adds: 2}}, {"delete", synthrepo.Changes{Deletes: 2}}, {"rename", synthrepo.Changes{Renames: 2}}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			repo, err := synthrepo.Generate(ctx, filepath.Join(root, "repo"), synthrepo.Options{Files: 30, Packages: 3, Seed: 42})
			if err != nil {
				t.Fatal(err)
			}
			makeStore := func() *embedded.BranchStore {
				s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { s.Close() })
				return s
			}
			reg := parser.NewRegistry()
			reg.Register(golang.NewParser())
			reg.Register(python.NewParser())
			reg.Register(typescript.NewParser())
			sync := func(s graph.Store, dir string) {
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}
				idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: s, ParserRegistry: reg, RepoRoots: []string{repo.Dir}, WatcherConfig: &watcher.WatcherConfig{Paths: []string{repo.Dir}}, Logger: func(string, ...any) {}})
				if err := indexer.SyncFiles(ctx, idx, []string{repo.Dir}, dir, false, "main"); err != nil {
					t.Fatal(err)
				}
			}
			actual := makeStore()
			changes := CaptureChanges(actual)
			sync(changes, filepath.Join(root, "state1"))
			lnk := NewLinker(actual, nil, nil, false)
			paths, err := changes.Sources(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := lnk.RunScoped(ctx, paths); err != nil {
				t.Fatal(err)
			}
			if err := lnk.RunBackground(ctx); err != nil {
				t.Fatal(err)
			}
			if err := repo.Dirty(ctx, repo.Dir, tc.c); err != nil {
				t.Fatal(err)
			}
			// Exercise an actual reference change, not just synthrepo's comment
			// edits. Renaming the target also forces unchanged callers to relink
			// from the persisted evidence after bootstrap cleared their property.
			if tc.name == "edit" || tc.name == "target_rename" {
				old, new := "fmt.Sprint(Helper()", "fmt.Sprint(Unavailable()"
				if tc.name == "target_rename" {
					old, new = "func Helper()", "func RenamedHelper()"
				}
				changed := false
				for _, p := range repo.Sources {
					if !strings.HasSuffix(p, ".go") {
						continue
					}
					path := filepath.Join(repo.Dir, p)
					b, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if strings.Contains(string(b), old) {
						if err := os.WriteFile(path, []byte(strings.Replace(string(b), old, new, 1)), 0644); err != nil {
							t.Fatal(err)
						}
						changed = true
						break
					}
				}
				if !changed {
					t.Fatal("fixture did not contain the intended Go edit")
				}
			}
			// Working-tree diff includes deletion-only and both sides of renames.
			changes = CaptureChanges(actual)
			sync(changes, filepath.Join(root, "state1"))
			paths, err = changes.Sources(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := lnk.RunScoped(ctx, paths); err != nil {
				t.Fatal(err)
			}
			expected := makeStore()
			sync(expected, filepath.Join(root, "state2"))
			if err := NewLinker(expected, nil, nil, false).RunAll(ctx); err != nil {
				t.Fatal(err)
			}
			edges := func(s graph.Store) []string {
				ns, err := s.QueryNodes(ctx, graph.NodeFilter{})
				if err != nil {
					t.Fatal(err)
				}
				set := map[string]bool{}
				for _, n := range ns {
					es, err := s.GetEdges(ctx, n.ID, "")
					if err != nil {
						t.Fatal(err)
					}
					for _, e := range es {
						props := maps.Clone(e.Properties)
						// Compare all semantic edge properties. Ownership/lane are
						// separately asserted storage provenance absent on legacy
						// pathless service edges.
						for _, key := range []string{"owner_path", "linker_lane", "graph_source"} {
							delete(props, key)
						}
						if len(props) == 0 {
							props = nil
						}
						data, err := json.Marshal(props)
						if err != nil {
							t.Fatal(err)
						}
						set[fmt.Sprint(e.ID, "|", e.Type, "|", e.SourceID, "|", e.TargetID, "|", string(data))] = true
					}
				}
				var out []string
				for e := range set {
					out = append(out, e)
				}
				sort.Strings(out)
				return out
			}
			a, b := edges(actual), edges(expected)
			if !reflect.DeepEqual(a, b) {
				as, bs := map[string]bool{}, map[string]bool{}
				for _, e := range a {
					as[e] = true
				}
				for _, e := range b {
					bs[e] = true
				}
				var extra, missing []string
				for _, e := range a {
					if !bs[e] {
						extra = append(extra, e)
					}
				}
				for _, e := range b {
					if !as[e] {
						missing = append(missing, e)
					}
				}
				t.Fatalf("scoped edges BEFORE background differ: extra %v missing %v", extra, missing)
			}
			// Maintenance must not be able to repair foreground mistakes before
			// the comparison above. Check its settled result independently too.
			if err := lnk.RunBackground(ctx); err != nil {
				t.Fatal(err)
			}
			if got := edges(actual); !reflect.DeepEqual(got, b) {
				t.Fatalf("background changed the already-correct edge set")
			}
		})
	}
}
