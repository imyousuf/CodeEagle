package embedded

import (
	"context"
	"fmt"
	daemonlayers "github.com/imyousuf/CodeEagle/internal/daemon/layers"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/parser/manifest"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"maps"
	"sort"
	"testing"
)

func resolutionFixture(t testing.TB, count int) (*BranchStore, *BranchStore) {
	t.Helper()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ctx := context.Background()
	target := &graph.Node{ID: "target", Name: "Target", Type: graph.NodeFunction, FilePath: "p/target.go", Language: "go", Package: "p"}
	if err := s.AddNode(ctx, target); err != nil {
		t.Fatal(err)
	}
	backend := s.LayerStorage()
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"}, Files: map[string]layers.File{}}
	for i := 0; i < count; i++ {
		path := fmt.Sprintf("p/caller%d.go", i)
		f := layers.File{Blob: fmt.Sprint(i), ParserVersion: "go/v1", ConfigHash: "test"}
		m.Files[path] = f
		n := &graph.Node{ID: fmt.Sprintf("caller%d", i), Name: fmt.Sprintf("Caller%d", i), Type: graph.NodeFunction, FilePath: path, Language: "go", Package: "p"}
		// Evidence is intentionally absent from the mutable property.
		entry := &parsecache.Entry{FilePath: path, Nodes: []*graph.Node{n}, References: []parsecache.Binding{{Name: "Target", FilePath: path, NodeID: n.ID, Kind: "unresolved_calls"}}}
		if err := backend.Cache().Put(ctx, layers.CacheKey(m.Metadata, path, f), entry); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := layers.NewStore(backend).Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	return s, s.View("feature", []string{"feature", "main"})
}

func TestResolvedEdgesSnapshotAndCache(t *testing.T) {
	s, v := resolutionFixture(t, 2)
	ctx := context.Background()
	check := func(ctx context.Context, want int) {
		t.Helper()
		es, err := v.GetEdges(ctx, "target", graph.EdgeCalls)
		if err != nil || len(es) != want {
			t.Fatalf("calls %v: %v want %d", es, err, want)
		}
	}
	check(ctx, 2)
	es, _ := v.GetEdges(ctx, "caller0", graph.EdgeCalls)
	es[0].Properties["owner_path"] = "corrupt"
	es, _ = v.GetEdges(ctx, "caller0", graph.EdgeCalls)
	if es[0].Properties["owner_path"] != "p/caller0.go" {
		t.Fatal("cache mutated")
	}
	if err := v.Snapshot(ctx, func(old context.Context) error {
		check(old, 2)
		if err := s.DeleteByFile(ctx, "p/target.go"); err != nil {
			return err
		}
		check(ctx, 0)
		check(old, 2)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A new main generation revives calls without changing the layer.
	if err := s.AddNode(ctx, &graph.Node{ID: "target", Name: "Target", Type: graph.NodeFunction, FilePath: "p/new.go", Package: "p", Language: "go"}); err != nil {
		t.Fatal(err)
	}
	check(ctx, 2)
	ns, err := v.GetNeighbors(ctx, "target", graph.EdgeCalls, graph.Incoming)
	if err != nil || len(ns) != 2 {
		t.Fatalf("neighbors %v %v", ns, err)
	}
	stats, err := v.Stats(ctx)
	if err != nil || stats.EdgeCount != 2 {
		t.Fatalf("stats %+v %v", stats, err)
	}
	physical, err := s.PhysicalView("feature", []string{"feature"}).Stats(ctx)
	if err != nil || physical.EdgeCount != 0 {
		t.Fatalf("persisted layer edges %+v %v", physical, err)
	}
	manifests := layers.NewStore(s.LayerStorage())
	m, err := manifests.Load(ctx, "feature")
	if err != nil {
		t.Fatal(err)
	}
	m.Files["p/caller0.go"] = layers.File{Deleted: true}
	if err := v.Snapshot(ctx, func(old context.Context) error {
		check(old, 2)
		if _, err := manifests.Replace(ctx, m, m.Generation); err != nil {
			return err
		}
		check(ctx, 1)
		check(old, 2)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTargetedCallsMatchesFullResolution(t *testing.T) {
	ctx := context.Background()
	s, err := NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	goParser := golang.NewParser()
	modParser := manifest.NewParser()
	parseToStore := func(path, src string) {
		t.Helper()
		var p parser.Parser = goParser
		if path == "go.mod" {
			p = modParser
		}
		res, err := p.ParseFile(path, []byte(src))
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		res = parser.NewClassifier().Classify(res)
		refs := referenceEntries(parsecache.CallSiteBindings(path, res.CallSites))
		if err := s.ReplaceFileWithReferences(ctx, path, res.Nodes, res.Edges, refs); err != nil {
			t.Fatalf("replace %s: %v", path, err)
		}
	}

	mainFiles := map[string]string{
		"go.mod": "module example.test/equiv\n\ngo 1.24\n",
		"api/api.go": `package api
type Store interface {
	ReplaceFile(p string) error
	Close() error
}
func DetectDefaultBranch() string { return "main" }
func Helper() {}
`,
		"impl/base.go": `package impl
type Base struct{}
func (*Base) ReplaceFile(p string) error { return nil }
func (*Base) Close() error { return nil }
`,
		"client/main_caller.go": `package client
import (
	"example.test/equiv/api"
	"example.test/equiv/impl"
)
func MainCaller(st api.Store) {
	_ = api.DetectDefaultBranch()
	_ = st.ReplaceFile("a")
	b := &impl.Base{}
	_ = b.ReplaceFile("b")
}
func MainSibling() {
	api.Helper()
	MainCaller(&impl.Base{})
}
`,
	}
	var mainPaths []string
	for p, src := range mainFiles {
		parseToStore(p, src)
		mainPaths = append(mainPaths, p)
	}
	sort.Strings(mainPaths)
	if err := linker.NewLinker(s, nil, nil, false).RunScoped(ctx, mainPaths); err != nil {
		t.Fatal(err)
	}

	// Build a feature overlay that:
	// 1) Adds a new Store implementor with a new ReplaceFile method (restored method!)
	// 2) Adds a new caller of DetectDefaultBranch and Store.ReplaceFile
	// 3) Adds a new function in client/ that calls MainCaller
	// 4) Adds a second same-named function in another package to verify no false positives
	overlayFiles := map[string]string{
		"impl/overlay_store.go": `package impl
type OverlayStore struct{}
func (*OverlayStore) ReplaceFile(p string) error { return nil }
func (*OverlayStore) Close() error { return nil }
`,
		"client/overlay_caller.go": `package client
import (
	"example.test/equiv/api"
	"example.test/equiv/impl"
)
func OverlayCaller(st api.Store) {
	_ = api.DetectDefaultBranch()
	_ = st.ReplaceFile("c")
	os := &impl.OverlayStore{}
	_ = os.ReplaceFile("d")
	MainCaller(os)
}
`,
		"other/dup.go": `package other
func DetectDefaultBranch() string { return "other" }
func UseOther() string { return DetectDefaultBranch() }
`,
	}
	backend := s.LayerStorage()
	m := layers.Manifest{
		Metadata: layers.Metadata{Scope: "feature", RepositoryID: "repo"},
		Files:    map[string]layers.File{},
	}
	for p, src := range overlayFiles {
		f := layers.File{Blob: "blob-" + p, ParserVersion: "go/v1", ConfigHash: "test"}
		m.Files[p] = f
		if _, _, err := backend.Cache().Parse(ctx, layers.CacheKey(m.Metadata, p, f), goParser, []byte(src)); err != nil {
			t.Fatalf("cache parse %s: %v", p, err)
		}
	}
	if _, err := layers.NewStore(backend).Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}

	v := s.View("feature", []string{"feature", "main"})
	nodes, err := v.QueryNodes(ctx, graph.NodeFilter{})
	if err != nil {
		t.Fatal(err)
	}

	normalize := func(es []*graph.Edge) []string {
		var out []string
		for _, e := range es {
			keys := make([]string, 0, len(e.Properties))
			for k := range e.Properties {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			props := ""
			for _, k := range keys {
				props += k + "=" + e.Properties[k] + ";"
			}
			out = append(out, fmt.Sprintf("%s|%s->%s|%s|%s", e.ID, e.SourceID, e.TargetID, e.Type, props))
		}
		sort.Strings(out)
		return out
	}

	// Capture targeted results on a fresh cache for every node in the view.
	v.layerRuntime.edges = daemonlayers.EdgeCache{}
	targeted := map[string][]string{}
	for _, n := range nodes {
		es, err := v.GetEdges(ctx, n.ID, graph.EdgeCalls)
		if err != nil {
			t.Fatalf("targeted GetEdges(%s): %v", n.Name, err)
		}
		targeted[n.ID] = normalize(es)
	}

	// Trigger full resolution via Stats (which calls Query("", "")), then query every node again.
	v.layerRuntime.edges = daemonlayers.EdgeCache{}
	if _, err := v.Stats(ctx); err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		es, err := v.GetEdges(ctx, n.ID, graph.EdgeCalls)
		if err != nil {
			t.Fatalf("full GetEdges(%s): %v", n.Name, err)
		}
		full := normalize(es)
		got := targeted[n.ID]
		if len(got) != len(full) {
			t.Fatalf("node %s (%s, %s) edge count mismatch:\ntargeted (%d): %v\nfull (%d): %v",
				n.Name, n.Type, n.FilePath, len(got), got, len(full), full)
		}
		for i := range full {
			if got[i] != full[i] {
				t.Fatalf("node %s (%s, %s) edge[%d] mismatch:\ntargeted: %s\nfull:     %s",
					n.Name, n.Type, n.FilePath, i, got[i], full[i])
			}
		}
	}
	// Verify Cache mutation safety on targeted results too.
	for _, n := range nodes {
		if n.Name == "DetectDefaultBranch" && n.FilePath == "api/api.go" {
			es, err := v.GetEdges(ctx, n.ID, graph.EdgeCalls)
			if err != nil || len(es) != 2 {
				t.Fatalf("expected 2 callers of api.DetectDefaultBranch, got %d (%v)", len(es), err)
			}
			orig := maps.Clone(es[0].Properties)
			es[0].Properties["owner_path"] = "mutated"
			es2, _ := v.GetEdges(ctx, n.ID, graph.EdgeCalls)
			if es2[0].Properties["owner_path"] != orig["owner_path"] {
				t.Fatal("targeted cache entry was mutated")
			}
		}
	}
}

func BenchmarkLayerResolution(b *testing.B) {
	for _, count := range []int{140, 1800} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			_, v := resolutionFixture(b, count)
			ctx := context.Background()
			if _, err := v.GetEdges(ctx, "caller0", graph.EdgeCalls); err != nil {
				b.Fatal(err)
			}
			b.Run("Resolve", func(b *testing.B) {
				for b.Loop() {
					// Keep parsed layer indexes warm, but rebuild the resolved edge set.
					v.layerRuntime.edges = daemonlayers.EdgeCache{}
					es, err := v.GetEdges(ctx, "target", graph.EdgeCalls)
					if err != nil || len(es) != count {
						b.Fatalf("resolve %d %v", len(es), err)
					}
				}
			})
			b.Run("CachedGetEdges", func(b *testing.B) {
				for b.Loop() {
					es, err := v.GetEdges(ctx, "caller0", graph.EdgeCalls)
					if err != nil || len(es) != 1 {
						b.Fatalf("cached %d %v", len(es), err)
					}
				}
			})
		})
	}
}
