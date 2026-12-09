package synthrepo_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/parser/manifest"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestGoCallSiteResolutionAndReferencePositions(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	registry := parser.NewRegistry()
	registry.Register(golang.NewParser())
	registry.Register(manifest.NewParser())
	idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: s, ParserRegistry: registry, RepoRoots: []string{root}, Logger: func(string, ...any) {}})
	files, expected := synthrepo.GoRelationsFixture()
	var paths []string
	for path, body := range files {
		full := filepath.Join(root, path)
		if err = os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(full, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if err = idx.IndexFile(ctx, full); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	if err = linker.NewLinker(s, nil, nil, false).RunScoped(ctx, paths); err != nil {
		t.Fatal(err)
	}
	// Compare every expected concrete call position, excluding separately
	// labelled name-only evidence from precision/recall of resolved calls.
	queries := map[string]bool{}
	want := map[string]bool{}
	got := map[string]bool{}
	for _, site := range expected {
		want[site.Target+"@"+site.File+":"+fmt.Sprint(site.Line)] = true
		queries[site.Target] = true
	}
	for target := range queries {
		name := target
		if !strings.Contains(name, ".") {
			name = "api." + name
		}
		result, e := search.Symbols(ctx, s, search.SymbolRequest{Method: "callers", Name: name, Limit: 200})
		if e != nil {
			t.Fatal(e)
		}
		for _, hit := range result.Results {
			if !hit.Resolved {
				continue
			}
			for _, line := range hit.Lines {
				got[target+"@"+hit.FilePath+":"+fmt.Sprint(line)] = true
			}
		}
	}
	if len(got) != len(want) {
		t.Fatalf("resolved site count: got=%v want=%v", got, want)
	}
	for site := range want {
		if !got[site] {
			t.Fatalf("missing known call-site %s (got %v)", site, got)
		}
	}
	nodes, err := s.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeFunction, NamePattern: "Collision"})
	if err != nil || len(nodes) != 1 {
		t.Fatal(err)
	}
	edges, err := s.GetEdges(ctx, nodes[0].ID, graph.EdgeCalls)
	if err != nil || len(edges) != 0 {
		t.Fatalf("package-name collision linked another directory: %+v %v", edges, err)
	}
	result, err := search.Symbols(ctx, s, search.SymbolRequest{Method: "callers", Name: "api.Target", Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	resolved, unknown := 0, 0
	for _, h := range result.Results {
		if h.Resolved {
			resolved++
			if h.FilePath != "client/use.go" || h.Name != "Run" || len(h.Lines) != 2 || h.Lines[0] != 4 || h.Lines[1] != 5 || h.Confidence != "static" {
				t.Fatalf("static caller %+v", h)
			}
		} else if h.Via == "name-only" {
			unknown++
		}
	}
	if resolved != 1 || unknown != 1 {
		t.Fatalf("static vs unknown: %+v", result)
	}
	refs, err := search.Symbols(ctx, s, search.SymbolRequest{Method: "refs", Name: "api.Target", Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	lines := map[int]bool{}
	for _, h := range refs.Results {
		if h.Type == graph.NodePackage || h.Line == 1 {
			t.Fatalf("package-clause reference %+v", h)
		}
		if h.FilePath == "client/use.go" {
			lines[h.Line] = true
		}
	}
	for _, line := range []int{4, 5, 11} {
		if !lines[line] {
			t.Fatalf("missing reference line %d: %+v", line, refs)
		}
	}
	methods, err := s.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeMethod, NamePattern: "M"})
	if err != nil || len(methods) != 1 {
		t.Fatalf("methods %+v %v", methods, err)
	}
	callers, err := s.GetEdges(ctx, methods[0].ID, graph.EdgeCalls)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, edge := range callers {
		for _, line := range strings.Split(edge.Properties["lines"], ",") {
			seen[line] = true
		}
	}
	for _, line := range []string{"6", "7", "9"} {
		if !seen[line] {
			data, _ := json.Marshal(callers)
			t.Fatalf("missing typed/dispatch call %s: %s", line, data)
		}
	}
}

func TestGoDispatchCapAndExternalDependency(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	registry := parser.NewRegistry()
	registry.Register(golang.NewParser())
	registry.Register(manifest.NewParser())
	idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: s, ParserRegistry: registry, RepoRoots: []string{root}, Logger: func(string, ...any) {}})
	source := "package p\nimport \"os\"\ntype I interface{ M() }\n"
	for i := 0; i < 53; i++ {
		source += fmt.Sprintf("type T%d struct{}\nfunc (T%d) M() {}\n", i, i)
	}
	source += "func Caller(i I){ i.M(); os.Getenv(\"KEY\") }\n"
	for file, body := range map[string]string{"go.mod": "module example.test/cap\n\ngo 1.27.0\n", "cap.go": source} {
		full := filepath.Join(root, file)
		if err = os.WriteFile(full, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if err = idx.IndexFile(ctx, full); err != nil {
			t.Fatal(err)
		}
	}
	if err = linker.NewLinker(s, nil, nil, false).RunScoped(ctx, []string{"go.mod", "cap.go"}); err != nil {
		t.Fatal(err)
	}
	callers, err := s.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeFunction, NamePattern: "Caller"})
	if err != nil || len(callers) != 1 {
		t.Fatal(err)
	}
	edges, err := s.GetEdges(ctx, callers[0].ID, graph.EdgeCalls)
	if err != nil {
		t.Fatal(err)
	}
	dispatch := 0
	for _, edge := range edges {
		if edge.Properties["kind"] == "dispatch" {
			dispatch++
			if edge.Properties["dispatch_truncated"] != "true" {
				t.Fatal("missing dispatch truncation marker")
			}
		}
	}
	if dispatch != 50 {
		t.Fatalf("dispatch count=%d want=50", dispatch)
	}
	external, err := search.Symbols(ctx, s, search.SymbolRequest{Method: "callers", Name: "os.Getenv"})
	if err != nil || len(external.Results) != 1 || !external.Results[0].Resolved || len(external.Results[0].Lines) != 1 {
		t.Fatalf("external dependency caller lost: %+v %v", external, err)
	}
}

