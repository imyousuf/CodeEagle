package codeverbs

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type indexedNodes interface {
	NodesNamed(context.Context, string) ([]*graph.Node, error)
	NodesUnder(context.Context, string, bool) ([]*graph.Node, error)
	DirectoryNames(context.Context, string) ([]*graph.Node, error)
}

func namedNodes(ctx context.Context, s graph.Store, name string) ([]*graph.Node, error) {
	if idx, ok := s.(interface {
		NodesNamed(context.Context, string) ([]*graph.Node, error)
	}); ok {
		return idx.NodesNamed(ctx, name)
	}
	// Portable stores can still narrow simple and qualified names by their
	// final component. Production stores implement the exact qualified index.
	short := name
	if i := strings.LastIndex(name, "."); i >= 0 {
		short = name[i+1:]
	}
	var out []*graph.Node
	for _, pattern := range []string{name, short} {
		ns, err := s.QueryNodes(ctx, graph.NodeFilter{NamePattern: pattern})
		if err != nil {
			return nil, err
		}
		out = append(out, ns...)
	}
	return out, nil
}

func requestNodes(ctx context.Context, s graph.Store, method string, r Request, name string) ([]*graph.Node, error) {
	seen := map[string]bool{}
	var out []*graph.Node
	add := func(ns []*graph.Node) {
		for _, n := range ns {
			if n != nil && !seen[n.ID] {
				seen[n.ID] = true
				out = append(out, n)
			}
		}
	}
	query := func(f graph.NodeFilter) error {
		ns, err := s.QueryNodes(ctx, f)
		if err != nil {
			return err
		}
		// The old handler selected scope precedence before filtering. Physical
		// QueryNodes historically filters each scope first, so a candidate may
		// be a lower version of an ID whose winning file/package has changed.
		if scopes, ok := s.(interface{ ReadBranches() []string }); ok && len(scopes.ReadBranches()) > 1 {
			for _, candidate := range ns {
				n, err := s.GetNode(ctx, candidate.ID)
				if err != nil {
					return err
				}
				if graph.Matches(n, f) {
					add([]*graph.Node{n})
				}
			}
		} else {
			add(ns)
		}
		return nil
	}
	named, err := namedNodes(ctx, s, name)
	if err != nil {
		return nil, err
	}
	add(named)
	if n, err := s.GetNode(ctx, name); err == nil {
		add([]*graph.Node{n})
	}
	idx, indexed := s.(indexedNodes)
	directory := func(dir string, recursive bool) error {
		if indexed {
			ns, err := idx.NodesUnder(ctx, dir, recursive)
			add(ns)
			return err
		}
		// Only non-indexed adapters need the portable fallback; production uses
		// the directory index rather than enumerating node types.
		ns, err := s.QueryNodes(ctx, graph.NodeFilter{})
		if err != nil {
			return err
		}
		for _, n := range ns {
			if under(n.FilePath, dir) && (recursive || filepath.Dir(n.FilePath) == dir) {
				add([]*graph.Node{n})
			}
		}
		return nil
	}
	switch method {
	case "tests":
		// testsView accepts either a definition or every node in an exact file.
		// Test discovery itself fetches its edge endpoints and candidate files.
		if err := query(graph.NodeFilter{FilePath: name}); err != nil {
			return nil, err
		}
	case "outline":
		if err := query(graph.NodeFilter{FilePath: filepath.ToSlash(filepath.Clean(name))}); err != nil {
			return nil, err
		}
		if err := directory(name, true); err != nil {
			return nil, err
		}
	case "pkg":
		if err := directory(name, false); err != nil {
			return nil, err
		}
		if err := query(graph.NodeFilter{Package: name}); err != nil {
			return nil, err
		}
		if indexed {
			ns, err := idx.DirectoryNames(ctx, name)
			if err != nil {
				return nil, err
			}
			add(ns)
		}
		// Import targets can only belong to a module named by one of their
		// slash-delimited prefixes; do not enumerate every module/service.
		for prefix := name; prefix != "." && prefix != "/" && prefix != ""; prefix = filepath.ToSlash(filepath.Dir(prefix)) {
			ns, err := namedNodes(ctx, s, prefix)
			if err != nil {
				return nil, err
			}
			for _, n := range ns {
				if (n.Type == graph.NodeModule || n.Type == graph.NodeService) && filepath.Base(n.FilePath) == "go.mod" {
					add([]*graph.Node{n})
				}
			}
		}
		modules := append([]*graph.Node(nil), out...)
		for _, n := range modules {
			if (n.Type == graph.NodeModule || n.Type == graph.NodeService) && filepath.Base(n.FilePath) == "go.mod" && (name == n.Name || strings.HasPrefix(name, n.Name+"/")) {
				suffix := strings.TrimPrefix(strings.TrimPrefix(name, n.Name), "/")
				if err := directory(filepath.Join(filepath.Dir(n.FilePath), suffix), false); err != nil {
					return nil, err
				}
			}
		}
		dirs := map[string]bool{}
		for _, n := range out {
			if n.Type != graph.NodeModule && n.Type != graph.NodeService && n.FilePath != "" {
				dirs[filepath.Dir(n.FilePath)] = true
			}
		}
		for dir := range dirs {
			if err := directory(dir, false); err != nil {
				return nil, err
			}
		}
	default:
		targets := definitions(out, name, r.In)
		for _, n := range targets {
			if method == "def" && !r.Body {
				continue
			}
			if n.FilePath != "" {
				if err := query(graph.NodeFilter{FilePath: n.FilePath}); err != nil {
					return nil, err
				}
			}
			if method != "explain" {
				continue
			}
			if err := directory(filepath.Dir(n.FilePath), false); err != nil {
				return nil, err
			}
			for _, typ := range []graph.EdgeType{graph.EdgeCalls, graph.EdgeTests} {
				es, err := s.GetEdges(ctx, n.ID, typ)
				if err != nil {
					return nil, err
				}
				for _, e := range es {
					for _, id := range []string{e.SourceID, e.TargetID} {
						if seen[id] {
							continue
						}
						other, err := s.GetNode(ctx, id)
						if err == nil {
							add([]*graph.Node{other})
						}
					}
				}
			}
		}
	}
	sortNodes(out)
	return out, nil
}
