package linker

import (
	"context"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/manifest"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// ReferenceResolver is confined to one read snapshot/request. It resolves only
// calls and references, never the materializer's global relationship phases.
// Catalog identities, negative file probes and named candidates are shared by
// every referring file in that request and released when the snapshot ends.
type ReferenceResolver struct {
	graph.Store
	ctx     context.Context
	scripts *scriptRelations
	files   map[string][]*graph.Node
	named   map[string][]*graph.Node
	refs    map[string][]FileIndexEntry
	dirs    map[string]bool
	ready   bool
}

func NewReferenceResolver(ctx context.Context, store graph.Store) *ReferenceResolver {
	r := &ReferenceResolver{Store: store, ctx: ctx, files: map[string][]*graph.Node{}, named: map[string][]*graph.Node{}, refs: map[string][]FileIndexEntry{}, dirs: map[string]bool{}}
	r.scripts = newScriptRelations(ctx, r, nil)
	r.scripts.targeted = true
	r.scripts.prepare = r.prepareDirectory
	return r
}

func (r *ReferenceResolver) register(nodes []*graph.Node) {
	g := r.scripts
	for _, n := range nodes {
		g.nodes[n.ID] = n
		if scriptModuleExists([]*graph.Node{n}) {
			g.modules[n.FilePath] = true
		}
		if (n.Type == graph.NodeService && n.Properties["ecosystem"] == "python") || scriptRootMarker(n.FilePath) {
			dir := path.Dir(n.FilePath)
			if !g.rootSet[dir] {
				g.rootSet[dir] = true
				g.roots = append(g.roots, dir)
				sort.Strings(g.roots)
				g.services = map[string]string{}
				g.pyModules = nil
				clear(g.moduleCache)
			}
		}
		if n.Type == manifest.NodeTSConfig && g.configs[path.Dir(n.FilePath)] == nil {
			g.configs[path.Dir(n.FilePath)] = newTSModuleConfig(n)
			clear(g.nearestConfigs)
		}
	}
}

// Only exact file lookups are permitted on the read path. A type-only scan
// decodes the entire repository in BranchStore, even for a narrow call query.
func (r *ReferenceResolver) QueryNodes(ctx context.Context, f graph.NodeFilter) ([]*graph.Node, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.FilePath == "" {
		return nil, fmt.Errorf("reference resolution requires an exact file filter")
	}
	ns, ok := r.files[f.FilePath]
	if !ok {
		var err error
		ns, err = r.Store.QueryNodes(ctx, graph.NodeFilter{FilePath: f.FilePath})
		if err != nil {
			return nil, err
		}
		r.files[f.FilePath] = ns
		r.register(ns)
	}
	var out []*graph.Node
	for _, n := range ns {
		if graph.Matches(n, f) {
			out = append(out, n)
		}
	}
	return out, nil
}

func (r *ReferenceResolver) FileReferences(ctx context.Context, file string) ([]FileIndexEntry, error) {
	if refs, ok := r.refs[file]; ok {
		return refs, ctx.Err()
	}
	if reader, ok := r.Store.(referenceReader); ok {
		refs, err := reader.FileReferences(ctx, file)
		if err == nil {
			r.refs[file] = refs
		}
		return refs, err
	}
	return nil, ctx.Err()
}

func (r *ReferenceResolver) prepareDirectory(file string) error {
	for dir := path.Dir(file); ; dir = path.Dir(dir) {
		if r.dirs[dir] {
			break
		}
		r.dirs[dir] = true
		// This also supports pre-catalog indexes without a reindex or any
		// access to live checkout files. requirements*.txt roots come from
		// the indexed catalog, including names other than requirements.txt.
		for _, base := range []string{"tsconfig.json", "pyproject.toml", "setup.py", "requirements.txt", "go.mod", "package.json"} {
			if _, err := r.QueryNodes(r.ctx, graph.NodeFilter{FilePath: path.Join(dir, base)}); err != nil {
				return err
			}
		}
		if path.Dir(dir) == dir {
			break
		}
	}
	return nil
}

func (r *ReferenceResolver) catalogs() error {
	if r.ready {
		return r.ctx.Err()
	}
	if reader, ok := r.Store.(interface {
		ReferencesTo(context.Context, string) ([]FileIndexEntry, error)
	}); ok {
		for _, catalog := range []string{parser.ModuleCatalog, parser.ServiceCatalog, parser.TSConfigCatalog} {
			entries, err := reader.ReferencesTo(r.ctx, catalog)
			if err != nil {
				return err
			}
			for _, e := range entries {
				if e.Kind != parser.CatalogBinding {
					continue
				}
				switch catalog {
				case parser.ModuleCatalog:
					r.scripts.modules[e.FilePath] = true
				case parser.ServiceCatalog:
					if _, err := r.QueryNodes(r.ctx, graph.NodeFilter{FilePath: e.FilePath}); err != nil {
						return err
					}
				case parser.TSConfigCatalog:
					if _, err := r.QueryNodes(r.ctx, graph.NodeFilter{FilePath: e.FilePath}); err != nil {
						return err
					}
				}
			}
		}
	}
	r.ready = true
	return nil
}

func (r *ReferenceResolver) candidates(name string) ([]*graph.Node, error) {
	if nodes, ok := r.named[name]; ok {
		return nodes, nil
	}
	var nodes []*graph.Node
	if reader, ok := r.Store.(symbolReader); ok && name != "" {
		entries, err := reader.SymbolsNamed(r.ctx, name)
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		for _, e := range entries {
			if seen[e.NodeID] {
				continue
			}
			seen[e.NodeID] = true
			n, err := r.GetNode(r.ctx, e.NodeID)
			if err != nil {
				continue
			} // stale/hidden name-index row
			if n.Name != name && n.QualifiedName != name {
				continue
			}
			nodes = append(nodes, n)
			r.register([]*graph.Node{n})
			if err := r.prepareDirectory(n.FilePath); err != nil {
				return nil, err
			}
		}
	}
	r.named[name] = nodes
	return nodes, nil
}

func (r *ReferenceResolver) ResolveFile(file string) ([]*graph.Edge, error) {
	return r.ResolveNamedFile(file, nil)
}

// ResolveNamedFile restricts evidence to the requested symbol spellings. A
// callers query must not expand every other call in each referring file.
func (r *ReferenceResolver) ResolveNamedFile(file string, names map[string]bool) ([]*graph.Edge, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.catalogs(); err != nil {
		return nil, err
	}
	owners, err := r.QueryNodes(r.ctx, graph.NodeFilter{FilePath: file})
	if err != nil {
		return nil, err
	}
	if err := r.prepareDirectory(file); err != nil {
		return nil, err
	}
	refs, err := r.FileReferences(r.ctx, file)
	if err != nil {
		return nil, err
	}
	if names != nil {
		var selected []FileIndexEntry
		for _, ref := range refs {
			if names[ref.Name] || names[ref.Qual] {
				selected = append(selected, ref)
			}
		}
		refs = selected
	}
	// Only names present in this file's call evidence enter the candidate
	// closure. Candidate files do not recursively expand unrelated names.
	for _, ref := range refs {
		if ref.Kind != "call" && ref.Kind != "reference" && ref.Kind != "jsx" {
			continue
		}
		for _, name := range []string{ref.Name, receiverName(strings.TrimPrefix(ref.RecvType, "ret:"))} {
			if _, err := r.candidates(name); err != nil {
				return nil, err
			}
		}
	}
	if strings.HasSuffix(file, ".go") {
		var nodes []*graph.Node
		seen := map[string]bool{}
		add := func(ns []*graph.Node) {
			for _, n := range ns {
				if !seen[n.ID] {
					seen[n.ID] = true
					nodes = append(nodes, n)
				}
			}
		}
		add(owners)
		for _, ns := range r.named {
			add(ns)
		}
		for _, n := range r.scripts.nodes {
			if n.Type == graph.NodeService {
				add([]*graph.Node{n})
			}
		}
		// Receiver/interface declarations can carry promoted fields needed
		// by the existing Go resolver. Fetch only those declaration files.
		for _, n := range append([]*graph.Node(nil), nodes...) {
			if n.Type == graph.NodeMethod || n.Type == graph.NodeInterface {
				ns, err := r.QueryNodes(r.ctx, graph.NodeFilter{FilePath: n.FilePath})
				if err != nil {
					return nil, err
				}
				add(ns)
			}
		}
		es, _, err := resolveGoSites(r.ctx, r.Store, nodes, refs, true)
		return es, err
	}
	return r.scripts.resolveSites(refs)
}

// Resolver runs shared rules against source files and indexed target candidates.
// Its writes never reach the graph: it is also usable by layered readers.
type Resolver struct {
	base    graph.Store
	scripts *scriptRelations
}

func NewResolver(ctx context.Context, s graph.Store) (*Resolver, error) {
	return &Resolver{base: s}, ctx.Err()
}

type resolutionStore struct {
	graph.Store
	nodes      []*graph.Node
	edges      map[string]*graph.Edge
	scripts    *scriptRelations
	byFile     map[string][]*graph.Node
	byType     map[graph.NodeType][]*graph.Node
	byLanguage map[string][]*graph.Node
}

func (s *resolutionStore) FileReferences(ctx context.Context, path string) ([]FileIndexEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.scripts != nil {
		return s.scripts.references(path)
	}
	if reader, ok := s.Store.(referenceReader); ok {
		return reader.FileReferences(ctx, path)
	}
	return nil, nil
}

func (s *resolutionStore) GoImplementors(ctx context.Context, id string) ([]*graph.Node, error) {
	if reader, ok := s.Store.(interface {
		GoImplementors(context.Context, string) ([]*graph.Node, error)
	}); ok {
		return reader.GoImplementors(ctx, id)
	}
	return nil, nil
}

// Keep positional evidence when the indexer writes through change capture.
func (c *Changes) ReplaceFileWithReferences(ctx context.Context, path string, ns []*graph.Node, es []*graph.Edge, refs []FileIndexEntry) error {
	if err := c.capture(ctx, path); err != nil {
		return err
	}
	for _, n := range ns {
		c.classify(n)
	}
	if writer, ok := c.base.(interface {
		ReplaceFileWithReferences(context.Context, string, []*graph.Node, []*graph.Edge, []FileIndexEntry) error
	}); ok {
		return writer.ReplaceFileWithReferences(ctx, path, ns, es, refs)
	}
	return c.base.ReplaceFile(ctx, path, ns, es)
}

func (s *resolutionStore) QueryNodes(ctx context.Context, f graph.NodeFilter) ([]*graph.Node, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.byFile == nil {
		s.byFile = map[string][]*graph.Node{}
		s.byType = map[graph.NodeType][]*graph.Node{}
		s.byLanguage = map[string][]*graph.Node{}
		for _, n := range s.nodes {
			s.byFile[n.FilePath] = append(s.byFile[n.FilePath], n)
			s.byType[n.Type] = append(s.byType[n.Type], n)
			s.byLanguage[n.Language] = append(s.byLanguage[n.Language], n)
		}
	}
	nodes := s.nodes
	if f.FilePath != "" {
		nodes = s.byFile[f.FilePath]
	}
	if f.Type != "" && (f.FilePath == "" || len(s.byType[f.Type]) < len(nodes)) {
		nodes = s.byType[f.Type]
	}
	if f.Language != "" && len(s.byLanguage[f.Language]) < len(nodes) {
		nodes = s.byLanguage[f.Language]
	}
	var out []*graph.Node
	for _, n := range nodes {
		if graph.Matches(n, f) {
			out = append(out, n)
		}
	}
	return out, nil
}
func (s *resolutionStore) UpdateNode(_ context.Context, n *graph.Node) error {
	for i, old := range s.nodes {
		if old.ID == n.ID {
			*s.nodes[i] = *n
			break
		}
	}
	return nil
}
func (s *resolutionStore) AddEdge(_ context.Context, e *graph.Edge) error {
	copy := *e
	copy.Properties = maps.Clone(e.Properties)
	if copy.Properties == nil {
		copy.Properties = map[string]string{}
	}
	s.edges[e.ID] = &copy
	return nil
}

func (r *Resolver) ResolveFile(ctx context.Context, path string) ([]*graph.Edge, error) {
	return r.ResolveFiles(ctx, []string{path})
}
func (r *Resolver) ResolveFiles(ctx context.Context, paths []string) ([]*graph.Edge, error) {
	if len(paths) == 0 {
		return nil, ctx.Err()
	}
	// A Resolver can serve concurrent snapshot readers. Caches are per call,
	// never retained across branches, cancellation, or a subsequent advance.
	pass := *r
	pass.scripts = nil
	r = &pass
	nodes, err := r.loadTargets(ctx, paths)
	if err != nil {
		return nil, err
	}
	sources := map[string]bool{}
	for _, p := range paths {
		sources[p] = true
	}
	s := &resolutionStore{Store: r.base, edges: map[string]*graph.Edge{}, scripts: r.scripts}
	byID := map[string]*graph.Node{}
	mounts := map[string]string{}
	for _, n := range nodes {
		copy := *n
		copy.Properties = maps.Clone(n.Properties)
		if copy.Properties == nil {
			copy.Properties = map[string]string{}
		}
		s.nodes = append(s.nodes, &copy)
		byID[n.ID] = &copy
		if n.Properties["kind"] == "router_mount" {
			mounts[filepath.Dir(filepath.ToSlash(n.FilePath))] = n.Properties["prefix"]
		}
	}
	if _, ok := r.base.(interface {
		FileReferences(context.Context, string) ([]FileIndexEntry, error)
	}); ok {
		for p := range sources {
			refs, err := s.FileReferences(ctx, p)
			if err != nil {
				return nil, err
			}
			calls := map[string][]string{}
			for _, ref := range refs {
				if ref.Kind == "unresolved_calls" {
					calls[ref.NodeID] = append(calls[ref.NodeID], ref.Name)
				}
			}
			for id, names := range calls {
				if n := byID[id]; n != nil {
					sort.Strings(names)
					n.Properties["unresolved_calls"] = strings.Join(names, ",")
				}
			}
		}
	}
	for _, n := range s.nodes {
		if n.Type == graph.NodeAPIEndpoint {
			delete(n.Properties, "full_path")
			if path := n.Properties["path"]; path != "" {
				n.Properties["full_path"] = resolveFullPath(n.FilePath, path, mounts)
			}
		}
	}
	l := NewLinker(s, nil, nil, false)
	l.sources = sources
	existing := map[string]bool{}
	phases := []Phase{{"endpoints", l.linkEndpoints}, {"api_calls", l.linkAPICalls}, {"dependencies", l.linkDependencies}, {"imports", l.linkImports}, {"nominal", func(ctx context.Context) (int, error) { return l.linkNominalImplements(ctx, existing) }}, {"protocol", func(ctx context.Context) (int, error) { return l.linkPythonProtocol(ctx, existing) }}, {"tests", l.linkTests}, {"calls", l.linkCalls}, {"symlinks", l.linkSymlinks}}
	phases = append([]Phase{{"service_files", l.linkServiceFiles}}, phases...)
	if _, err := l.RunPhases(ctx, phases); err != nil {
		return nil, err
	}
	var out []*graph.Edge
	for _, e := range s.edges {
		owner := e.Properties["owner_path"]
		if owner == "" {
			if n := byID[e.SourceID]; n != nil {
				owner = n.FilePath
			}
		}
		if owner == "" {
			continue
		}
		e.Properties["owner_path"] = owner
		e.Properties["linker_lane"] = "foreground"
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (l *Linker) selected(n *graph.Node) bool { return l.sources == nil || l.sources[n.FilePath] }

type linkedWriter interface {
	ReplaceLinkedEdges(context.Context, string, []*graph.Edge) error
	OwnedEdges(context.Context, string) ([]*graph.Edge, error)
}

func publishLinked(ctx context.Context, s graph.Store, paths []string, edges []*graph.Edge, lane string) error {
	writer, ok := s.(linkedWriter)
	if !ok {
		return fmt.Errorf("store does not support atomic linked-edge replacement")
	}
	grouped := map[string][]*graph.Edge{}
	for _, p := range paths {
		if p != "" {
			grouped[p] = nil
		}
	}
	for _, e := range edges {
		p := e.Properties["owner_path"]
		grouped[p] = append(grouped[p], e)
	}
	var ordered []string
	for p := range grouped {
		ordered = append(ordered, p)
	}
	sort.Strings(ordered)
	for _, p := range ordered {
		freshIDs := make(map[string]bool, len(grouped[p]))
		for _, e := range grouped[p] {
			freshIDs[e.ID] = true
		}
		old, err := writer.OwnedEdges(ctx, p)
		if err != nil {
			return err
		}
		replacesOld := false
		for _, e := range old {
			if e.Properties["linker_lane"] == lane {
				replacesOld = true
			}
			if other := e.Properties["linker_lane"]; other != "" && other != lane {
				if !freshIDs[e.ID] {
					grouped[p] = append(grouped[p], e)
				}
			}
		}
		if !replacesOld && len(grouped[p]) == 0 {
			continue
		}
		if err := writer.ReplaceLinkedEdges(ctx, p, grouped[p]); err != nil {
			return err
		}
	}
	return nil
}
func (l *Linker) RunScoped(ctx context.Context, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	r, err := NewResolver(ctx, l.store)
	if err != nil {
		return err
	}
	edges, err := r.ResolveFiles(ctx, paths)
	if err != nil {
		return err
	}
	return publishLinked(ctx, l.store, paths, edges, "foreground")
}
