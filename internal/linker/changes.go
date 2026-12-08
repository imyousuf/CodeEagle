package linker

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"sort"
)

// Changes captures dependencies before the indexer removes parser evidence.
// It forwards the whole Store contract and the optional ReplaceFile capability.
// Use one instance per sync; it deliberately owns no persistent state.
type Changes struct {
	graph.Store
	base       *embedded.BranchStore
	paths      map[string]bool
	affected   map[string]bool
	names      map[string]bool
	oldNames   map[string]bool
	addedNames map[string]bool
	newPaths   map[string]bool
	routes     bool
	manifests  bool
}

func CaptureChanges(s *embedded.BranchStore) *Changes {
	return &Changes{Store: s, base: s, paths: map[string]bool{}, affected: map[string]bool{}, names: map[string]bool{}, oldNames: map[string]bool{}, addedNames: map[string]bool{}, newPaths: map[string]bool{}}
}
func (c *Changes) capture(ctx context.Context, path string) error {
	c.paths[path] = true
	c.affected[path] = true
	symbols, err := c.base.DefinedSymbols(ctx, path)
	if err != nil {
		return err
	}
	for _, sym := range symbols {
		c.oldNames[sym.Name] = true
		c.names[sym.Name] = true
		refs, err := c.base.ReferencesTo(ctx, sym.Name)
		if err != nil {
			return err
		}
		for _, ref := range refs {
			c.affected[ref.FilePath] = true
		}
	}
	// ReplaceFile also deletes incoming edges even when their references are
	// not indexed (tests and symlinks). Capture their owners before replacement.
	nodes, err := c.base.QueryNodes(ctx, graph.NodeFilter{FilePath: path})
	if err != nil {
		return err
	}
	for _, n := range nodes {
		c.classify(n)
		es, err := c.base.GetEdges(ctx, n.ID, "")
		if err != nil {
			return err
		}
		for _, e := range es {
			if p := e.Properties["owner_path"]; p != "" {
				c.affected[p] = true
			}
		}
	}
	if len(nodes) == 0 {
		c.newPaths[path] = true
	}
	return nil
}
func (c *Changes) classify(n *graph.Node) {
	if n.Type == graph.NodeAPIEndpoint || n.Properties["kind"] == "router_mount" || n.Properties["kind"] == "api_call" {
		c.routes = true
	}
	if n.Properties["kind"] == "manifest_dep" || n.Type == graph.NodeService {
		c.manifests = true
	}
}
func (c *Changes) ReplaceFile(ctx context.Context, path string, ns []*graph.Node, es []*graph.Edge) error {
	if err := c.capture(ctx, path); err != nil {
		return err
	}
	for _, n := range ns {
		c.classify(n)
	}
	return c.base.ReplaceFile(ctx, path, ns, es)
}
func (c *Changes) DeleteByFile(ctx context.Context, path string) error {
	return c.ReplaceFile(ctx, path, nil, nil)
}
func (c *Changes) Paths() []string {
	var out []string
	for p := range c.paths {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
func (c *Changes) Sources(ctx context.Context) ([]string, error) {
	for path := range c.paths {
		syms, err := c.base.DefinedSymbols(ctx, path)
		if err != nil {
			return nil, err
		}
		for _, s := range syms {
			c.names[s.Name] = true
			if !c.oldNames[s.Name] {
				c.addedNames[s.Name] = true
			}
		}
	}
	for name := range c.names {
		refs, err := c.base.ReferencesTo(ctx, name)
		if err != nil {
			return nil, err
		}
		for _, r := range refs {
			c.affected[r.FilePath] = true
		}
	}
	// These rules use path/name transformations or substring matching rather
	// than exact symbol names. Until their dependency keys are indexed, include
	// their source types conservatively. Ordinary Go callers stay name-scoped.
	if len(c.paths) > 0 {
		types := []graph.NodeType{}
		if c.routes {
			types = append(types, graph.NodeAPIEndpoint, graph.NodeDependency)
		} else if c.manifests {
			types = append(types, graph.NodeDependency)
		}
		if len(c.addedNames) > 0 {
			types = append(types, graph.NodeTestFunction)
		}
		if len(c.newPaths) > 0 {
			types = append(types, graph.NodeTestFile, graph.NodeFile)
		}
		for _, typ := range types {
			ns, err := c.base.QueryNodes(ctx, graph.NodeFilter{Type: typ})
			if err != nil {
				return nil, err
			}
			for _, n := range ns {
				include := false
				switch typ {
				case graph.NodeDependency:
					include = c.manifests || n.Properties["kind"] == "api_call"
				case graph.NodeAPIEndpoint:
					include = c.routes
				case graph.NodeTestFunction:
					for _, name := range deriveSourceFuncNames(n.Name, n.Language) {
						if c.addedNames[name] {
							include = true
						}
					}
				case graph.NodeFile, graph.NodeTestFile:
					include = c.newPaths[n.Properties["symlink_target"]]
					for _, p := range deriveSourceFilePaths(n.FilePath, n.Language) {
						if c.newPaths[p] {
							include = true
						}
					}
				}
				if include {
					c.affected[n.FilePath] = true
				}
			}
		}
	}
	var out []string
	for p := range c.affected {
		if p != "" {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, nil
}
