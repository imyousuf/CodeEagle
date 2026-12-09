package linker

import (
	"context"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/parser/manifest"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// scriptRelations reads only graph snapshots, never the caller's live files.
// Module files and reference tables are memoized for one resolution request.
type scriptModuleKey struct{ language, dir, spec string }
type scriptNameKey struct {
	file, name, recv string
	external         bool
	depth            int
}
type scriptRelations struct {
	ctx            context.Context
	store          graph.Store
	nodes          map[string]*graph.Node
	files          map[string][]*graph.Node
	refs           map[string][]FileIndexEntry
	roots          []string
	rootSet        map[string]bool
	services       map[string]string
	modules        map[string]bool
	pyModules      map[string][]string
	pyLocal        map[string]map[string][]string
	configs        map[string]*tsModuleConfig
	nearestConfigs map[string]*tsModuleConfig
	moduleCache    map[scriptModuleKey][]string
	nameCache      map[scriptNameKey][]*graph.Node
	bindings       map[string]map[string][]FileIndexEntry
	symbols        map[string]map[string][]*graph.Node
	targeted       bool
	prepare        func(string) error
}

func newScriptRelations(ctx context.Context, s graph.Store, nodes []*graph.Node) *scriptRelations {
	g := &scriptRelations{ctx: ctx, store: s, nodes: map[string]*graph.Node{}, files: map[string][]*graph.Node{}, refs: map[string][]FileIndexEntry{}}
	g.services = map[string]string{}
	g.modules = map[string]bool{}
	g.configs = map[string]*tsModuleConfig{}
	g.nearestConfigs = map[string]*tsModuleConfig{}
	g.moduleCache = map[scriptModuleKey][]string{}
	g.nameCache = map[scriptNameKey][]*graph.Node{}
	g.bindings = map[string]map[string][]FileIndexEntry{}
	g.symbols = map[string]map[string][]*graph.Node{}
	roots := map[string]bool{}
	for _, n := range nodes {
		g.nodes[n.ID] = n
		if scriptModuleExists([]*graph.Node{n}) {
			g.modules[path.Clean(n.FilePath)] = true
		}
		if n.Type == manifest.NodeTSConfig {
			g.configs[path.Dir(n.FilePath)] = newTSModuleConfig(n)
		}
		if (n.Type == graph.NodeService && n.Properties["ecosystem"] == "python") || scriptRootMarker(n.FilePath) {
			roots[path.Dir(n.FilePath)] = true
		}
	}
	g.rootSet = roots
	for r := range roots {
		g.roots = append(g.roots, r)
	}
	sort.Strings(g.roots)
	return g
}

// Read identities once, including unchanged modules whose symbol names are
// hidden by a barrel and JavaScript modules imported from TypeScript. Exact
// extension probes then hit a map and never issue database reads for misses.
func (g *scriptRelations) loadModules() error {
	nodes, err := g.store.QueryNodes(g.ctx, graph.NodeFilter{Type: graph.NodeModule})
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if scriptModuleExists([]*graph.Node{n}) {
			g.modules[path.Clean(n.FilePath)] = true
		}
	}
	return nil
}
func (g *scriptRelations) file(file string) ([]*graph.Node, error) {
	file = path.Clean(file)
	if ns, ok := g.files[file]; ok {
		return ns, nil
	}
	ns, err := g.store.QueryNodes(g.ctx, graph.NodeFilter{FilePath: file})
	if err != nil {
		return nil, err
	}
	g.files[file] = ns
	for _, n := range ns {
		g.nodes[n.ID] = n
	}
	if g.prepare != nil {
		if err := g.prepare(file); err != nil {
			return nil, err
		}
	}
	return ns, nil
}

func (g *scriptRelations) moduleFile(file string) (bool, error) {
	if g.modules[file] {
		return true, nil
	}
	if !g.targeted {
		return false, nil
	}
	ns, err := g.file(file)
	if err != nil {
		return false, err
	}
	found := scriptModuleExists(ns)
	if found {
		g.modules[file] = true
	}
	return found, nil
}
func (g *scriptRelations) references(file string) ([]FileIndexEntry, error) {
	refs, cached := g.refs[file]
	if _, ok := g.bindings[file]; ok {
		return refs, nil
	}
	if reader, ok := g.store.(referenceReader); ok && !cached {
		var err error
		refs, err = reader.FileReferences(g.ctx, file)
		if err != nil {
			return nil, err
		}
	}
	g.refs[file] = refs
	byName := map[string][]FileIndexEntry{}
	for _, b := range refs {
		if b.Kind == "import_binding" || b.Kind == "export_binding" {
			key := b.Kind + "\x00" + b.Qual
			byName[key] = append(byName[key], b)
		}
	}
	g.bindings[file] = byName
	return refs, nil
}
func (g *scriptRelations) service(file string) string {
	return g.serviceDir(path.Dir(file))
}
func (g *scriptRelations) serviceDir(dir string) string {
	if root, ok := g.services[dir]; ok {
		return root
	}
	root := ""
	if g.rootSet[dir] {
		root = dir
	} else if parent := path.Dir(dir); parent != dir {
		root = g.serviceDir(parent)
	}
	g.services[dir] = root
	return root
}

