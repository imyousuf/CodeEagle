package synthrepo_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/manifest"
	"github.com/imyousuf/CodeEagle/internal/parser/python"
	"github.com/imyousuf/CodeEagle/internal/parser/typescript"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func TestScriptModuleCalls(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	registry := parser.NewRegistry()
	registry.Register(python.NewParser())
	registry.Register(typescript.NewParser())
	registry.Register(manifest.NewParser())
	idx := indexer.NewIndexer(indexer.IndexerConfig{GraphStore: s, ParserRegistry: registry, RepoRoots: []string{root}, Logger: func(string, ...any) {}})
	var paths []string
	for file, body := range synthrepo.ScriptRelationsFixture() {
		full := filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if err := idx.IndexFile(ctx, full); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, file)
	}
	if err := linker.NewLinker(s, nil, nil, false).RunScoped(ctx, paths); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		target, file, source string
		lines                []int
	}{
		{"target", "a/pkg/impl.py", "a/main.py", []int{4, 8}},
		{"target", "b/pkg/impl.py", "b/main.py", []int{3}},
		{"send", "a/pkg/impl.py", "a/main.py", []int{5, 7}},
		{"Worker", "a/pkg/impl.py", "a/main.py", []int{6}},
		{"send_external", "b/remote.py", "b/local.py", []int{3}},
		{"target", "web/src/lib.ts", "web/src/app.tsx", []int{4}},
		{"Client", "web/src/lib.ts", "web/src/app.tsx", []int{5}},
		{"send", "web/src/lib.ts", "web/src/app.tsx", []int{6, 7}},
	} {
		ns, err := s.QueryNodes(ctx, graph.NodeFilter{FilePath: tt.file, NamePattern: tt.target})
		if err != nil || len(ns) != 1 {
			t.Fatalf("target %s: %v %v", tt.target, ns, err)
		}
		r, err := search.Symbols(ctx, s, search.SymbolRequest{Method: "callers", Name: ns[0].ID, Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		var got []int
		for _, h := range r.Results {
			if h.Resolved {
				if h.FilePath != tt.source {
					t.Fatalf("cross-service false positive %+v", h)
				}
				got = append(got, h.Lines...)
			}
		}
		sort.Ints(got)
		if len(got) != len(tt.lines) {
			t.Fatalf("%s %s got %v want %v; hits=%+v", tt.file, tt.target, got, tt.lines, r.Results)
		}
		for i := range got {
			if got[i] != tt.lines[i] {
				t.Fatalf("positions %v want %v", got, tt.lines)
			}
		}
	}
	comp, err := s.QueryNodes(ctx, graph.NodeFilter{FilePath: "web/src/Comp.tsx", NamePattern: "Comp"})
	if err != nil || len(comp) != 1 {
		t.Fatalf("Comp %v %v", comp, err)
	}
	refs, err := search.Symbols(ctx, s, search.SymbolRequest{Method: "refs", Name: comp[0].ID, Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, h := range refs.Results {
		if h.Resolved && h.FilePath == "web/src/app.tsx" && h.Line == 8 && h.Kind == "jsx" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing JSX ref %+v", refs.Results)
	}
	ambiguous, err := search.Symbols(ctx, s, search.SymbolRequest{Method: "callers", Name: "target", Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	low := 0
	for _, h := range ambiguous.Results {
		if h.FilePath == "loose/client.py" {
			if h.Resolved || h.Confidence != "low" || h.Via != "name-only" {
				t.Fatalf("ambiguity counted resolved %+v", h)
			}
			low++
		}
	}
	if low < 2 {
		t.Fatalf("missing ambiguous alternatives %+v", ambiguous.Results)
	}
	external, err := search.Symbols(ctx, s, search.SymbolRequest{Method: "callers", Name: "send_external", Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	seenExternal := map[string]bool{}
	for _, h := range external.Results {
		if h.FilePath == "a/external.py" || h.FilePath == "loose/unique.py" || h.FilePath == "a/reexport_external.py" {
			if h.Resolved || h.Confidence != "low" || h.Via != "name-only" {
				t.Fatalf("foreign import counted resolved: %+v", h)
			}
			seenExternal[h.FilePath] = true
		}
	}
	if len(seenExternal) != 3 {
		t.Fatalf("foreign name-only evidence lost: %+v", external.Results)
	}
	// Publish real cached artifacts as a sparse layer. Both languages must
	// resolve new imports against unchanged main definitions at read time.
	m := layers.Manifest{Metadata: layers.Metadata{Scope: "branch", RepositoryID: "scripts"}, Files: map[string]layers.File{}}
	for file, body := range map[string]string{"a/branch.py": "from pkg import public\ndef added():\n    public()\n", "web/src/branch.ts": "import { target } from '@/lib';\nfunction added() { target(); }\n", "a/foreign_branch.py": "from remote import send_external\ndef added():\n    send_external()\n"} {
		p, ok := registry.ParserForFile(file)
		if !ok {
			t.Fatal(file)
		}
		f := layers.File{Blob: fmt.Sprintf("%x", sha256.Sum256([]byte(body))), ParserVersion: parser.ClassifiedVersion(p.Language()), ConfigHash: "cfg"}
		m.Files[file] = f
		if _, _, err := s.LayerStorage().Cache().Parse(ctx, layers.CacheKey(m.Metadata, file, f), p, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := layers.NewStore(s.LayerStorage()).Replace(ctx, m, 0); err != nil {
		t.Fatal(err)
	}
	view := s.View("branch", []string{"branch", "main"})
	// Exercise the layer edge API directly: search's positioned-reference
	// fallback can otherwise hide a missing TS call in the lazy edge cache.
	for _, tt := range []struct{ targetFile, sourceFile string }{
		{"web/src/lib.ts", "web/src/branch.ts"},
		{"a/pkg/impl.py", "a/branch.py"},
	} {
		ns, err := view.QueryNodes(ctx, graph.NodeFilter{FilePath: tt.targetFile, NamePattern: "target"})
		if err != nil || len(ns) != 1 {
			t.Fatalf("layer target %s: %v %v", tt.targetFile, ns, err)
		}
		edges, err := view.GetEdges(ctx, ns[0].ID, graph.EdgeCalls)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range edges {
			if e.TargetID != ns[0].ID {
				continue
			}
			source, err := view.GetNode(ctx, e.SourceID)
			if err == nil && source.FilePath == tt.sourceFile {
				found = true
			}
		}
		if !found {
			t.Fatalf("layer edge API omitted %s -> %s", tt.sourceFile, tt.targetFile)
		}
	}
	for _, file := range []string{"a/branch.py", "web/src/branch.ts"} {
		r, err := search.Symbols(ctx, view, search.SymbolRequest{Method: "callers", Name: "target", Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, h := range r.Results {
			if h.Resolved && h.FilePath == file {
				found = true
			}
		}
		if !found {
			t.Fatalf("branch import not resolved %s: %+v", file, r.Results)
		}
	}
	branchExternal, err := search.Symbols(ctx, view, search.SymbolRequest{Method: "callers", Name: "send_external", Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, h := range branchExternal.Results {
		if h.FilePath == "a/foreign_branch.py" {
			if h.Resolved || h.Confidence != "low" || h.Via != "name-only" {
				t.Fatalf("branch foreign import counted resolved: %+v", h)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("missing branch foreign evidence: %+v", branchExternal.Results)
	}
}
