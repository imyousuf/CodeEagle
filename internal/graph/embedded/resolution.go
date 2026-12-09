package embedded

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	daemonlayers "github.com/imyousuf/CodeEagle/internal/daemon/layers"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"maps"
	"os"
	"path"
	"sort"
	"strings"
	"time"
)

// resolutionView supplies indexed candidates to the shared linker. It never
// calls GetEdges, which would recursively enter read-time resolution.
type resolutionView struct {
	graph.Store
	view    *maskedView
	files   map[string][]*graph.Node
	symbols map[string][]FileIndexEntry
	refs    map[string][]FileIndexEntry
}

type incomingCallsOnlyKey struct{}

// WithIncomingCallsOnly hints to read-time layer resolution that the caller
// only inspects incoming EdgeCalls edges (e.g. `callers`), avoiding outgoing
// resolution for targets whose bodies call unrelated interfaces.
func WithIncomingCallsOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, incomingCallsOnlyKey{}, true)
}

func incomingCallsOnly(ctx context.Context) bool {
	v, _ := ctx.Value(incomingCallsOnlyKey{}).(bool)
	return v
}

// ResolutionCacheStats exposes bounded-cache diagnostics without graph reads.
func (s *BranchStore) ResolutionCacheStats() daemonlayers.EdgeCacheStats {
	if s.layerRuntime == nil {
		return daemonlayers.EdgeCacheStats{}
	}
	return s.layerRuntime.edges.Stats()
}

// MaterializedReadView removes empty overlay scopes from an unchanged view.
// Main already owns its resolved edges; empty worktree layers must not create
// a new resolution cache or add failed per-node lookups to every caller read.
// Any changed/deleted/pinned file prevents this shortcut.
func (s *BranchStore) MaterializedReadView(ctx context.Context) (*BranchStore, error) {
	v, err := s.layerView(ctx)
	if err != nil || v == nil || len(v.owners) != 0 {
		return s, err
	}
	var reads []string
	for _, scope := range v.scopes {
		if scope.index == nil {
			reads = append(reads, scope.name)
		}
	}
	if len(reads) == 0 {
		return s, nil
	}
	return s.View(s.writeBranch, reads), nil
}

// GoImplementors reads parser/materialized Implements evidence without entering
// resolvedEdges recursively. Visibility is checked against the same snapshot.
func (v *maskedView) goImplementors(ctx context.Context, id string) ([]*graph.Node, error) {
	seen := map[string]bool{}
	var out []*graph.Node
	add := func(edge *graph.Edge, scope string) error {
		if edge.Type != graph.EdgeImplements || edge.TargetID != id || seen[edge.SourceID] {
			return nil
		}
		n, e := v.node(ctx, edge.SourceID)
		if e != nil {
			return nil
		}
		if n.Properties[graph.PropGraphSource] != scope {
			return nil
		}
		seen[n.ID] = true
		out = append(out, n)
		return nil
	}
	for _, scope := range v.scopes {
		if scope.index != nil {
			for _, edge := range scope.index.Implements(id) {
				if e := add(edge, scope.name); e != nil {
					return nil, e
				}
			}
		} else {
			es, e := v.store.PhysicalView(scope.name, []string{scope.name}).GetEdges(ctx, id, graph.EdgeImplements)
			if e != nil {
				return nil, e
			}
			for _, edge := range es {
				if e = add(edge, scope.name); e != nil {
					return nil, e
				}
			}
		}
	}
	return out, nil
}

func (r *resolutionView) GoImplementors(ctx context.Context, id string) ([]*graph.Node, error) {
	return r.view.goImplementors(ctx, id)
}

func (s *BranchStore) GoImplementors(ctx context.Context, id string) ([]*graph.Node, error) {
	ctx, done := s.snapshotContext(ctx)
	defer done()
	view, e := s.layerView(ctx)
	if e != nil {
		return nil, e
	}
	if view != nil {
		return view.goImplementors(ctx, id)
	}
	seen := map[string]bool{}
	var out []*graph.Node
	for _, scope := range s.readBranches {
		es, e := s.PhysicalView(scope, []string{scope}).GetEdges(ctx, id, graph.EdgeImplements)
		if e != nil {
			return nil, e
		}
		for _, edge := range es {
			if edge.TargetID != id || seen[edge.SourceID] {
				continue
			}
			n, e := s.GetNode(ctx, edge.SourceID)
			if e != nil {
				continue
			}
			if n.Properties[graph.PropGraphSource] != scope {
				continue
			}
			seen[n.ID] = true
			out = append(out, n)
		}
	}
	return out, nil
}

