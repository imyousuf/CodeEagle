package linker

import (
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"maps"
	"sort"
)

type backgroundStore struct {
	graph.Store
	edges map[string]*graph.Edge
	err   error
}

func (s *backgroundStore) AddEdge(ctx context.Context, e *graph.Edge) error {
	copy := *e
	copy.Properties = maps.Clone(e.Properties)
	if copy.Properties == nil {
		copy.Properties = map[string]string{}
	}
	owner := copy.Properties["owner_path"]
	if owner == "" {
		n, err := s.GetNode(ctx, e.SourceID)
		if err != nil {
			s.err = err
			return err
		}
		owner = n.FilePath
	}
	if owner == "" && e.Type == graph.EdgeContains {
		n, err := s.GetNode(ctx, e.TargetID)
		if err != nil {
			s.err = err
			return err
		}
		owner = n.FilePath
	}
	if owner == "" {
		owner = "@global"
	}
	copy.Properties["owner_path"] = owner
	copy.Properties["linker_lane"] = "background"
	s.edges[e.ID] = &copy
	return nil
}

// RunBackground performs global maintenance outside sync. New services can
// introduce targets, so foreground rules are refreshed after global discovery.
func (l *Linker) RunBackground(ctx context.Context) error {
	s := &backgroundStore{Store: l.store, edges: map[string]*graph.Edge{}}
	bg := NewLinker(s, nil, l.log, l.verbose)
	phases := []Phase{{"services", bg.linkServices}, {"structural", func(ctx context.Context) (int, error) { return bg.linkGoImplements(ctx, map[string]bool{}) }}, {"documents", bg.linkDocuments}, {"meetings", bg.linkMeetingMentions}, {"duplicates", bg.linkDuplicates}}
	if _, err := bg.RunPhases(ctx, phases); err != nil {
		return err
	}
	if s.err != nil {
		return s.err
	}
	ns, err := l.store.QueryNodes(ctx, graph.NodeFilter{})
	if err != nil {
		return err
	}
	paths := map[string]bool{"@global": true}
	for _, n := range ns {
		if n.FilePath != "" {
			paths[n.FilePath] = true
		}
	}
	var edges []*graph.Edge
	for _, e := range s.edges {
		edges = append(edges, e)
		paths[e.Properties["owner_path"]] = true
	}
	var ordered []string
	for p := range paths {
		ordered = append(ordered, p)
	}
	sort.Strings(ordered)
	if err := publishLinked(ctx, l.store, ordered, edges, "background"); err != nil {
		return err
	}
	if err := l.RunScoped(ctx, ordered); err != nil {
		return err
	}
	// Preserve legacy derived node presentation after explicit maintenance.
	// Parser evidence remains in idx:ref for later scoped/read-time resolution.
	r, err := NewResolver(ctx, l.store)
	if err != nil {
		return err
	}
	resolved, err := r.ResolveFiles(ctx, ordered)
	if err != nil {
		return err
	}
	for _, e := range resolved {
		if e.Type == graph.EdgeCalls && e.Properties["kind"] == "cross_file" {
			n, err := l.store.GetNode(ctx, e.SourceID)
			if err != nil {
				return err
			}
			if _, ok := n.Properties["unresolved_calls"]; ok {
				delete(n.Properties, "unresolved_calls")
				if err := l.store.UpdateNode(ctx, n); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