// Build the dotted module table once. Loose imports look up this table rather
// than probing every service for every source file.
func (g *scriptRelations) indexPythonModules() {
	if g.pyModules != nil {
		return
	}
	g.pyModules = map[string][]string{}
	g.pyLocal = map[string]map[string][]string{}
	var files []string
	for file := range g.modules {
		if strings.HasSuffix(file, ".py") {
			files = append(files, file)
		}
	}
	sort.Strings(files)
	for _, file := range files {
		// A nested service can also be imported by its dotted path from an
		// enclosing service. Walk cached service ancestors, not all roots.
		for root := g.service(file); root != ""; {
			rel := strings.TrimPrefix(file, root+"/")
			if root == "." {
				rel = file
			}
			rel = strings.TrimSuffix(strings.TrimSuffix(rel, ".py"), "/__init__")
			if g.pyLocal[root] == nil {
				g.pyLocal[root] = map[string][]string{}
			}
			names := []string{rel}
			if strings.HasPrefix(rel, "src/") {
				names = append(names, strings.TrimPrefix(rel, "src/"))
			}
			for _, name := range names {
				name = strings.ReplaceAll(name, "/", ".")
				g.pyLocal[root][name] = append(g.pyLocal[root][name], file)
				matches := g.pyModules[name]
				if len(matches) == 0 || matches[len(matches)-1] != file {
					g.pyModules[name] = append(matches, file)
				}
			}
			parent := path.Dir(root)
			if parent == root {
				break
			}
			root = g.serviceDir(parent)
		}
	}
}
func (g *scriptRelations) pythonModules(file, module string) ([]string, error) {
	if g.targeted {
		return g.pythonTargetModules(file, module)
	}
	key := scriptModuleKey{"python", path.Dir(file), module}
	if files, ok := g.moduleCache[key]; ok {
		return files, nil
	}
	g.indexPythonModules()
	var found []string
	if strings.HasPrefix(module, ".") {
		dots := len(module) - len(strings.TrimLeft(module, "."))
		dir := path.Dir(file)
		for i := 1; i < dots; i++ {
			dir = path.Dir(dir)
		}
		base := path.Join(dir, strings.ReplaceAll(module[dots:], ".", "/"))
		for _, candidate := range []string{base + ".py", path.Join(base, "__init__.py")} {
			if g.modules[candidate] {
				found = append(found, candidate)
			}
		}
	} else if own := g.service(file); len(g.pyLocal[own][module]) > 0 {
		found = g.pyLocal[own][module]
	} else if len(g.roots) > 0 {
		found = g.pyModules[module]
	} else {
		for dir := path.Dir(file); ; dir = path.Dir(dir) {
			base := path.Join(dir, strings.ReplaceAll(module, ".", "/"))
			for _, candidate := range []string{base + ".py", path.Join(base, "__init__.py")} {
				if g.modules[candidate] {
					found = append(found, candidate)
				}
			}
			if path.Dir(dir) == dir {
				break
			}
		}
	}
	g.moduleCache[key] = found
	return found, nil
}