func TestGoInterfaceDispatchIncludesPromotedMethods(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	registry := parser.NewRegistry()
	registry.Register(golang.NewParser())
	registry.Register(manifest.NewParser())
	idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: s, ParserRegistry: registry, RepoRoots: []string{root}, Logger: func(string, ...any) {}})
	for file, body := range map[string]string{
		"go.mod":        "module example.test/promoted\n\ngo 1.27.0\n",
		"api/api.go":    "package api\ntype I interface {M(); N()}\n",
		"impl/impl.go":  "package impl\nimport \"example.test/promoted/api\"\ntype Wrapped struct{api.I}\nfunc (*Wrapped) M(){}\n",
		"client/use.go": "package client\nimport \"example.test/promoted/api\"\nfunc Caller(x api.I){\n x.M()\n}\n",
	} {
		full := filepath.Join(root, file)
		if err = os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(full, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if err = idx.IndexFile(ctx, full); err != nil {
			t.Fatal(err)
		}
	}
	resolver, err := linker.NewResolver(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	edges, err := resolver.ResolveFile(ctx, "client/use.go")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, edge := range edges {
		if edge.Type != graph.EdgeCalls || edge.Properties["kind"] != "dispatch" {
			continue
		}
		target, e := s.GetNode(ctx, edge.TargetID)
		if e != nil {
			t.Fatal(e)
		}
		if target.QualifiedName == "Wrapped.M" && edge.Properties["lines"] == "4" {
			found = true
		}
	}
	if !found {
		data, _ := json.Marshal(edges)
		t.Fatalf("embedded interface methods dropped implementor: %s", data)
	}
}

func TestAnonymousInterfaceDispatchKeepsQualifiedAndSliceParameters(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	registry := parser.NewRegistry()
	registry.Register(golang.NewParser())
	idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: s, ParserRegistry: registry, RepoRoots: []string{root}, Logger: func(string, ...any) {}})
	source := "package p\nimport \"context\"\ntype T struct{}\nfunc(T) M(context.Context, []int){}\nfunc Caller(x interface { M(context.Context, []int) }){\n x.M(nil,nil)\n}\n"
	full := filepath.Join(root, "anon.go")
	if err = os.WriteFile(full, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	if err = idx.IndexFile(ctx, full); err != nil {
		t.Fatal(err)
	}
	resolver, err := linker.NewResolver(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	edges, err := resolver.ResolveFile(ctx, "anon.go")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, edge := range edges {
		if edge.Type == graph.EdgeCalls && edge.Properties["confidence"] == "dispatch" && edge.Properties["lines"] == "6" {
			found = true
		}
	}
	if !found {
		data, _ := json.Marshal(edges)
		t.Fatalf("anonymous signature was truncated: %s", data)
	}
}
