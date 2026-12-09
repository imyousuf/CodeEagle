package linker

import (
	"context"
	"fmt"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"maps"
	"path/filepath"
	"sort"
	"strings"
)

// Resolver runs shared rules against source files and indexed target candidates.
// Its writes never reach the graph: it is also usable by layered readers.
type Resolver struct {
	base graph.Store
}

func NewResolver(ctx context.Context, s graph.Store) (*Resolver, error) {
	return &Resolver{base: s}, ctx.Err()
}

type resolutionStore struct {
	graph.Store
	nodes []*graph.Node
	edges map[string]*graph.Edge
}

func (s *resolutionStore) FileReferences(ctx context.Context, path string) ([]FileIndexEntry, error) {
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
	var out []*graph.Node
	for _, n := range s.nodes {
		if graph.Matches(n, f) {
			out = append(out, n)
		}
	}
	return out, nil
}
func (s *resolutionStore) UpdateNode(_ context.Context, n *graph.Node) error {
	for i, old := range s.nodes {
		if old.ID == n.ID {
			s.nodes[i] = n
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
	nodes, err := r.loadTargets(ctx, paths)
	if err != nil {
		return nil, err
	}
	sources := map[string]bool{}
	for _, p := range paths {
		sources[p] = true
	}
	s := &resolutionStore{Store: r.base, edges: map[string]*graph.Edge{}}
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
	if indexed, ok := r.base.(interface {
		FileReferences(context.Context, string) ([]FileIndexEntry, error)
	}); ok {
		for p := range sources {
			refs, err := indexed.FileReferences(ctx, p)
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