// Query snapshots probe only the exact paths denoted by an import. The catalog
// supplies cross-service candidates without loading any module's graph nodes.
// Older indexes still work through cached exact-file and ancestor probes.
func (g *scriptRelations) pythonTargetModules(file, module string) ([]string, error) {
	key := scriptModuleKey{"python", path.Dir(file), module}
	if files, ok := g.moduleCache[key]; ok {
		return files, nil
	}
	var found []string
	probe := func(base string) error {
		for _, candidate := range []string{base + ".py", path.Join(base, "__init__.py")} {
			ok, err := g.moduleFile(candidate)
			if err != nil {
				return err
			}
			if ok {
				found = append(found, candidate)
			}
		}
		return nil
	}
	if strings.HasPrefix(module, ".") {
		dots := len(module) - len(strings.TrimLeft(module, "."))
		dir := path.Dir(file)
		for i := 1; i < dots; i++ {
			dir = path.Dir(dir)
		}
		if err := probe(path.Join(dir, strings.ReplaceAll(module[dots:], ".", "/"))); err != nil {
			return nil, err
		}
	} else {
		rel := strings.ReplaceAll(module, ".", "/")
		own := g.service(file)
		if own != "" {
			for _, base := range []string{path.Join(own, rel), path.Join(own, "src", rel)} {
				if err := probe(base); err != nil {
					return nil, err
				}
			}
		}
		if len(found) == 0 {
			g.indexPythonModules()
			found = g.pyModules[module]
		}
		if len(found) == 0 {
			if len(g.roots) > 0 {
				for _, root := range g.roots {
					for _, base := range []string{path.Join(root, rel), path.Join(root, "src", rel)} {
						if err := probe(base); err != nil {
							return nil, err
						}
					}
				}
			} else {
				for dir := path.Dir(file); ; dir = path.Dir(dir) {
					if err := probe(path.Join(dir, rel)); err != nil {
						return nil, err
					}
					if path.Dir(dir) == dir {
						break
					}
				}
			}
		}
	}
	seen := map[string]bool{}
	var unique []string
	for _, f := range found {
		if !seen[f] {
			seen[f] = true
			unique = append(unique, f)
		}
	}
	g.moduleCache[key] = unique
	return unique, nil
}
func scriptModuleExists(nodes []*graph.Node) bool {
	for _, n := range nodes {
		if n.Type != graph.NodeDirectory && (n.Language == "python" || n.Language == "typescript" || n.Language == "javascript") {
			return true
		}
	}
	return false
}

func callable(n *graph.Node) bool {
	switch n.Type {
	case graph.NodeFunction, graph.NodeTestFunction, graph.NodeClass, graph.NodeDBModel, graph.NodeDomainModel, graph.NodeViewModel, graph.NodeDTO:
		return true
	}
	return false
}
func namedTargets(ns []*graph.Node, name, recv string) []*graph.Node {
	var out []*graph.Node
	for _, n := range ns {
		if n.Name != name {
			continue
		}
		if recv == "" && callable(n) {
			out = append(out, n)
		} else if recv != "" && n.Type == graph.NodeMethod && (n.Properties["class"] == recv || n.Properties["receiver"] == recv || n.QualifiedName == recv+"."+name) {
			out = append(out, n)
		}
	}
	return out
}
func pyAppend(module, name string) string {
	if strings.HasSuffix(module, ".") {
		return module + name
	}
	return module + "." + name
}
func (g *scriptRelations) named(file, name, recv string) ([]*graph.Node, error) {
	ns, err := g.file(file)
	if err != nil {
		return nil, err
	}
	byName, ok := g.symbols[file]
	if !ok {
		byName = map[string][]*graph.Node{}
		for _, n := range ns {
			byName[n.Name] = append(byName[n.Name], n)
		}
		g.symbols[file] = byName
	}
	return namedTargets(byName[name], name, recv), nil
}
func (g *scriptRelations) pythonName(file, name, recv string, depth int) ([]*graph.Node, error) {
	key := scriptNameKey{file: file, name: name, recv: recv, depth: depth}
	if ns, ok := g.nameCache[key]; ok {
		return ns, nil
	}
	ns, err := g.pythonNameUncached(file, name, recv, depth)
	if err == nil {
		g.nameCache[key] = ns
	}
	return ns, err
}
func (g *scriptRelations) pythonNameUncached(file, name, recv string, depth int) ([]*graph.Node, error) {
	targets, err := g.named(file, name, recv)
	if err != nil {
		return nil, err
	}
	if len(targets) > 0 || depth > 0 || path.Base(file) != "__init__.py" {
		return targets, nil
	}
	_, err = g.references(file)
	if err != nil {
		return nil, err
	}
	exported := name
	if recv != "" {
		exported = recv
	}
	for _, b := range g.bindings[file]["import_binding\x00"+exported] {
		n := g.nodes[b.NodeID]
		if n == nil || n.Type != graph.NodeModule || n.FilePath != file {
			continue
		}
		files, err := g.pythonModules(file, b.ImportPath)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			nn, rr := b.Name, ""
			if recv != "" {
				nn = name
				rr = b.Name
			}
			ns, err := g.pythonName(f, nn, rr, depth+1)
			if err != nil {
				return nil, err
			}
			targets = append(targets, ns...)
		}
	}
	return targets, nil
}
func (g *scriptRelations) python(site FileIndexEntry) ([]*graph.Node, error) {
	if site.QualKind == "unknown" {
		return nil, nil
	}
	if site.ImportPath == "" {
		return g.pythonName(site.FilePath, site.Name, site.RecvType, 0)
	}
	files, err := g.pythonModules(site.FilePath, site.ImportPath)
	if err != nil {
		return nil, err
	}
	var targets []*graph.Node
	receiverDefined := false
	for _, file := range files {
		if site.RecvType != "" {
			defs, e := g.pythonName(file, site.RecvType, "", 0)
			if e != nil {
				return nil, e
			}
			receiverDefined = receiverDefined || len(defs) > 0
		}
		ns, err := g.pythonName(file, site.Name, site.RecvType, 0)
		if err != nil {
			return nil, err
		}
		targets = append(targets, ns...)
	}
	// `from package import module; module.f()` imports a submodule rather than
	// an instance. Prefer an actual class method above when it exists.
	if len(targets) == 0 && site.RecvType != "" && !receiverDefined {
		files, err = g.pythonModules(site.FilePath, pyAppend(site.ImportPath, site.RecvType))
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			ns, err := g.pythonName(file, site.Name, "", 0)
			if err != nil {
				return nil, err
			}
			targets = append(targets, ns...)
		}
	}
	return targets, nil
}

