package codeverbs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/layers/cards"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph/memstore"
)

const sampleSource = "package sample\n// Target adds one.\nfunc Target(n int) int {\n return helper(n) + 1\n}\nfunc helper(n int) int { return n }\nfunc Caller() int { return Target(2) }\n"

func synthFixture(t *testing.T) (context.Context, graph.Store) {
	t.Helper()
	ctx := context.Background()
	repo, e := synthrepo.Generate(ctx, t.TempDir(), synthrepo.Options{Files: 12, History: 1})
	if e != nil {
		t.Fatal(e)
	}
	for path, body := range map[string]string{"example.go": sampleSource, "example_test.go": "package sample\nfunc TestTarget() { Target(1) }\n"} {
		if e := os.WriteFile(filepath.Join(repo.Dir, path), []byte(body), 0600); e != nil {
			t.Fatal(e)
		}
	}
	s, e := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	reg := parser.NewRegistry()
	reg.Register(golang.NewParser())
	idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: s, LayerStore: s, ParserRegistry: reg, RepoRoots: []string{repo.Dir}, Logger: func(string, ...any) {}})
	if e = indexer.SyncFiles(ctx, idx, []string{repo.Dir}, t.TempDir(), false, "main"); e != nil {
		t.Fatal(e)
	}
	view, e := s.WithDirtyLayers(ctx, []string{repo.Dir})
	if e != nil {
		t.Fatal(e)
	}
	return WithView(ctx, []string{repo.Dir}, ""), view
}
func execute(t *testing.T, ctx context.Context, s graph.Store, name string, r Request) (Result, string) {
	t.Helper()
	v, ok := Lookup(name)
	if !ok {
		t.Fatal("missing verb", name)
	}
	b, e := json.Marshal(r)
	if e != nil {
		t.Fatal(e)
	}
	data, e := v.Handle(ctx, s, b)
	if e != nil {
		t.Fatal(e)
	}
	var result Result
	if e = json.Unmarshal(data, &result); e != nil {
		t.Fatal(e)
	}
	var out bytes.Buffer
	if e = renderPayload(&out, data, r); e != nil {
		t.Fatal(e)
	}
	return result, out.String()
}
func TestSynthrepoGoldens(t *testing.T) {
	ctx, s := synthFixture(t)
	for _, tc := range []struct {
		name, target string
		body         bool
	}{{"def", "Target", true}, {"outline", "example.go", false}, {"explain", "Target", false}, {"pkg", "sample", false}, {"tests", "Target", false}} {
		t.Run(tc.name, func(t *testing.T) {
			_, got := execute(t, ctx, s, tc.name, Request{Target: tc.target, Body: tc.body, Budget: 8000})
			want, e := os.ReadFile(filepath.Join("testdata", tc.name+".golden"))
			if e != nil {
				t.Fatalf("golden unavailable: %v\nACTUAL:\n%s", e, got)
			}
			if got != string(want) {
				t.Fatalf("golden differs\nACTUAL:\n%s\nEXPECTED:\n%s", got, want)
			}
		})
	}
}
func TestDefinitionAmbiguityLimitAndSource(t *testing.T) {
	ctx, s := synthFixture(t)
	view := ctx.Value(viewKey{}).(View)
	result, text := execute(t, ctx, s, "def", Request{Target: "Target", Body: true})
	if len(result.Entries[0].Definitions[0].Body) != 3 || !strings.Contains(text, "return helper(n) + 1") {
		t.Fatalf("body missing: %s %+v", text, result)
	}
	if e := os.WriteFile(filepath.Join(view.Roots[0], "example.go"), []byte(strings.ReplaceAll(sampleSource, "+ 1", "+ 99")), 0600); e != nil {
		t.Fatal(e)
	}
	_, text = execute(t, ctx, s, "def", Request{Target: "Target", Body: true})
	if !strings.Contains(text, "source differs") || strings.Contains(text, "+ 99") {
		t.Fatal(text)
	}
	m := memstore.New()
	for _, path := range []string{"a.go", "b.go"} {
		if e := m.AddNode(ctx, &graph.Node{ID: path, Type: graph.NodeFunction, Name: "Same", FilePath: path, Line: 1, EndLine: 3}); e != nil {
			t.Fatal(e)
		}
	}
	got, _ := execute(t, ctx, m, "def", Request{Target: "Same", Body: true, Limit: 1})
	if got.Entries[0].Omitted != 1 || len(got.Entries[0].Definitions[0].Body) != 0 {
		t.Fatal(got)
	}
	got, _ = execute(t, ctx, m, "def", Request{Target: "Same", In: "b.go"})
	if len(got.Entries[0].Definitions) != 1 || got.Entries[0].Definitions[0].Node.FilePath != "b.go" {
		t.Fatal(got)
	}
}
func TestRegistryAdaptersAndStamp(t *testing.T) {
	ctx, s := synthFixture(t)
	dispatch := func(c context.Context, op string, payload json.RawMessage) (json.RawMessage, error) {
		v, ok := Lookup(op)
		if !ok {
			t.Fatal(op)
		}
		return v.Handle(ctx, s, payload)
	}
	commands := Commands(dispatch)
	tools := Tools(dispatch)
	for i, c := range commands {
		switch c.Name() {
		case "def", "outline", "explain", "pkg", "tests":
		default:
			continue
		}
		c.SetArgs([]string{"Target", "--json"})
		var out bytes.Buffer
		c.SetOut(&out)
		if e := c.ExecuteContext(ctx); e != nil {
			t.Fatal(e)
		}
		if !json.Valid(out.Bytes()) {
			t.Fatal(out.String())
		}
		text, ok := tools[i].Execute(ctx, map[string]any{"target": "Target", "json": true})
		if !ok || !json.Valid([]byte(text)) {
			t.Fatal(text)
		}
	}
	raw, e := Stamp("def", json.RawMessage(`{"entries":[]}`), "branch", 7, 2)
	if e != nil {
		t.Fatal(e)
	}
	var r Result
	_ = json.Unmarshal(raw, &r)
	if r.Generation != 7 || r.View != "branch" || r.PendingEmbeddings != 2 {
		t.Fatal(r)
	}
	if _, e = Stamp("def", json.RawMessage(`null`), "", 0, 0); e == nil {
		t.Fatal("accepted null")
	}
}
func TestPackageFallbackAndTestHeuristics(t *testing.T) {
	s := memstore.New()
	ctx := context.Background()
	nodes := []*graph.Node{{ID: "fn", Type: graph.NodeFunction, Name: "handle", FilePath: "svc/api.py", Language: "python", Exported: true, Signature: "def handle():"}, {ID: "test", Type: graph.NodeTestFunction, Name: "test_handle", FilePath: "svc/test_api.py", Language: "python"}}
	for _, n := range nodes {
		if e := s.AddNode(ctx, n); e != nil {
			t.Fatal(e)
		}
	}
	r, text := execute(t, ctx, s, "pkg", Request{Target: "svc"})
	if len(r.Entries[0].Packages) != 1 || !r.Entries[0].Packages[0].Computed || !strings.Contains(text, "def handle()") {
		t.Fatal(text)
	}
	r, text = execute(t, ctx, s, "tests", Request{Target: "handle"})
	if len(r.Entries[0].Sections[0].Hits) != 1 || r.Entries[0].Sections[0].Hits[0].Confidence != "low" {
		t.Fatal(text)
	}
}

