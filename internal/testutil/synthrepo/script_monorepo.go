package synthrepo

import (
	"fmt"

	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// ScriptMonorepo models cached parser artifacts, avoiding disk and parser time
// in resolution benchmarks. Each package/service has a barrel and an exported
// target, with all other files importing that target through the barrel.
// Defaults used by the benchmark: 50 packages x 400 TS files, 50 services x
// 200 Python files. Configuration/manifest files are additional source owners.
type ScriptMonorepo struct {
	Nodes []*graph.Node
	Paths []string
	Sites map[string][]parser.CallSite
	Calls int
}

func NewScriptMonorepo(packages, tsFiles, pyFiles int) ScriptMonorepo {
	f := ScriptMonorepo{Sites: map[string][]parser.CallSite{}}
	add := func(file, lang, name string) string {
		f.Paths = append(f.Paths, file)
		for _, typ := range []graph.NodeType{graph.NodeFile, graph.NodeModule, graph.NodeFunction} {
			n := &graph.Node{ID: file + ":" + string(typ), Type: typ, Name: name, FilePath: file, Language: lang, Exported: true}
			f.Nodes = append(f.Nodes, n)
		}
		return file + ":" + string(graph.NodeFunction)
	}
	for pkg := 0; pkg < packages; pkg++ {
		ts := fmt.Sprintf("web/p%02d", pkg)
		cfg := ts + "/tsconfig.json"
		f.Paths = append(f.Paths, cfg)
		f.Nodes = append(f.Nodes, &graph.Node{ID: cfg, Type: "TSConfig", FilePath: cfg, Properties: map[string]string{"base_url": ".", "paths": `{"@/*":["src/*"]}`}})
		add(ts+"/src/impl.ts", "typescript", "target")
		barrel := ts + "/src/index.ts"
		add(barrel, "typescript", "barrel")
		f.Sites[barrel] = []parser.CallSite{{Kind: "export_binding", CallerID: barrel + ":Module", Name: "target", Qual: "public", ImportPath: "./impl"}}
		for i := 2; i < tsFiles; i++ {
			file := fmt.Sprintf("%s/src/c%04d.tsx", ts, i)
			caller := add(file, "typescript", "run")
			f.Sites[file] = []parser.CallSite{{CallerID: caller, Name: "public", QualKind: "import", ImportPath: "@/index", IsCall: true, Line: 3, Col: 1}}
			f.Calls++
		}
		py := fmt.Sprintf("backend/s%02d", pkg)
		manifest := py + "/pyproject.toml"
		f.Paths = append(f.Paths, manifest)
		f.Nodes = append(f.Nodes, &graph.Node{ID: manifest, Type: graph.NodeService, FilePath: manifest, Properties: map[string]string{"ecosystem": "python"}})
		add(py+"/lib/impl.py", "python", "target")
		barrel = py + "/lib/__init__.py"
		add(barrel, "python", "barrel")
		f.Sites[barrel] = []parser.CallSite{{Kind: "import_binding", CallerID: barrel + ":Module", Name: "target", Qual: "public", ImportPath: ".impl"}}
		for i := 2; i < pyFiles; i++ {
			file := fmt.Sprintf("%s/c%04d.py", py, i)
			caller := add(file, "python", "run")
			f.Sites[file] = []parser.CallSite{{CallerID: caller, Name: "public", QualKind: "import", ImportPath: "lib", IsCall: true, Line: 3, Col: 1}}
			f.Calls++
		}
	}
	for _, n := range f.Nodes {
		catalog := ""
		switch n.Type {
		case graph.NodeModule:
			catalog = parser.ModuleCatalog
		case graph.NodeService:
			catalog = parser.ServiceCatalog
		case "TSConfig":
			catalog = parser.TSConfigCatalog
		}
		if catalog != "" {
			f.Sites[n.FilePath] = append(f.Sites[n.FilePath], parser.CallSite{Kind: parser.CatalogBinding, Name: catalog, CallerID: n.ID})
		}
	}
	return f
}

// ScriptCallersMonorepo adds a helper referenced by 150 files to the 30k-file
// fixture. No materialized call edges are needed, exercising cold read-time
// resolution rather than measuring only an adjacency lookup.
func ScriptCallersMonorepo() (ScriptMonorepo, []string) {
	f := NewScriptMonorepo(50, 400, 200)
	for _, n := range f.Nodes {
		if n.Type == graph.NodeFunction && n.FilePath == "backend/s00/lib/impl.py" {
			n.Name = "get_db_session"
		}
	}
	var callers []string
	for i := 2; i < 152; i++ {
		file := fmt.Sprintf("backend/s00/c%04d.py", i)
		callers = append(callers, file)
		for j, site := range f.Sites[file] {
			if site.IsCall {
				site.Name = "get_db_session"
				site.ImportPath = "lib.impl"
				f.Sites[file][j] = site
			}
		}
	}
	return f, callers
}
