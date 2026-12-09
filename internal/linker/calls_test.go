package linker

import (
	"context"
	"reflect"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/parser/manifest"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestScriptModuleResolution(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	var nodes []*graph.Node
	for _, file := range []string{"a/lib.py", "b/lib.py", "a/pkg/lib.py", "web/src/lib.ts", "web/nested/local/lib.tsx", "web/src/components/index.tsx", "web/src/plain.js"} {
		lang := "typescript"
		if len(file) > 3 && file[len(file)-3:] == ".py" {
			lang = "python"
		}
		nodes = append(nodes, &graph.Node{ID: file, Type: graph.NodeModule, Name: file, FilePath: file, Language: lang})
	}
	for _, file := range []string{"a/setup.py", "b/requirements-dev.txt"} {
		nodes = append(nodes, &graph.Node{ID: file, Type: graph.NodeFile, FilePath: file})
	}
	nodes = append(nodes,
		&graph.Node{ID: "web-config", Type: manifest.NodeTSConfig, FilePath: "web/tsconfig.json", Properties: map[string]string{"base_url": ".", "paths": `{"@/*":["src/*"]}`}},
		&graph.Node{ID: "nested-config", Type: manifest.NodeTSConfig, FilePath: "web/nested/tsconfig.json", Properties: map[string]string{"base_url": "local", "paths": `{"@/*":["*"]}`}},
	)
	addNodes(t, store, nodes...)
	g := newScriptRelations(ctx, store, nodes)
	for _, tt := range []struct {
		file, spec string
		python     bool
		want       []string
	}{
		{"a/pkg/client.py", ".lib", true, []string{"a/pkg/lib.py"}},
		{"a/pkg/client.py", "..lib", true, []string{"a/lib.py"}},
		{"a/pkg/client.py", "lib", true, []string{"a/lib.py"}},
		{"loose/client.py", "lib", true, []string{"a/lib.py", "b/lib.py"}},
		{"web/src/app.tsx", "@/lib", false, []string{"web/src/lib.ts"}},
		{"web/nested/app.tsx", "@/lib", false, []string{"web/nested/local/lib.tsx"}},
		{"web/src/app.tsx", "./lib.js", false, []string{"web/src/lib.ts"}},
		{"web/src/app.tsx", "./components", false, []string{"web/src/components/index.tsx"}},
		{"web/src/app.tsx", "./plain", false, []string{"web/src/plain.js"}},
		{"web/src/app.tsx", "external-package", false, nil},
	} {
		t.Run(tt.file+"/"+tt.spec, func(t *testing.T) {
			resolve := g.tsModules
			if tt.python {
				resolve = g.pythonModules
			}
			got, err := resolve(tt.file, tt.spec)
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("modules = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

func TestPythonNestedServiceModuleIndex(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	nodes := []*graph.Node{
		{ID: "root", Type: graph.NodeService, FilePath: "pyproject.toml", Properties: map[string]string{"ecosystem": "python"}},
		{ID: "nested", Type: graph.NodeService, FilePath: "src/pyproject.toml", Properties: map[string]string{"ecosystem": "python"}},
		{ID: "lib", Type: graph.NodeModule, FilePath: "src/lib.py", Language: "python"},
	}
	addNodes(t, store, nodes...)
	g := newScriptRelations(ctx, store, nodes)
	for _, tt := range []struct{ file, module string }{
		{"main.py", "src.lib"}, // enclosing root's dotted import
		{"main.py", "lib"},     // enclosing root's src layout
		{"src/main.py", "lib"}, // nested service's own module
		{"other/main.py", "lib"},
	} {
		got, err := g.pythonModules(tt.file, tt.module)
		if err != nil || !reflect.DeepEqual(got, []string{"src/lib.py"}) {
			t.Fatalf("%s %s = %v, %v", tt.file, tt.module, got, err)
		}
	}
}

func TestScriptModuleIndexIncludesUnloadedJavaScript(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	caller := &graph.Node{ID: "caller", Type: graph.NodeFunction, Name: "run", FilePath: "web/app.ts", Language: "typescript"}
	module := &graph.Node{ID: "js", Type: graph.NodeModule, FilePath: "web/lib.js", Language: "javascript"}
	target := &graph.Node{ID: "target", Type: graph.NodeFunction, Name: "target", FilePath: "web/lib.js", Language: "javascript", Exported: true}
	addNodes(t, store, caller, module, target)
	es, err := resolveScriptSites(ctx, store, []*graph.Node{caller}, []FileIndexEntry{{FilePath: caller.FilePath, NodeID: caller.ID, Kind: "call", Name: "target", QualKind: "import", ImportPath: "./lib", Line: 3}})
	if err != nil || len(es) != 1 || es[0].TargetID != target.ID {
		t.Fatalf("JS import edges=%+v err=%v", es, err)
	}
}

func TestPythonForeignModuleCandidatesStayLowConfidence(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	nodes := []*graph.Node{
		{ID: "a", Type: graph.NodeService, FilePath: "a/pyproject.toml", Properties: map[string]string{"ecosystem": "python"}},
		{ID: "b", Type: graph.NodeService, FilePath: "b/pyproject.toml", Properties: map[string]string{"ecosystem": "python"}},
		{ID: "module", Type: graph.NodeModule, FilePath: "b/remote.py", Language: "python"},
		{ID: "target", Type: graph.NodeFunction, Name: "send", FilePath: "b/remote.py", Language: "python"},
	}
	for _, tt := range []struct{ file, confidence string }{
		{"a/client.py", "low"},
		{"loose/client.py", "low"},
		{"b/client.py", "static"},
	} {
		t.Run(tt.file, func(t *testing.T) {
			caller := &graph.Node{ID: tt.file, Type: graph.NodeFunction, Name: "run", FilePath: tt.file, Language: "python"}
			all := append(append([]*graph.Node{}, nodes...), caller)
			addNodes(t, store, all...)
			es, err := resolveScriptSites(ctx, store, all, []FileIndexEntry{{NodeID: caller.ID, FilePath: caller.FilePath, Kind: "call", Name: "send", ImportPath: "remote", QualKind: "import", Line: 3}})
			if err != nil || len(es) != 1 {
				t.Fatalf("edges=%+v err=%v", es, err)
			}
			if es[0].TargetID != "target" || es[0].Properties["confidence"] != tt.confidence {
				t.Fatalf("foreign module evidence: %+v", es[0])
			}
		})
	}
}

func TestLinkCalls_CrossFileResolution(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	// Set up two Go functions in different files of the same package.
	// "ParseFile" calls "ExtractDocument" (cross-file, same package).
	caller := &graph.Node{
		ID:       graph.NewNodeID(string(graph.NodeMethod), "internal/parser/generic/parser.go", "GenericParser.ParseFile"),
		Type:     graph.NodeMethod,
		Name:     "ParseFile",
		FilePath: "internal/parser/generic/parser.go",
		Package:  "generic",
		Language: "go",
		Properties: map[string]string{
			"receiver":         "GenericParser",
			"unresolved_calls": "ExtractDocument,detectMIMEType",
		},
	}
	target1 := &graph.Node{
		ID:       graph.NewNodeID(string(graph.NodeFunction), "internal/parser/generic/document.go", "ExtractDocument"),
		Type:     graph.NodeFunction,
		Name:     "ExtractDocument",
		FilePath: "internal/parser/generic/document.go",
		Package:  "generic",
		Language: "go",
		Exported: true,
	}
	target2 := &graph.Node{
		ID:       graph.NewNodeID(string(graph.NodeFunction), "internal/parser/generic/parser.go", "detectMIMEType"),
		Type:     graph.NodeFunction,
		Name:     "detectMIMEType",
		FilePath: "internal/parser/generic/parser.go", // same file — should NOT be linked
		Package:  "generic",
		Language: "go",
	}

	addNodes(t, store, caller, target1, target2)

	linker := NewLinker(store, nil, nil, false)
	count, err := linker.linkCalls(ctx)
	if err != nil {
		t.Fatalf("linkCalls: %v", err)
	}

	// Should resolve ExtractDocument (cross-file) but not detectMIMEType (same file).
	if count != 1 {
		t.Errorf("expected 1 linked call, got %d", count)
	}

	// Verify the edge was created.
	edges, err := store.GetEdges(ctx, target1.ID, graph.EdgeCalls)
	if err != nil {
		t.Fatalf("GetEdges: %v", err)
	}
	found := false
	for _, e := range edges {
		if e.SourceID == caller.ID && e.TargetID == target1.ID {
			found = true
			if e.Properties["kind"] != "cross_file" {
				t.Errorf("expected kind=cross_file, got %q", e.Properties["kind"])
			}
		}
	}
	if !found {
		t.Error("expected Calls edge from ParseFile to ExtractDocument")
	}

	// Verify unresolved_calls property was cleared on caller.
	updatedCaller, err := store.GetNode(ctx, caller.ID)
	if err != nil {
		t.Fatalf("GetNode: %v", err)
	}
	if v, ok := updatedCaller.Properties["unresolved_calls"]; ok {
		t.Errorf("expected unresolved_calls to be cleared, got %q", v)
	}
}

func TestLinkCalls_NoMatch(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	// Function with unresolved call to a name that doesn't exist in the package.
	caller := &graph.Node{
		ID:       graph.NewNodeID(string(graph.NodeFunction), "pkg/foo.go", "DoWork"),
		Type:     graph.NodeFunction,
		Name:     "DoWork",
		FilePath: "pkg/foo.go",
		Package:  "foo",
		Language: "go",
		Properties: map[string]string{
			"unresolved_calls": "nonExistentFunc",
		},
	}

	addNodes(t, store, caller)

	linker := NewLinker(store, nil, nil, false)
	count, err := linker.linkCalls(ctx)
	if err != nil {
		t.Fatalf("linkCalls: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 linked calls, got %d", count)
	}
}

func TestLinkCalls_MultipleTargets_PreferSameDir(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	caller := &graph.Node{
		ID:       graph.NewNodeID(string(graph.NodeFunction), "internal/parser/generic/parser.go", "doStuff"),
		Type:     graph.NodeFunction,
		Name:     "doStuff",
		FilePath: "internal/parser/generic/parser.go",
		Package:  "generic",
		Language: "go",
		Properties: map[string]string{
			"unresolved_calls": "helperFunc",
		},
	}
	// Target in same directory (preferred).
	sameDir := &graph.Node{
		ID:       graph.NewNodeID(string(graph.NodeFunction), "internal/parser/generic/helpers.go", "helperFunc"),
		Type:     graph.NodeFunction,
		Name:     "helperFunc",
		FilePath: "internal/parser/generic/helpers.go",
		Package:  "generic",
		Language: "go",
	}
	// Target in different directory but same package (unlikely but possible with test setup).
	diffDir := &graph.Node{
		ID:       graph.NewNodeID(string(graph.NodeFunction), "internal/other/generic/utils.go", "helperFunc"),
		Type:     graph.NodeFunction,
		Name:     "helperFunc",
		FilePath: "internal/other/generic/utils.go",
		Package:  "generic",
		Language: "go",
	}

	addNodes(t, store, caller, sameDir, diffDir)

	linker := NewLinker(store, nil, nil, false)
	count, err := linker.linkCalls(ctx)
	if err != nil {
		t.Fatalf("linkCalls: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 linked call, got %d", count)
	}

	// Verify it linked to the same-directory target.
	edges, err := store.GetEdges(ctx, sameDir.ID, graph.EdgeCalls)
	if err != nil {
		t.Fatalf("GetEdges: %v", err)
	}
	found := false
	for _, e := range edges {
		if e.SourceID == caller.ID && e.TargetID == sameDir.ID {
			found = true
		}
	}
	if !found {
		t.Error("expected Calls edge to same-directory target")
	}
}

func TestLinkCalls_SkipsNonGo(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	// Python function with unresolved_calls — should be ignored.
	pyFunc := &graph.Node{
		ID:       graph.NewNodeID(string(graph.NodeFunction), "src/app.py", "process"),
		Type:     graph.NodeFunction,
		Name:     "process",
		FilePath: "src/app.py",
		Package:  "app",
		Language: "python",
		Properties: map[string]string{
			"unresolved_calls": "helper",
		},
	}
	pyTarget := &graph.Node{
		ID:       graph.NewNodeID(string(graph.NodeFunction), "src/utils.py", "helper"),
		Type:     graph.NodeFunction,
		Name:     "helper",
		FilePath: "src/utils.py",
		Package:  "app",
		Language: "python",
	}

	addNodes(t, store, pyFunc, pyTarget)

	linker := NewLinker(store, nil, nil, false)
	count, err := linker.linkCalls(ctx)
	if err != nil {
		t.Fatalf("linkCalls: %v", err)
	}
	// Only queries Go nodes, so Python should be skipped.
	if count != 0 {
		t.Errorf("expected 0 linked calls for Python, got %d", count)
	}
}

func TestPickCallTarget(t *testing.T) {
	caller := &graph.Node{
		FilePath: "internal/parser/generic/parser.go",
	}

	t.Run("single different-file candidate", func(t *testing.T) {
		target := &graph.Node{
			ID:       "target1",
			FilePath: "internal/parser/generic/document.go",
		}
		got := pickCallTarget(caller, []*graph.Node{target})
		if got != target {
			t.Error("expected target to be selected")
		}
	})

	t.Run("same-file only returns nil", func(t *testing.T) {
		sameFile := &graph.Node{
			ID:       "same",
			FilePath: "internal/parser/generic/parser.go",
		}
		got := pickCallTarget(caller, []*graph.Node{sameFile})
		if got != nil {
			t.Error("expected nil for same-file candidate")
		}
	})

	t.Run("prefers same directory", func(t *testing.T) {
		sameDir := &graph.Node{
			ID:       "samedir",
			FilePath: "internal/parser/generic/helpers.go",
		}
		diffDir := &graph.Node{
			ID:       "diffdir",
			FilePath: "internal/other/utils.go",
		}
		got := pickCallTarget(caller, []*graph.Node{diffDir, sameDir})
		if got != sameDir {
			t.Errorf("expected same-directory target, got %v", got)
		}
	})
}