func TestLongBodyHeadTailAndFileInventory(t *testing.T) {
	root := t.TempDir()
	data := strings.Repeat("line\n", 100)
	if e := os.WriteFile(filepath.Join(root, "long.go"), []byte(data), 0600); e != nil {
		t.Fatal(e)
	}
	ctx := WithView(context.Background(), []string{root}, "")
	s := memstore.New()
	for _, n := range []*graph.Node{{ID: "file", Type: graph.NodeFile, FilePath: "long.go", Properties: map[string]string{graph.PropContentHash: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(data)))}}, {ID: "fn", Name: "Long", Type: graph.NodeFunction, FilePath: "long.go", Line: 1, EndLine: 100}} {
		if e := s.AddNode(ctx, n); e != nil {
			t.Fatal(e)
		}
	}
	r, text := execute(t, ctx, s, "def", Request{Target: "Long", Body: true, Budget: 8000})
	d := r.Entries[0].Definitions[0]
	if len(d.Body) != 80 || d.BodyOmitted != 20 || d.Body[39].Line != 40 || d.Body[40].Line != 61 || !strings.Contains(text, "20 body lines omitted") {
		t.Fatal(text)
	}
	for i := 0; i < 8; i++ {
		n := &graph.Node{ID: fmt.Sprint(i), Type: graph.NodeFunction, Name: "Same", FilePath: fmt.Sprintf("dir%d/a.go", i), Line: 1}
		if e := s.AddNode(ctx, n); e != nil {
			t.Fatal(e)
		}
	}
	_, text = execute(t, ctx, s, "def", Request{Target: "Same", Limit: 1, Budget: 250})
	for i := 0; i < 8; i++ {
		if !strings.Contains(text, fmt.Sprintf("dir%d/a.go", i)) {
			t.Fatalf("file lost: %s", text)
		}
	}
}

func TestStoredCardCanonicalOwnerAndSummaryFreshness(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	owner := &graph.Node{ID: "z", Name: "p", Package: "p", Type: graph.NodePackage, FilePath: "pkg/z.go", Language: "go", Properties: map[string]string{}}
	nodes := []*graph.Node{owner, {ID: "a", Name: "p", Package: "p", Type: graph.NodePackage, FilePath: "pkg/a.go", Language: "go", Properties: map[string]string{"summary_owner": "z"}}, {ID: "fn", Name: "Run", QualifiedName: "p.Run", Package: "p", Type: graph.NodeFunction, FilePath: "pkg/a.go", Exported: true, Signature: "func Run()"}, {ID: "file", Type: graph.NodeFile, FilePath: "pkg/a.go", Properties: map[string]string{graph.PropContentHash: "new"}}}
	card := cards.BuildPackageCard(nodes, "", nil)
	b, _ := json.Marshal(card)
	owner.Properties["package_card"] = string(b)
	owner.Properties["summary_text"] = "Runs the package."
	owner.Properties["summary_surface_digest"] = card.SurfaceDigest()
	owner.Properties["summary_body_digest"] = card.BodyDigest()
	for _, n := range nodes {
		if e := s.AddNode(ctx, n); e != nil {
			t.Fatal(e)
		}
	}
	if e := s.AddNode(ctx, &graph.Node{ID: "mod", Type: graph.NodeService, Name: "example.test/mod", FilePath: "go.mod"}); e != nil {
		t.Fatal(e)
	}
	r, text := execute(t, ctx, s, "pkg", Request{Target: "example.test/mod/pkg"})
	p := r.Entries[0].Packages[0]
	if p.Node.ID != "z" || p.Computed || p.Stale || !strings.Contains(text, "Runs the package.") {
		t.Fatal(text, p)
	}
	owner.Properties["summary_body_digest"] = "old"
	if e := s.UpdateNode(ctx, owner); e != nil {
		t.Fatal(e)
	}
	r, text = execute(t, ctx, s, "pkg", Request{Target: "p"})
	if !r.Entries[0].Packages[0].Stale || !strings.Contains(text, "[stale]") {
		t.Fatal(text)
	}
}
