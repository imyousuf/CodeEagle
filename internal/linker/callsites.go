package linker

import (
	"context"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type referenceReader interface {
	FileReferences(context.Context, string) ([]FileIndexEntry, error)
}
type goRelations struct {
	modules               map[string]string
	funcs, methods, types map[string][]*graph.Node
	imports               map[string]map[string]string
	deps                  map[string]*graph.Node
}

func goDir(file string) string      { return path.Clean(path.Dir(strings.ReplaceAll(file, "\\", "/"))) }
func goKey(dir, name string) string { return dir + "\x00" + name }
func receiverName(name string) string {
	name = strings.TrimSpace(strings.TrimPrefix(name, "*"))
	if i := strings.IndexByte(name, '['); i >= 0 {
		name = name[:i]
	}
	return name
}
func newGoRelations(nodes []*graph.Node) *goRelations {
	g := &goRelations{modules: map[string]string{}, funcs: map[string][]*graph.Node{}, methods: map[string][]*graph.Node{}, types: map[string][]*graph.Node{}, imports: map[string]map[string]string{}, deps: map[string]*graph.Node{}}
	for _, n := range nodes {
		dir := goDir(n.FilePath)
		if n.Type == graph.NodeService && path.Base(n.FilePath) == "go.mod" {
			g.modules[strings.Trim(n.Name, "\"`")] = dir
		}
		if n.Language != "go" {
			continue
		}
		_, hasFields := n.Properties["fields"]
		if n.Type == graph.NodeInterface || n.Type == graph.NodeType_ || n.Type == graph.NodeStruct || hasFields {
			g.types[goKey(dir, n.Name)] = append(g.types[goKey(dir, n.Name)], n)
		}
		switch n.Type {
		case graph.NodeFunction, graph.NodeTestFunction:
			g.funcs[goKey(dir, n.Name)] = append(g.funcs[goKey(dir, n.Name)], n)
		case graph.NodeMethod:
			key := goKey(dir, receiverName(n.Properties["receiver"])+"."+n.Name)
			g.methods[key] = append(g.methods[key], n)
		case graph.NodeDependency:
			if n.Properties["kind"] == "import" {
				g.deps[goKey(n.FilePath, n.Name)] = n
				if g.imports[n.FilePath] == nil {
					g.imports[n.FilePath] = map[string]string{}
				}
				g.imports[n.FilePath][path.Base(n.Name)] = n.Name
			}
		}
	}
	for _, table := range []map[string][]*graph.Node{g.funcs, g.methods, g.types} {
		for key := range table {
			sort.Slice(table[key], func(i, j int) bool { return table[key][i].ID < table[key][j].ID })
		}
	}
	return g
}

func (g *goRelations) hasMethod(dir, recv, method string, seen map[string]bool) bool {
	key := goKey(dir, recv)
	if seen[key] {
		return false
	}
	seen[key] = true
	if len(g.methods[goKey(dir, recv+"."+method)]) > 0 {
		return true
	}
	for _, typ := range g.types[key] {
		if typ.Type == graph.NodeInterface && interfaceMethods(typ)[method] {
			return true
		}
		for _, field := range strings.Split(typ.Properties["fields"], ",") {
			if strings.Contains(field, ":") {
				continue
			}
			base := receiverName(strings.TrimSpace(field))
			if base == "" {
				continue
			}
			baseDir := dir
			if i := strings.IndexByte(base, '.'); i >= 0 {
				alias, name := base[:i], base[i+1:]
				importPath := g.imports[typ.FilePath][alias]
				if importPath == "" {
					for _, candidate := range g.imports[typ.FilePath] {
						d, ok := g.importDir(candidate)
						if ok && len(g.types[goKey(d, name)]) > 0 {
							if importPath != "" && importPath != candidate {
								importPath = ""
								break
							}
							importPath = candidate
						}
					}
				}
				d, ok := g.importDir(importPath)
				if !ok {
					continue
				}
				baseDir, base = d, name
			}
			if g.hasMethod(baseDir, base, method, seen) {
				return true
			}
		}
	}
	return false
}
func (g *goRelations) importDir(importPath string) (string, bool) {
	best := ""
	for module := range g.modules {
		if (importPath == module || strings.HasPrefix(importPath, module+"/")) && len(module) > len(best) {
			best = module
		}
	}
	if best == "" {
		return "", false
	}
	return path.Join(g.modules[best], strings.TrimPrefix(strings.TrimPrefix(importPath, best), "/")), true
}
func goResultType(signature string) string {
	if signature == "" {
		return ""
	}
	f, e := goparser.ParseFile(token.NewFileSet(), "", "package p\n"+signature+" {}", goparser.SkipObjectResolution)
	if e != nil || len(f.Decls) != 1 {
		return ""
	}
	fn, ok := f.Decls[0].(*ast.FuncDecl)
	if !ok || fn.Type.Results == nil || len(fn.Type.Results.List) == 0 {
		return ""
	}
	var name func(ast.Expr) string
	name = func(e ast.Expr) string {
		switch x := e.(type) {
		case *ast.Ident:
			return x.Name
		case *ast.StarExpr:
			return "*" + name(x.X)
		case *ast.SelectorExpr:
			return name(x.X) + "." + x.Sel.Name
		case *ast.IndexExpr:
			return name(x.X)
		case *ast.IndexListExpr:
			return name(x.X)
		}
		return ""
	}
	return name(fn.Type.Results.List[0].Type)
}
func (g *goRelations) receiver(site FileIndexEntry, caller *graph.Node) (string, string) {
	if site.QualKind == "anon_iface" {
		return goDir(caller.FilePath), site.RecvType
	}
	typ := receiverName(site.RecvType)
	dir := goDir(caller.FilePath)
	if strings.HasPrefix(typ, "ret:") {
		ctor := strings.TrimPrefix(typ, "ret:")
		if i := strings.LastIndexByte(ctor, '.'); i >= 0 {
			if d, ok := g.importDir(site.ImportPath); ok {
				dir = d
			} else {
				return "", ""
			}
			ctor = ctor[i+1:]
		}
		candidates := g.funcs[goKey(dir, ctor)]
		if len(candidates) != 1 {
			return "", ""
		}
		typ = receiverName(goResultType(candidates[0].Signature))
		if i := strings.IndexByte(typ, '.'); i >= 0 {
			importPath := g.imports[candidates[0].FilePath][typ[:i]]
			if d, ok := g.importDir(importPath); ok {
				dir = d
			} else {
				return "", ""
			}
			typ = typ[i+1:]
		}
		return dir, typ
	}
	if i := strings.IndexByte(typ, '.'); i >= 0 {
		d, ok := g.importDir(site.ImportPath)
		if !ok {
			return "", ""
		}
		return d, typ[i+1:]
	}
	return dir, typ
}
func interfaceMethods(n *graph.Node) map[string]bool {
	out := map[string]bool{}
	for _, m := range strings.Split(n.Properties["methods"], ",") {
		if m = strings.TrimSpace(m); m != "" {
			out[m] = true
		}
	}
	return out
}
func (g *goRelations) implementorMethods(method string, required map[string]bool, ifaceDir string) []*graph.Node {
	var out []*graph.Node
	seen := map[string]bool{}
	for _, methods := range g.methods {
		for _, candidate := range methods {
			td := goDir(candidate.FilePath)
			recv := receiverName(candidate.Properties["receiver"])
			key := goKey(td, recv)
			if seen[key] {
				continue
			}
			seen[key] = true
			ok := true
			for m := range required {
				if !ast.IsExported(m) && td != ifaceDir {
					ok = false
					break
				}
				if !g.hasMethod(td, recv, m, map[string]bool{}) {
					ok = false
					break
				}
			}
			if ok {
				out = append(out, g.methods[goKey(td, recv+"."+method)]...)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// resolveGoSites is shared by materialized and branch resolution. It never
// treats an untyped receiver as an exact target and keys packages by directory.
func resolveGoSites(ctx context.Context, store graph.Store, nodes []*graph.Node, sites []FileIndexEntry, references bool) ([]*graph.Edge, map[string]bool, error) {
	g := newGoRelations(nodes)
	// Constructor signatures can use aliases from their own file, rather than
	// the caller's aliases. Positional import evidence preserves that spelling.
	if reader, ok := store.(referenceReader); ok {
		read := map[string]bool{}
		for _, site := range sites {
			if !strings.HasPrefix(site.RecvType, "ret:") {
				continue
			}
			ctor := strings.TrimPrefix(site.RecvType, "ret:")
			if i := strings.LastIndexByte(ctor, '.'); i >= 0 {
				ctor = ctor[i+1:]
			}
			for _, node := range nodes {
				if node.Name != ctor || node.Type != graph.NodeFunction || read[node.FilePath] {
					continue
				}
				read[node.FilePath] = true
				refs, e := reader.FileReferences(ctx, node.FilePath)
				if e != nil {
					return nil, nil, e
				}
				for _, ref := range refs {
					if ref.QualKind == "import" && ref.Qual != "" && !strings.ContainsAny(ref.Qual, ".()[] ") {
						if g.imports[node.FilePath] == nil {
							g.imports[node.FilePath] = map[string]string{}
						}
						g.imports[node.FilePath][ref.Qual] = ref.ImportPath
					}
				}
			}
		}
	}
	byID := map[string]*graph.Node{}
	for _, n := range nodes {
		byID[n.ID] = n
	}
	edges := map[string]*graph.Edge{}
	lines := map[string]map[int]bool{}
	callees := map[string]map[string]bool{}
	first := map[string]FileIndexEntry{}
	rich := map[string]bool{}
	add := func(site FileIndexEntry, target *graph.Node, kind, confidence string, truncated bool) {
		id := graph.NewNodeID(string(graph.EdgeCalls), site.NodeID, target.ID)
		if target.Type == graph.NodeDependency {
			id = graph.NewNodeID(string(graph.EdgeCalls)+":"+site.Name, site.NodeID, target.ID)
		}
		e := edges[id]
		if e == nil {
			e = &graph.Edge{ID: id, Type: graph.EdgeCalls, SourceID: site.NodeID, TargetID: target.ID, Properties: map[string]string{"kind": kind, "confidence": confidence, "owner_path": site.FilePath, "col": strconv.Itoa(site.Col)}}
			edges[id] = e
			lines[id] = map[int]bool{}
			callees[id] = map[string]bool{}
			first[id] = site
		}
		if site.Line < first[id].Line || (site.Line == first[id].Line && site.Col < first[id].Col) {
			first[id] = site
			e.Properties["col"] = strconv.Itoa(site.Col)
		}
		lines[id][site.Line] = true
		callees[id][site.Name] = true
		if confidence == "dispatch" {
			e.Properties["confidence"] = "dispatch"
			e.Properties["kind"] = "dispatch"
		}
		if truncated {
			e.Properties["dispatch_truncated"] = "true"
		}
	}
	seen := map[FileIndexEntry]bool{}
	implementors := map[string][]*graph.Node{}
	for _, site := range sites {
		if e := ctx.Err(); e != nil {
			return nil, nil, e
		}
		if seen[site] {
			continue
		}
		seen[site] = true
		if site.Kind != "call" && site.Kind != "reference" {
			continue
		}
		rich[site.NodeID] = true
		if site.Kind != "call" && !references {
			continue
		}
		caller := byID[site.NodeID]
		if caller == nil || caller.Language != "go" {
			continue
		}
		var targets []*graph.Node
		kind, confidence := "static", "static"
		switch site.QualKind {
		case "bare":
			targets = g.funcs[goKey(goDir(caller.FilePath), site.Name)]
			if references && site.Kind == "reference" && len(targets) == 0 {
				targets = g.types[goKey(goDir(caller.FilePath), site.Name)]
			}
		case "import":
			if dir, ok := g.importDir(site.ImportPath); ok {
				targets = g.funcs[goKey(dir, site.Name)]
				if references && site.Kind == "reference" && len(targets) == 0 {
					targets = g.types[goKey(dir, site.Name)]
				}
			} else if dep := g.deps[goKey(site.FilePath, site.ImportPath)]; dep != nil {
				targets = []*graph.Node{dep}
				kind = "external"
			}
		case "local", "param", "assert", "anon_iface", "recv_field":
			dir, typ := g.receiver(site, caller)
			if typ == "" {
				continue
			}
			kind, confidence = "typed", "typed"
			var iface *graph.Node
			for _, n := range g.types[goKey(dir, typ)] {
				if n.Type == graph.NodeInterface {
					iface = n
					break
				}
			}
			if iface != nil {
				required := interfaceMethods(iface)
				// Embedded interface methods are not listed by older parsers.
				// The invocation contributes that required method name as evidence.
				required[site.Name] = true
				dispatch := g.implementorMethods(site.Name, required, dir)
				if reader, ok := store.(interface {
					GoImplementors(context.Context, string) ([]*graph.Node, error)
				}); ok {
					known, cached := implementors[iface.ID]
					if !cached {
						var e error
						known, e = reader.GoImplementors(ctx, iface.ID)
						if e != nil {
							return nil, nil, e
						}
						implementors[iface.ID] = known
					}
					ids := map[string]bool{}
					for _, method := range dispatch {
						ids[method.ID] = true
					}
					for _, impl := range known {
						for _, method := range g.methods[goKey(goDir(impl.FilePath), impl.Name+"."+site.Name)] {
							if !ids[method.ID] {
								ids[method.ID] = true
								dispatch = append(dispatch, method)
							}
						}
					}
					sort.Slice(dispatch, func(i, j int) bool { return dispatch[i].ID < dispatch[j].ID })
				}
				truncated := len(dispatch) > 50
				add(site, iface, "iface", "typed", truncated)
				if truncated {
					dispatch = dispatch[:50]
				}
				for _, method := range dispatch {
					add(site, method, "dispatch", "dispatch", truncated)
				}
				continue
			}
			if site.QualKind == "anon_iface" {
				expr, e := goparser.ParseExpr(site.RecvType)
				if e != nil {
					continue
				}
				it, ok := expr.(*ast.InterfaceType)
				if !ok {
					continue
				}
				required := map[string]bool{}
				for _, field := range it.Methods.List {
					for _, id := range field.Names {
						required[id.Name] = true
					}
				}
				dispatch := g.implementorMethods(site.Name, required, goDir(caller.FilePath))
				truncated := len(dispatch) > 50
				if truncated {
					dispatch = dispatch[:50]
				}
				for _, method := range dispatch {
					add(site, method, "dispatch", "dispatch", truncated)
				}
				continue
			}
			targets = g.methods[goKey(dir, typ+"."+site.Name)]
		default:
			continue
		}
		// Ambiguous declarations (for example mutually exclusive build files) are
		// kept as evidence, never selected by iteration order.
		if len(targets) == 1 {
			add(site, targets[0], kind, confidence, false)
		}
	}
	var out []*graph.Edge
	for id, e := range edges {
		var positions []int
		for line := range lines[id] {
			positions = append(positions, line)
		}
		sort.Ints(positions)
		var values []string
		for _, line := range positions {
			values = append(values, strconv.Itoa(line))
		}
		e.Properties["lines"] = strings.Join(values, ",")
		var names []string
		for name := range callees[id] {
			names = append(names, name)
		}
		sort.Strings(names)
		e.Properties["callee"] = strings.Join(names, ",")
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, rich, nil
}

// ResolveGoReferences resolves call and value/type evidence without publishing
// edges. A query can reuse this result for all sites in a source file.
func ResolveGoReferences(ctx context.Context, store graph.Store, file string) ([]*graph.Edge, error) {
	r, e := NewResolver(ctx, store)
	if e != nil {
		return nil, e
	}
	nodes, e := r.loadTargets(ctx, []string{file})
	if e != nil {
		return nil, e
	}
	reader, ok := store.(referenceReader)
	if !ok {
		return nil, nil
	}
	refs, e := reader.FileReferences(ctx, file)
	if e != nil {
		return nil, e
	}
	edges, _, e := resolveGoSites(ctx, store, nodes, refs, true)
	return edges, e
}