func (v *maskedView) resolverView() *resolutionView {
	r := &resolutionView{Store: v.store, view: v, files: map[string][]*graph.Node{}, symbols: map[string][]FileIndexEntry{}, refs: map[string][]FileIndexEntry{}}
	for rank, scope := range v.scopes {
		if scope.index == nil {
			continue
		}
		for path := range scope.index.Files() {
			if v.visible(path, rank) {
				r.files[path] = nil
			}
		}
		for _, n := range scope.index.Nodes() {
			if n.FilePath == "" || !v.visible(n.FilePath, rank) {
				continue
			}
			v.tag(n, scope.name)
			r.files[n.FilePath] = append(r.files[n.FilePath], n)
			refs, syms := nodeEntries(n)
			r.refs[n.FilePath] = append(r.refs[n.FilePath], refs...)
			for _, e := range syms {
				r.symbols[e.Name] = append(r.symbols[e.Name], e)
			}
		}
		for _, ref := range scope.index.ReferenceBindings() {
			if v.visible(ref.FilePath, rank) {
				r.refs[ref.FilePath] = append(r.refs[ref.FilePath], FileIndexEntry(ref))
			}
		}
	}
	return r
}
func (r *resolutionView) GetNode(ctx context.Context, id string) (*graph.Node, error) {
	return r.view.node(ctx, id)
}
func (r *resolutionView) QueryNodes(ctx context.Context, f graph.NodeFilter) ([]*graph.Node, error) {
	var out []*graph.Node
	seen := map[string]bool{}
	add := func(n *graph.Node) {
		if !seen[n.ID] {
			seen[n.ID] = true
			if graph.Matches(n, f) {
				out = append(out, n)
			}
		}
	}
	if f.FilePath != "" {
		if ns, ok := r.files[f.FilePath]; ok {
			for _, n := range ns {
				add(n)
			}
			return out, nil
		}
	} else if f.Type != "" {
		for rank, scope := range r.view.scopes {
			if scope.index == nil {
				continue
			}
			for _, n := range scope.index.ByType(f.Type) {
				if n.FilePath == "" || !r.view.visible(n.FilePath, rank) {
					continue
				}
				r.view.tag(n, scope.name)
				add(n)
			}
		}
	} else {
		for _, ns := range r.files {
			for _, n := range ns {
				add(n)
			}
		}
	}
	for rank, scope := range r.view.scopes {
		if scope.index != nil {
			continue
		}
		ns, err := r.view.store.PhysicalView(scope.name, []string{scope.name}).QueryNodes(ctx, f)
		if err != nil {
			return nil, err
		}
		for _, n := range ns {
			if r.view.visible(n.FilePath, rank) {
				add(n)
			}
		}
	}
	return out, nil
}
func (r *resolutionView) entries(ctx context.Context, family, direction, value string) ([]FileIndexEntry, error) {
	var out []FileIndexEntry
	err := r.view.store.read(ctx, func(txn *badger.Txn) error {
		for rank, scope := range r.view.scopes {
			if scope.index != nil {
				continue
			}
			if err := visitEntries(txn, fileIndexKey(family, scope.name, direction, value), func(e FileIndexEntry) error {
				if r.view.visible(e.FilePath, rank) {
					out = append(out, e)
				}
				return ctx.Err()
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}
func (r *resolutionView) FileReferences(ctx context.Context, path string) ([]FileIndexEntry, error) {
	if _, ok := r.files[path]; ok {
		return r.refs[path], nil
	}
	return r.entries(ctx, prefixRef, "file", path)
}
func (r *resolutionView) SymbolsNamed(ctx context.Context, name string) ([]FileIndexEntry, error) {
	es, err := r.entries(ctx, prefixSym, "name", name)
	return append(append([]FileIndexEntry(nil), r.symbols[name]...), es...), err
}

// Equivalent sparse layers share resolution independent of their worktree
// names. Only visible artifacts affect masking; physical scopes retain their
// ordered identities/generations so a main publication invalidates the cache.
func (v *maskedView) resolutionContentKey(ctx context.Context) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "resolution-content-v1\x00%t\x00", v.store.physical)
	if err := v.store.read(ctx, func(txn *badger.Txn) error {
		for _, scope := range v.scopes {
			if scope.index != nil {
				continue
			}
			generation, err := readGeneration(txn, scope.name)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "physical\x00%s\x00%d\x00", scope.name, generation)
		}
		return nil
	}); err != nil {
		return "", err
	}
	paths := make([]string, 0, len(v.owners))
	for p := range v.owners {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		index := v.scopes[v.owners[p]].index
		file, ok := index.File(p)
		if !ok {
			return "", fmt.Errorf("missing visible artifact %s", p)
		}
		fmt.Fprintf(h, "artifact\x00%s\x00%s\x00%s\x00%s\x00%s\x00%t\x00", p, layers.FileRepository(index.Metadata(), file), file.Blob, file.ParserVersion, file.ConfigHash, file.Deleted)
	}
	return fmt.Sprintf("content:%x", h.Sum(nil)), nil
}
func (v *maskedView) resolvedEdges(ctx context.Context) (*daemonlayers.Edges, error) {
	var key strings.Builder
	if v.store.physical {
		// A retired physical scope has no projected layer edges, even when
		// an ordinary view of the same scope/generation has cached them.
		key.WriteString("physical\x00")
	} else {
		key.WriteString("view\x00")
	}
	err := v.store.read(ctx, func(txn *badger.Txn) error {
		for _, scope := range v.scopes {
			g, err := readGeneration(txn, scope.name)
			if err != nil {
				return err
			}
			fmt.Fprintf(&key, "%s\x00%d\x00", scope.name, g)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	retag := func(edge *graph.Edge) {
		if rank, ok := v.owners[edge.Properties[PropOwnerPath]]; ok {
			tagEdgeSource(edge, v.scopes[rank].name)
		}
	}
	cached, err := v.runtime.edges.Get(ctx, key.String(), func() (*daemonlayers.Edges, error) {
		contentKey, err := v.resolutionContentKey(ctx)
		if err != nil {
			return nil, err
		}
		shared, err := v.runtime.edges.Get(ctx, contentKey, func() (*daemonlayers.Edges, error) {
			return daemonlayers.NewLazyEdges(), nil
		})
		if err != nil {
			return nil, err
		}
		return shared.ShareWith(retag), nil
	})
	if err != nil {
		return nil, err
	}
	return cached.Bind(&viewEdgeResolver{ctx: ctx, view: v, cache: cached}, incomingCallsOnly(ctx)), nil
}

type viewEdgeResolver struct {
	ctx   context.Context
	view  *maskedView
	cache *daemonlayers.Edges
}

func (r *viewEdgeResolver) ResolveAll() (*daemonlayers.Edges, error) {
	return r.view.buildResolvedEdges(r.ctx)
}

func (r *viewEdgeResolver) ResolveTarget(id string, kind graph.EdgeType) ([]*graph.Edge, map[string]bool, bool) {
	if kind != graph.EdgeCalls {
		return nil, nil, false
	}
	// Targeted resolution covers Go only. Any other target (Python and
	// TypeScript functions, their re-exports, non-Go dependencies) takes
	// the full alias-aware resolver rather than an empty "handled" answer.
	if target, err := r.view.node(r.ctx, id); err != nil || target.Language != "go" {
		return nil, nil, false
	}
	edges, replaces, err := r.view.resolveTargetedCalls(r.ctx, r.cache, id)
	if err != nil {
		return nil, nil, false
	}
	return edges, replaces, true
}

func goPathDir(file string) string {
	return path.Clean(path.Dir(strings.ReplaceAll(file, "\\", "/")))
}

func matchesImportDir(importPath, dir string) bool {
	if importPath == "" {
		return false
	}
	if dir == "." || dir == "" {
		return true
	}
	return importPath == dir || strings.HasSuffix(importPath, "/"+dir)
}

func (v *maskedView) physicalEntries(ctx context.Context, family, direction, value string) ([]FileIndexEntry, error) {
	var out []FileIndexEntry
	err := v.store.read(ctx, func(txn *badger.Txn) error {
		for rank, scope := range v.scopes {
			if scope.index != nil {
				continue
			}
			if err := visitEntries(txn, fileIndexKey(family, scope.name, direction, value), func(e FileIndexEntry) error {
				if v.visible(e.FilePath, rank) {
					out = append(out, e)
				}
				return ctx.Err()
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

func (v *maskedView) overlayFileNodes(p string) ([]*graph.Node, bool) {
	rank, ok := v.owners[p]
	if !ok {
		return nil, false
	}
	scope := v.scopes[rank]
	if scope.index == nil {
		return nil, false
	}
	var out []*graph.Node
	for _, n := range scope.index.FileNodes(p) {
		if n.FilePath == "" {
			continue
		}
		v.tag(n, scope.name)
		out = append(out, n)
	}
	return out, true
}

func (v *maskedView) overlayFileRefs(p string) ([]FileIndexEntry, bool) {
	rank, ok := v.owners[p]
	if !ok {
		return nil, false
	}
	scope := v.scopes[rank]
	if scope.index == nil {
		return nil, false
	}
	var out []FileIndexEntry
	seen := map[FileIndexEntry]bool{}
	for _, ref := range scope.index.FileReferences(p) {
		e := FileIndexEntry(ref)
		if !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	for _, n := range scope.index.FileNodes(p) {
		refs, _ := nodeEntries(n)
		for _, e := range refs {
			if !seen[e] {
				seen[e] = true
				out = append(out, e)
			}
		}
	}
	return out, true
}

// callsFilteredView supplies only the reference bindings and minimal node
// properties needed by linker.linkCalls for a single target name (or caller).
type callsFilteredView struct {
	graph.Store
	view       *maskedView
	candidates map[string]bool
	targetName string // non-empty: keep only call/unresolved_calls matching targetName
	callerID   string // non-empty: keep only call/unresolved_calls from callerID
	ifaceNames map[string]bool
	ifaceName  string
}

func (c *callsFilteredView) GetNode(ctx context.Context, id string) (*graph.Node, error) {
	return c.view.node(ctx, id)
}

func (c *callsFilteredView) GoImplementors(ctx context.Context, id string) ([]*graph.Node, error) {
	return c.view.goImplementors(ctx, id)
}

func (c *callsFilteredView) SymbolsNamed(ctx context.Context, name string) ([]FileIndexEntry, error) {
	var out []FileIndexEntry
	seen := map[FileIndexEntry]bool{}
	for rank, scope := range c.view.scopes {
		if scope.index == nil {
			continue
		}
		for _, sym := range scope.index.Symbols(name) {
			if !c.view.visible(sym.FilePath, rank) {
				continue
			}
			e := FileIndexEntry(sym)
			if !seen[e] {
				seen[e] = true
				out = append(out, e)
			}
		}
	}
	es, err := c.view.physicalEntries(ctx, prefixSym, "name", name)
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		if !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	return out, nil
}

func (c *callsFilteredView) allFileRefs(ctx context.Context, p string) ([]FileIndexEntry, error) {
	if refs, ok := c.view.overlayFileRefs(p); ok {
		return refs, nil
	}
	return c.view.physicalEntries(ctx, prefixRef, "file", p)
}

func (c *callsFilteredView) matchRef(ref FileIndexEntry) bool {
	if c.callerID != "" && ref.NodeID == c.callerID {
		return true
	}
	if c.targetName != "" && ref.Name == c.targetName {
		return true
	}
	if c.ifaceName != "" {
		if c.ifaceNames[ref.Name] {
			return true
		}
		if ref.RecvType != "" {
			if strings.HasPrefix(ref.RecvType, "ret:") || strings.Contains(ref.RecvType, c.ifaceName) {
				return true
			}
		}
	}
	return false
}

func (c *callsFilteredView) FileReferences(ctx context.Context, p string) ([]FileIndexEntry, error) {
	refs, err := c.allFileRefs(ctx, p)
	if err != nil {
		return nil, err
	}
	if !c.candidates[p] {
		return refs, nil
	}
	rich := map[string]bool{}
	for _, ref := range refs {
		if ref.Kind == "call" || ref.Kind == "reference" {
			rich[ref.NodeID] = true
		}
	}
	var out []FileIndexEntry
	for _, ref := range refs {
		if ref.Kind == "reference" && ref.QualKind == "import" && ref.Qual != "" && ref.Qual != path.Base(ref.ImportPath) {
			out = append(out, ref)
			continue
		}
		if ref.Kind != "call" && ref.Kind != "unresolved_calls" {
			continue
		}
		if ref.Kind == "unresolved_calls" && rich[ref.NodeID] {
			continue
		}
		if !c.matchRef(ref) {
			continue
		}
		out = append(out, ref)
	}
	return out, nil
}

func (c *callsFilteredView) QueryNodes(ctx context.Context, f graph.NodeFilter) ([]*graph.Node, error) {
	// linkCalls never inspects manifest_dep, endpoints, or router_mounts.
	if f.FilePath == "" {
		if f.Type == graph.NodeDependency && f.Properties["kind"] == "manifest_dep" {
			return nil, nil
		}
		if f.Type == graph.NodeAPIEndpoint {
			return nil, nil
		}
		if f.Type == graph.NodeVariable && f.Properties["kind"] == "router_mount" {
			return nil, nil
		}
	}
	var out []*graph.Node
	seen := map[string]bool{}
	add := func(n *graph.Node) {
		if seen[n.ID] {
			return
		}
		seen[n.ID] = true
		if !graph.Matches(n, f) {
			return
		}
		if c.candidates[n.FilePath] {
			if n.Type == graph.NodeAPIEndpoint {
				return
			}
			if n.Type == graph.NodeDependency && n.Properties["kind"] != "import" {
				return
			}
			if n.Properties["unresolved_calls"] != "" || n.Properties["implements"] != "" || n.Properties["bases"] != "" {
				cp := *n
				cp.Properties = maps.Clone(n.Properties)
				delete(cp.Properties, "implements")
				delete(cp.Properties, "bases")
				if u := cp.Properties["unresolved_calls"]; u != "" {
					if c.callerID != "" && n.ID == c.callerID {
						// Keep all unresolved_calls for the queried caller itself.
					} else if c.targetName != "" {
						kept := false
						for _, part := range strings.Split(u, ",") {
							if strings.TrimSpace(part) == c.targetName {
								kept = true
								break
							}
						}
						if kept {
							cp.Properties["unresolved_calls"] = c.targetName
						} else {
							delete(cp.Properties, "unresolved_calls")
						}
					} else if c.callerID != "" {
						delete(cp.Properties, "unresolved_calls")
					}
				}
				n = &cp
			}
		}
		out = append(out, n)
	}
	if f.FilePath != "" {
		if ns, ok := c.view.overlayFileNodes(f.FilePath); ok {
			for _, n := range ns {
				add(n)
			}
			return out, nil
		}
	} else if f.Type != "" {
		for rank, scope := range c.view.scopes {
			if scope.index == nil {
				continue
			}
			for _, n := range scope.index.ByType(f.Type) {
				if n.FilePath == "" || !c.view.visible(n.FilePath, rank) {
					continue
				}
				c.view.tag(n, scope.name)
				add(n)
			}
		}
	} else {
		for rank, scope := range c.view.scopes {
			if scope.index == nil {
				continue
			}
			for _, n := range scope.index.Nodes() {
				if n.FilePath == "" || !c.view.visible(n.FilePath, rank) {
					continue
				}
				c.view.tag(n, scope.name)
				add(n)
			}
		}
	}
	for rank, scope := range c.view.scopes {
		if scope.index != nil {
			continue
		}
		ns, err := c.view.store.PhysicalView(scope.name, []string{scope.name}).QueryNodes(ctx, f)
		if err != nil {
			return nil, err
		}
		for _, n := range ns {
			if c.view.visible(n.FilePath, rank) {
				add(n)
			}
		}
	}
	return out, nil
}

func (v *maskedView) validateAndTagEdges(ctx context.Context, edges []*graph.Edge) []*graph.Edge {
	var valid []*graph.Edge
	seen := map[string]bool{}
	for _, e := range edges {
		if seen[e.ID] {
			continue
		}
		src, err := v.node(ctx, e.SourceID)
		if err != nil {
			continue
		}
		if _, err := v.node(ctx, e.TargetID); err != nil {
			continue
		}
		scope := src.Properties["graph_source"]
		if rank, ok := v.owners[e.Properties[PropOwnerPath]]; ok {
			scope = v.scopes[rank].name
		}
		tagEdgeSource(e, scope)
		seen[e.ID] = true
		valid = append(valid, e)
	}
	return valid
}

func (v *maskedView) resolveFilteredCalls(ctx context.Context, fv *callsFilteredView, paths []string) ([]*graph.Edge, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	sort.Strings(paths)
	resolver, err := linker.NewResolver(ctx, fv)
	if err != nil {
		return nil, err
	}
	raw, err := resolver.ResolveFiles(ctx, paths)
	if err != nil {
		return nil, err
	}
	var calls []*graph.Edge
	for _, e := range raw {
		if e.Type == graph.EdgeCalls {
			calls = append(calls, e)
		}
	}
	return v.validateAndTagEdges(ctx, calls), nil
}

func (v *maskedView) resolveCallsByName(ctx context.Context, name string) ([]*graph.Edge, map[string]bool, error) {
	timingsOn := os.Getenv("CODEEAGLE_TIMINGS") == "1"
	started := time.Now()
	candidates := map[string]bool{}
	replaces := map[string]bool{}
	for rank, scope := range v.scopes {
		if scope.index == nil {
			continue
		}
		for _, ref := range scope.index.References(name) {
			if !v.visible(ref.FilePath, rank) || !strings.HasSuffix(ref.FilePath, ".go") {
				continue
			}
			if ref.Kind == "call" || ref.Kind == "unresolved_calls" {
				candidates[ref.FilePath] = true
				replaces[ref.FilePath] = true
			}
		}
	}
	overlayCandidates := len(candidates)

	// Check whether any visible overlay Go symbol named `name` is absent from
	// physical scopes (e.g. pinned/branch-only symbol or new interface implementor).
	var overlayGoSyms []*graph.Node
	for rank, scope := range v.scopes {
		if scope.index == nil {
			continue
		}
		for _, sym := range scope.index.Symbols(name) {
			if !v.visible(sym.FilePath, rank) || !strings.HasSuffix(sym.FilePath, ".go") {
				continue
			}
			if n := scope.index.Node(sym.NodeID); n != nil {
				overlayGoSyms = append(overlayGoSyms, n)
			}
		}
	}
	restoredFuncDirs := map[string]bool{}
	hasRestoredMethod := false
	restoredCount := 0
	if len(overlayGoSyms) > 0 {
		if err := v.store.read(ctx, func(txn *badger.Txn) error {
			for _, n := range overlayGoSyms {
				found := false
				for _, scope := range v.scopes {
					if scope.index == nil {
						if _, err := getNodeInTxn(txn, scope.name, n.ID); err == nil {
							found = true
							break
						}
					}
				}
				if !found {
					restoredCount++
					switch n.Type {
					case graph.NodeFunction, graph.NodeTestFunction:
						restoredFuncDirs[goPathDir(n.FilePath)] = true
					case graph.NodeMethod:
						hasRestoredMethod = true
					}
				}
			}
			return nil
		}); err != nil {
			return nil, nil, err
		}
	}
	if len(restoredFuncDirs) > 0 || hasRestoredMethod {
		refs, err := v.physicalEntries(ctx, prefixRef, "name", name)
		if err != nil {
			return nil, nil, err
		}
		for _, ref := range refs {
			if !strings.HasSuffix(ref.FilePath, ".go") {
				continue
			}
			if ref.Kind != "call" && ref.Kind != "unresolved_calls" {
				continue
			}
			matched := false
			switch {
			case ref.Kind == "unresolved_calls" || ref.QualKind == "bare":
				matched = restoredFuncDirs[goPathDir(ref.FilePath)]
			case ref.QualKind == "import":
				for dir := range restoredFuncDirs {
					if matchesImportDir(ref.ImportPath, dir) {
						matched = true
						break
					}
				}
			case ref.QualKind == "local" || ref.QualKind == "param" || ref.QualKind == "assert" || ref.QualKind == "recv_field" || ref.QualKind == "anon_iface":
				matched = hasRestoredMethod
			}
			if matched {
				candidates[ref.FilePath] = true
				replaces[ref.FilePath] = true
			}
		}
	}
	paths := make([]string, 0, len(candidates))
	for p := range candidates {
		paths = append(paths, p)
	}
	resolveStart := time.Now()
	fv := &callsFilteredView{
		Store:      v.store,
		view:       v,
		candidates: candidates,
		targetName: name,
	}
	edges, err := v.resolveFilteredCalls(ctx, fv, paths)
	if err != nil {
		return nil, nil, err
	}
	if timingsOn {
		fmt.Fprintf(os.Stderr, "layer resolution mode=targeted target=%s overlay_files=%d source_files=%d restored=%d resolve=%dms edges=%d total=%dms\n",
			name, overlayCandidates, len(paths), restoredCount, time.Since(resolveStart).Milliseconds(), len(edges), time.Since(started).Milliseconds())
	}
	return edges, replaces, nil
}

func (v *maskedView) resolveCallsToInterface(ctx context.Context, iface *graph.Node) ([]*graph.Edge, map[string]bool, error) {
	methods := map[string]bool{}
	for _, m := range strings.Split(iface.Properties["methods"], ",") {
		if m = strings.TrimSpace(m); m != "" {
			methods[m] = true
		}
	}
	candidates := map[string]bool{}
	replaces := map[string]bool{}
	for rank, scope := range v.scopes {
		if scope.index == nil {
			continue
		}
		for _, ref := range scope.index.ReferenceBindings() {
			if !v.visible(ref.FilePath, rank) || !strings.HasSuffix(ref.FilePath, ".go") || ref.Kind != "call" {
				continue
			}
			if methods[ref.Name] || strings.Contains(ref.RecvType, iface.Name) || strings.HasPrefix(ref.RecvType, "ret:") {
				candidates[ref.FilePath] = true
				replaces[ref.FilePath] = true
			}
		}
	}
	// If the interface itself is absent from main, check physical call sites.
	found := false
	if err := v.store.read(ctx, func(txn *badger.Txn) error {
		for _, scope := range v.scopes {
			if scope.index == nil {
				if _, err := getNodeInTxn(txn, scope.name, iface.ID); err == nil {
					found = true
					break
				}
			}
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if !found {
		for method := range methods {
			refs, err := v.physicalEntries(ctx, prefixRef, "name", method)
			if err != nil {
				return nil, nil, err
			}
			for _, ref := range refs {
				if strings.HasSuffix(ref.FilePath, ".go") && ref.Kind == "call" {
					candidates[ref.FilePath] = true
					replaces[ref.FilePath] = true
				}
			}
		}
	}
	paths := make([]string, 0, len(candidates))
	for p := range candidates {
		paths = append(paths, p)
	}
	fv := &callsFilteredView{
		Store:      v.store,
		view:       v,
		candidates: candidates,
		ifaceNames: methods,
		ifaceName:  iface.Name,
	}
	edges, err := v.resolveFilteredCalls(ctx, fv, paths)
	if err != nil {
		return nil, nil, err
	}
	var out []*graph.Edge
	for _, e := range edges {
		if e.TargetID == iface.ID {
			out = append(out, e)
		}
	}
	return out, replaces, nil
}

func (v *maskedView) resolveOutgoingCalls(ctx context.Context, caller *graph.Node, force bool, coveredName string) ([]*graph.Edge, bool, error) {
	if caller.FilePath == "" || !strings.HasSuffix(caller.FilePath, ".go") {
		return nil, false, nil
	}
	var refs []FileIndexEntry
	_, inOverlay := v.owners[caller.FilePath]
	if inOverlay {
		refs, _ = v.overlayFileRefs(caller.FilePath)
	} else {
		var err error
		refs, err = v.physicalEntries(ctx, prefixRef, "file", caller.FilePath)
		if err != nil {
			return nil, false, err
		}
	}
	// Check whether caller actually invokes any name not already resolved by
	// coveredName (when caller.FilePath is already covered by nameReplaces).
	names := map[string]bool{}
	hasOtherCall := false
	for _, ref := range refs {
		if ref.NodeID == caller.ID && (ref.Kind == "call" || ref.Kind == "unresolved_calls") {
			names[ref.Name] = true
			if ref.Name != coveredName {
				hasOtherCall = true
			}
		}
	}
	if len(names) == 0 {
		return nil, false, nil
	}
	if coveredName != "" && !hasOtherCall {
		// Every outgoing call of caller targets coveredName, which was already
		// resolved for caller.FilePath by resolveCallsByName.
		return nil, false, nil
	}
	if !inOverlay && !force {
		// Physical file: only re-resolve if caller references a newly-restored overlay symbol.
		needsRestore := false
		if err := v.store.read(ctx, func(txn *badger.Txn) error {
			for name := range names {
				for rank, scope := range v.scopes {
					if scope.index == nil {
						continue
					}
					for _, sym := range scope.index.Symbols(name) {
						if !v.visible(sym.FilePath, rank) || !strings.HasSuffix(sym.FilePath, ".go") {
							continue
						}
						found := false
						for _, ps := range v.scopes {
							if ps.index == nil {
								if _, err := getNodeInTxn(txn, ps.name, sym.NodeID); err == nil {
									found = true
									break
								}
							}
						}
						if !found {
							needsRestore = true
							return nil
						}
					}
				}
			}
			return nil
		}); err != nil {
			return nil, false, err
		}
		if !needsRestore {
			return nil, false, nil
		}
	}
	candidates := map[string]bool{caller.FilePath: true}
	fv := &callsFilteredView{
		Store:      v.store,
		view:       v,
		candidates: candidates,
		callerID:   caller.ID,
		targetName: caller.Name,
	}
	edges, err := v.resolveFilteredCalls(ctx, fv, []string{caller.FilePath})
	if err != nil {
		return nil, false, err
	}
	var out []*graph.Edge
	for _, e := range edges {
		if e.SourceID == caller.ID || e.TargetID == caller.ID {
			out = append(out, e)
		}
	}
	return out, true, nil
}

func (v *maskedView) resolveTargetedCalls(ctx context.Context, cache *daemonlayers.Edges, id string) ([]*graph.Edge, map[string]bool, error) {
	target, err := v.node(ctx, id)
	if err != nil {
		return nil, nil, nil
	}
	inOnly := incomingCallsOnly(ctx)
	var collected []*graph.Edge
	replaces := map[string]bool{}
	coveredName := ""

	if target.Language == "go" || target.Type == graph.NodeDependency {
		// 1) Incoming Go EdgeCalls targeting `id` (linker edges take precedence
		// over bare parser-local edges because they carry lines/confidence).
		switch target.Type {
		case graph.NodeFunction, graph.NodeTestFunction, graph.NodeMethod:
			var buildErr error
			nameIdx, nameReplaces := cache.GetOrBuildNamed("calls:"+target.Name, func() ([]*graph.Edge, map[string]bool) {
				es, rep, e := v.resolveCallsByName(ctx, target.Name)
				buildErr = e
				return es, rep
			})
			if buildErr != nil {
				return nil, nil, buildErr
			}
			for _, e := range nameIdx.Query(id, graph.EdgeCalls) {
				if e.TargetID == id || (!inOnly && e.SourceID == id) {
					collected = append(collected, e)
				}
			}
			for p := range nameReplaces {
				replaces[p] = true
			}
			if nameReplaces[target.FilePath] {
				coveredName = target.Name
			}
		case graph.NodeInterface:
			es, rep, err := v.resolveCallsToInterface(ctx, target)
			if err != nil {
				return nil, nil, err
			}
			collected = append(collected, es...)
			for p := range rep {
				replaces[p] = true
			}
		case graph.NodeDependency:
			if _, inOverlay := v.owners[target.FilePath]; inOverlay && strings.HasSuffix(target.FilePath, ".go") {
				replaces[target.FilePath] = true
				r := v.resolverView()
				resolver, err := linker.NewResolver(ctx, r)
				if err != nil {
					return nil, nil, err
				}
				raw, err := resolver.ResolveFiles(ctx, []string{target.FilePath})
				if err != nil {
					return nil, nil, err
				}
				for _, e := range raw {
					if e.Type == graph.EdgeCalls && e.TargetID == id {
						collected = append(collected, e)
					}
				}
			}
		}

		// 2) Outgoing Go EdgeCalls sourced at `id` (skipped when caller only
		// asks for incoming edges). If `target.FilePath` was already marked
		// replaced by incoming resolution, force outgoing resolution for any
		// calls not already covered by `coveredName`.
		if !inOnly {
			switch target.Type {
			case graph.NodeFunction, graph.NodeTestFunction, graph.NodeMethod:
				outEdges, replaced, err := v.resolveOutgoingCalls(ctx, target, replaces[target.FilePath], coveredName)
				if err != nil {
					return nil, nil, err
				}
				collected = append(collected, outEdges...)
				if replaced {
					replaces[target.FilePath] = true
				}
			}
		}
	}

	// 3) Parser-local EdgeCalls from overlay files that define `id` (appended
	// after linker edges, matching buildResolvedEdges deduplication order).
	for rank, scope := range v.scopes {
		if scope.index == nil {
			continue
		}
		for _, p := range scope.index.Sources(id) {
			if !v.visible(p, rank) {
				continue
			}
			for _, e := range scope.index.Edges(p) {
				if e.Type != graph.EdgeCalls {
					continue
				}
				if inOnly {
					if e.TargetID != id {
						continue
					}
				} else if e.SourceID != id && e.TargetID != id {
					continue
				}
				if e.Properties == nil {
					e.Properties = map[string]string{}
				}
				e.Properties[PropOwnerPath] = p
				collected = append(collected, e)
			}
		}
	}

	return v.validateAndTagEdges(ctx, collected), replaces, nil
}

func (v *maskedView) buildResolvedEdges(ctx context.Context) (*daemonlayers.Edges, error) {
	timingsOn := os.Getenv("CODEEAGLE_TIMINGS") == "1"
	started := time.Now()
	r := v.resolverView()
	viewDur := time.Since(started)
	refStart := time.Now()
	sources := map[string]bool{}
	for p := range r.files {
		sources[p] = true
	}
	overlayFiles := len(r.files)
	restoredSymbols := 0
	// Batch physical-scope existence checks into one read transaction instead of
	// opening a new transaction per overlay symbol.
	missingInPhysical := map[string]bool{}
	if len(r.symbols) > 0 {
		if err := v.store.read(ctx, func(txn *badger.Txn) error {
			checked := map[string]bool{}
			for _, entries := range r.symbols {
				for _, entry := range entries {
					if !strings.HasSuffix(entry.FilePath, ".go") || checked[entry.NodeID] {
						continue
					}
					checked[entry.NodeID] = true
					found := false
					for _, scope := range v.scopes {
						if scope.index == nil {
							if _, err := getNodeInTxn(txn, scope.name, entry.NodeID); err == nil {
								found = true
								break
							}
						}
					}
					if !found {
						missingInPhysical[entry.NodeID] = true
					}
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	for name, entries := range r.symbols {
		onlyGo := len(entries) > 0
		restoreGo := false
		restoredFuncDirs := map[string]bool{}
		hasRestoredMethod := false
		hasRestoredOther := false
		for _, entry := range entries {
			if !strings.HasSuffix(entry.FilePath, ".go") {
				onlyGo = false
				continue
			}
			// A pinned/branch-only declaration absent from current main
			// can restore a formerly unresolved main call. This exceptional
			// case still needs referrers; ordinary overrides do not.
			if missingInPhysical[entry.NodeID] {
				restoreGo = true
				switch graph.NodeType(entry.Kind) {
				case graph.NodeFunction, graph.NodeTestFunction:
					restoredFuncDirs[goPathDir(entry.FilePath)] = true
				case graph.NodeMethod:
					hasRestoredMethod = true
				default:
					hasRestoredOther = true
				}
			}
		}
		if onlyGo && !restoreGo {
			continue
		}
		if restoreGo {
			restoredSymbols++
		}
		refs, err := r.entries(ctx, prefixRef, "name", name)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			// Main's Go Calls edges are materialized during sync. Replaying
			// every main referrer of a layer's symbols expands a tiny branch
			// into most of the repository on a cold direct/daemon read.
			// Changed Go sources are already in r.files; visibility masks
			// stale physical targets without relinking their callers.
			if strings.HasSuffix(ref.FilePath, ".go") {
				if !restoreGo {
					continue
				}
				if ref.Kind != "call" && ref.Kind != "unresolved_calls" && !hasRestoredOther {
					continue
				}
				if !hasRestoredOther {
					matched := false
					switch {
					case ref.Kind == "unresolved_calls" || ref.QualKind == "bare":
						matched = restoredFuncDirs[goPathDir(ref.FilePath)]
					case ref.QualKind == "import":
						for dir := range restoredFuncDirs {
							if matchesImportDir(ref.ImportPath, dir) {
								matched = true
								break
							}
						}
					case ref.QualKind == "local" || ref.QualKind == "param" || ref.QualKind == "assert" || ref.QualKind == "recv_field" || ref.QualKind == "anon_iface":
						matched = hasRestoredMethod
					}
					if !matched {
						continue
					}
				}
			}
			sources[ref.FilePath] = true
		}
	}
	refDur := time.Since(refStart)
	resolveStart := time.Now()
	paths := make([]string, 0, len(sources))
	for p := range sources {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	resolver, err := linker.NewResolver(ctx, r)
	if err != nil {
		return nil, err
	}
	edges, err := resolver.ResolveFiles(ctx, paths)
	if err != nil {
		return nil, err
	}
	resolveDur := time.Since(resolveStart)
	valStart := time.Now()
	// Parser-local edges share the same generation cache and endpoint checks.
	for rank, scope := range v.scopes {
		if scope.index == nil {
			continue
		}
		for path := range scope.index.Files() {
			if !v.visible(path, rank) {
				continue
			}
			for _, e := range scope.index.Edges(path) {
				if e.Properties == nil {
					e.Properties = map[string]string{}
				}
				e.Properties[PropOwnerPath] = path
				edges = append(edges, e)
			}
		}
	}
	var valid []*graph.Edge
	seen := map[string]bool{}
	for _, e := range edges {
		if seen[e.ID] {
			continue
		}
		src, err := v.node(ctx, e.SourceID)
		if err != nil {
			continue
		}
		if _, err := v.node(ctx, e.TargetID); err != nil {
			continue
		}
		scope := src.Properties["graph_source"]
		if rank, ok := v.owners[e.Properties[PropOwnerPath]]; ok {
			scope = v.scopes[rank].name
		}
		tagEdgeSource(e, scope)
		seen[e.ID] = true
		valid = append(valid, e)
	}
	if timingsOn {
		fmt.Fprintf(os.Stderr, "layer resolution mode=full overlay_files=%d source_files=%d restored=%d view=%dms referrers=%dms resolve=%dms validate=%dms edges=%d total=%dms\n",
			overlayFiles, len(paths), restoredSymbols, viewDur.Milliseconds(), refDur.Milliseconds(), resolveDur.Milliseconds(), time.Since(valStart).Milliseconds(), len(valid), time.Since(started).Milliseconds())
	}
	return daemonlayers.NewEdges(valid, sources), nil
}