func resolveScriptSites(ctx context.Context, s graph.Store, nodes []*graph.Node, sites []FileIndexEntry) ([]*graph.Edge, error) {
	g := newScriptRelations(ctx, s, nodes)
	needed := false
	for _, site := range sites {
		if n := g.nodes[site.NodeID]; n != nil && (n.Language == "python" || n.Language == "typescript") {
			needed = true
			break
		}
	}
	if !needed {
		return nil, ctx.Err()
	}
	if err := g.loadModules(); err != nil {
		return nil, err
	}
	return g.resolveSites(sites)
}
func (g *scriptRelations) resolveSites(sites []FileIndexEntry) ([]*graph.Edge, error) {
	ctx := g.ctx
	edges := map[string]*graph.Edge{}
	lines := map[string]map[int]bool{}
	callees := map[string]map[string]bool{}
	for _, site := range sites {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if site.Kind != "call" && site.Kind != "jsx" {
			continue
		}
		caller := g.nodes[site.NodeID]
		if caller == nil {
			continue
		}
		writtenName := site.Name
		if site.QualKind == "import" && site.RecvType == "" && site.Name == site.Qual {
			_, err := g.references(site.FilePath)
			if err != nil {
				return nil, err
			}
			names := map[string]bool{}
			for _, b := range g.bindings[site.FilePath]["import_binding\x00"+site.Qual] {
				if b.Kind == "import_binding" && b.Qual == site.Qual && b.ImportPath == site.ImportPath && b.Name != "*" {
					names[b.Name] = true
				}
			}
			if len(names) == 1 {
				for name := range names {
					site.Name = name
				}
			} else if len(names) > 1 {
				site.QualKind = "unknown"
			}
		}
		var targets []*graph.Node
		var err error
		switch caller.Language {
		case "python":
			targets, err = g.python(site)
		case "typescript":
			targets, err = g.typescript(site)
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		unique := map[string]*graph.Node{}
		for _, n := range targets {
			unique[n.ID] = n
		}
		confidence := "static"
		if site.RecvType != "" {
			confidence = "typed"
		}
		if len(unique) > 1 {
			confidence = "low"
		}
		// A unique repository-wide Python name is not evidence that another
		// service is on this caller's import path. Keep those candidates for
		// name-only recall, including targets reached through a re-export.
		if caller.Language == "python" && site.ImportPath != "" && len(g.roots) > 0 {
			own := g.service(site.FilePath)
			for _, target := range unique {
				if own == "" || g.service(target.FilePath) != own {
					confidence = "low"
					break
				}
			}
		}
		typ := graph.EdgeCalls
		kind := confidence
		if site.Kind == "jsx" {
			typ = graph.EdgeReferences
			kind = "jsx"
		}
		for _, target := range unique {
			id := graph.NewNodeID(string(typ), site.NodeID, target.ID)
			if confidence == "low" {
				id += "-ambiguous"
			}
			edge := edges[id]
			if edge == nil {
				edge = &graph.Edge{ID: id, Type: typ, SourceID: site.NodeID, TargetID: target.ID, Properties: map[string]string{"owner_path": site.FilePath, "kind": kind, "confidence": confidence, "callee": site.Name, "col": strconv.Itoa(site.Col)}}
				edges[id] = edge
				lines[id] = map[int]bool{}
				callees[id] = map[string]bool{}
			}
			lines[id][site.Line] = true
			callees[id][writtenName] = true
		}
	}
	var out []*graph.Edge
	for id, e := range edges {
		var ls []int
		for line := range lines[id] {
			ls = append(ls, line)
		}
		sort.Ints(ls)
		var ss []string
		for _, l := range ls {
			ss = append(ss, strconv.Itoa(l))
		}
		e.Properties["lines"] = strings.Join(ss, ",")
		var names []string
		for name := range callees[id] {
			names = append(names, name)
		}
		sort.Strings(names)
		e.Properties["callee"] = strings.Join(names, ",")
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Prefetch exact module files and one re-export hop into the indexed resolver
// candidate set. No source bytes are read outside the snapshot.
func (g *scriptRelations) loadTargets(paths []string) ([]*graph.Node, error) {
	type item struct {
		file  string
		depth int
	}
	var queue []item
	seen := map[string]bool{}
	for _, p := range paths {
		if !seen[p] {
			queue = append(queue, item{p, 0})
			seen[p] = true
		}
	}
	for len(queue) > 0 {
		if err := g.ctx.Err(); err != nil {
			return nil, err
		}
		it := queue[0]
		queue = queue[1:]
		refs, err := g.references(it.file)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			if ref.ImportPath == "" {
				continue
			}
			var files []string
			if strings.HasSuffix(it.file, ".py") {
				files, err = g.pythonModules(it.file, ref.ImportPath)
				if ref.RecvType != "" {
					more, e := g.pythonModules(it.file, pyAppend(ref.ImportPath, ref.RecvType))
					if e != nil {
						return nil, e
					}
					files = append(files, more...)
				}
			} else {
				files, err = g.tsModules(it.file, ref.ImportPath)
			}
			if err != nil {
				return nil, err
			}
			for _, f := range files {
				if _, err := g.file(f); err != nil {
					return nil, err
				}
				if it.depth < 1 && !seen[f] {
					seen[f] = true
					queue = append(queue, item{f, it.depth + 1})
				}
			}
		}
	}
	var out []*graph.Node
	for _, n := range g.nodes {
		out = append(out, n)
	}
	return out, nil
}

func (l *Linker) linkScriptCalls(ctx context.Context) (int, error) {
	var nodes []*graph.Node
	for _, lang := range []string{"python", "typescript"} {
		ns, err := l.store.QueryNodes(ctx, graph.NodeFilter{Language: lang})
		if err != nil {
			return 0, err
		}
		nodes = append(nodes, ns...)
	}
	if len(nodes) == 0 {
		return 0, nil
	}
	for _, typ := range []graph.NodeType{graph.NodeService, manifest.NodeTSConfig} {
		ns, err := l.store.QueryNodes(ctx, graph.NodeFilter{Type: typ})
		if err != nil {
			return 0, err
		}
		nodes = append(nodes, ns...)
	}
	for _, typ := range []graph.NodeType{graph.NodeFile, graph.NodeDocument} {
		ns, err := l.store.QueryNodes(ctx, graph.NodeFilter{Type: typ, NameMatch: scriptRootMarker})
		if err != nil {
			return 0, err
		}
		nodes = append(nodes, ns...)
	}
	var sites []FileIndexEntry
	seen := map[string]bool{}
	if r, ok := l.store.(referenceReader); ok {
		for _, n := range nodes {
			if (n.Language != "python" && n.Language != "typescript") || !l.selected(n) || seen[n.FilePath] {
				continue
			}
			seen[n.FilePath] = true
			refs, err := r.FileReferences(ctx, n.FilePath)
			if err != nil {
				return 0, err
			}
			// Bindings and catalog identities are read through the per-file
			// cache when needed. Do not duplicate them in the pass-wide call
			// slice (one metadata row exists for every script module).
			for _, ref := range refs {
				if ref.Kind == "call" || ref.Kind == "jsx" {
					sites = append(sites, ref)
				}
			}
		}
	}
	var es []*graph.Edge
	var err error
	if s, ok := l.store.(*resolutionStore); ok && s.scripts != nil {
		es, err = s.scripts.resolveSites(sites)
	} else {
		es, err = resolveScriptSites(ctx, l.store, nodes, sites)
	}
	if err != nil {
		return 0, err
	}
	for _, e := range es {
		if err := l.store.AddEdge(ctx, e); err != nil {
			return 0, err
		}
	}
	return len(es), nil
}

func scriptRootMarker(name string) bool {
	base := path.Base(name)
	return base == "setup.py" || strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt")
}
