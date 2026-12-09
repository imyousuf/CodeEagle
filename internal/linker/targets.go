package linker

import (
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"sort"
	"strings"
)

type symbolReader interface {
	SymbolsNamed(context.Context, string) ([]FileIndexEntry, error)
	FileReferences(context.Context, string) ([]FileIndexEntry, error)
}

// loadTargets reads the changed owners and exact-name candidates, never all
// symbols. Broad tables are loaded only for rules that need them (HTTP routes,
// service aggregates and manifest normalization).
func (r *Resolver) loadTargets(ctx context.Context, paths []string) ([]*graph.Node, error) {
	index, ok := r.base.(symbolReader)
	if !ok {
		return r.base.QueryNodes(ctx, graph.NodeFilter{})
	}
	found := map[string]*graph.Node{}
	files := map[string]bool{}
	names := map[string]bool{}
	constructors := map[string]bool{}
	addFile := func(path string) error {
		if files[path] {
			return nil
		}
		files[path] = true
		ns, err := r.base.QueryNodes(ctx, graph.NodeFilter{FilePath: path})
		for _, n := range ns {
			found[n.ID] = n
		}
		return err
	}
	services, endpoints, manifests := false, false, false
	for _, path := range paths {
		if err := addFile(path); err != nil {
			return nil, err
		}
		refs, err := index.FileReferences(ctx, path)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			names[ref.Name] = true
			if ref.RecvType != "" {
				typ := receiverName(strings.TrimPrefix(ref.RecvType, "ret:"))
				if i := strings.LastIndexByte(typ, '.'); i >= 0 {
					typ = typ[i+1:]
				}
				if !strings.HasPrefix(typ, "interface") {
					names[typ] = true
				}
				if strings.HasPrefix(ref.RecvType, "ret:") {
					constructors[typ] = true
				}
			}
		}
	}
	// Only source nodes determine dependencies; target nodes must not expand
	// the source closure or pull in another package's entire graph.
	var sources []*graph.Node
	for _, n := range found {
		sources = append(sources, n)
	}
	for _, n := range sources {
		if n.Type == graph.NodeFile {
			services = true
		}
		for _, prop := range []string{"unresolved_calls", "implements", "bases"} {
			for _, name := range strings.Split(n.Properties[prop], ",") {
				if name = strings.TrimSpace(name); name != "" {
					names[name] = true
				}
			}
		}
		if n.Type == graph.NodeTestFunction || isTestFuncName(n.Name, n.Language, n.FilePath) {
			for _, name := range deriveSourceFuncNames(n.Name, n.Language) {
				names[name] = true
			}
		}
		if n.Type == graph.NodeTestFile || isTestFilePath(n.FilePath, n.Language) {
			for _, path := range deriveSourceFilePaths(n.FilePath, n.Language) {
				if err := addFile(path); err != nil {
					return nil, err
				}
			}
		}
		if p := n.Properties["symlink_target"]; p != "" {
			if err := addFile(p); err != nil {
				return nil, err
			}
		}
		if n.Type == graph.NodeAPIEndpoint {
			services = true
			endpoints = true
		}
		if n.Type == graph.NodeDependency {
			switch n.Properties["kind"] {
			case "api_call":
				services = true
				endpoints = true
			case "manifest_dep":
				services = true
			case "import":
				manifests = true
			}
		}
	}
	queried := map[string]bool{}
	for len(queried) < len(names) {
		for name := range names {
			if queried[name] {
				continue
			}
			queried[name] = true
			entries, err := index.SymbolsNamed(ctx, name)
			if err != nil {
				return nil, err
			}
			for _, e := range entries {
				if found[e.NodeID] != nil {
					continue
				}
				n, err := r.base.GetNode(ctx, e.NodeID)
				if err != nil {
					return nil, err
				}
				found[n.ID] = n
				if n.Language == "go" && n.Type == graph.NodeMethod {
					names[receiverName(n.Properties["receiver"])] = true
				}
				if n.Language == "go" && n.Type == graph.NodeInterface {
					for method := range interfaceMethods(n) {
						names[method] = true
					}
				}
				if n.Language == "go" && constructors[n.Name] && (n.Type == graph.NodeFunction || n.Type == graph.NodeTestFunction) {
					if err := addFile(n.FilePath); err != nil {
						return nil, err
					}
					typ := receiverName(goResultType(n.Signature))
					if i := strings.LastIndexByte(typ, '.'); i >= 0 {
						typ = typ[i+1:]
					}
					if typ != "" {
						names[typ] = true
					}
				}
			}
		}
	}
	filters := []graph.NodeFilter{}
	if services {
		filters = append(filters, graph.NodeFilter{Type: graph.NodeService})
	}
	if endpoints {
		filters = append(filters, graph.NodeFilter{Type: graph.NodeAPIEndpoint}, graph.NodeFilter{Type: graph.NodeVariable, Properties: map[string]string{"kind": "router_mount"}})
	}
	if manifests {
		filters = append(filters, graph.NodeFilter{Type: graph.NodeDependency, Properties: map[string]string{"kind": "manifest_dep"}})
	}
	for _, f := range filters {
		ns, err := r.base.QueryNodes(ctx, f)
		if err != nil {
			return nil, err
		}
		for _, n := range ns {
			found[n.ID] = n
		}
	}
	// A method may be promoted through an embedded interface/store. Load its
	// declaration file so the structural fields are available even when the
	// classifier changed the receiver node from Struct to DTO/DomainModel.
	needsMethods := false
	for _, n := range found {
		if n.Type == graph.NodeInterface {
			needsMethods = true
			break
		}
	}
	if needsMethods {
		var methodFiles []string
		for _, n := range found {
			if n.Language == "go" && n.Type == graph.NodeMethod {
				methodFiles = append(methodFiles, n.FilePath)
			}
		}
		for _, file := range methodFiles {
			if err := addFile(file); err != nil {
				return nil, err
			}
		}
	}
	var out []*graph.Node
	for _, n := range found {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].FilePath != out[j].FilePath {
			return out[i].FilePath < out[j].FilePath
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}
