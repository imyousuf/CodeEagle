package linker

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// linkEndpoints links API endpoint nodes to their containing services
// and resolves full paths using router mount prefixes.
func (l *Linker) linkEndpoints(ctx context.Context) (int, error) {
	// Query all APIEndpoint nodes.
	endpoints, err := l.store.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeAPIEndpoint})
	if err != nil {
		return 0, err
	}
	if len(endpoints) == 0 {
		return 0, nil
	}

	// Query router mount nodes (from Python include_router detection).
	routerMounts, err := l.store.QueryNodes(ctx, graph.NodeFilter{
		Type:       graph.NodeVariable,
		Properties: map[string]string{"kind": "router_mount"},
	})
	if err != nil {
		return 0, err
	}

	// Build prefix map: file directory → prefix.
	// Router mounts are defined in the same file as the include_router call.
	prefixByDir := make(map[string]string)
	for _, rm := range routerMounts {
		dir := filepath.Dir(filepath.ToSlash(rm.FilePath))
		if p, ok := rm.Properties["prefix"]; ok {
			prefixByDir[dir] = p
		}
	}

	// Query all services for lookup by top-level directory.
	services, err := l.store.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeService})
	if err != nil {
		return 0, err
	}

	linked := 0
	for _, ep := range endpoints {
		if !l.selected(ep) {
			continue
		}
		// Resolve full path by checking for a prefix in the same directory tree.
		path := ep.Properties["path"]
		if path != "" {
			fullPath := resolveFullPath(ep.FilePath, path, prefixByDir)
			if fullPath != path {
				if ep.Properties == nil {
					ep.Properties = make(map[string]string)
				}
				ep.Properties["full_path"] = fullPath
				_ = l.store.UpdateNode(ctx, ep)
			}
		}

		// Find the containing service based on file path.
		svc := serviceAtPath(ep.FilePath, services)
		if svc == nil {
			continue
		}

		// Create EdgeExposes from service → endpoint.
		edge := &graph.Edge{
			ID:         graph.NewNodeID(string(graph.EdgeExposes), svc.ID, ep.ID),
			Type:       graph.EdgeExposes,
			SourceID:   svc.ID,
			Properties: map[string]string{"owner_path": ep.FilePath},
			TargetID:   ep.ID,
		}
		if err := l.store.AddEdge(ctx, edge); err != nil {
			// Ignore duplicate edge errors.
			continue
		}
		linked++
	}

	return linked, nil
}

// Explicit nested services win over their enclosing directory or go.mod.
func serviceAtPath(file string, services []*graph.Node) *graph.Node {
	file = filepath.ToSlash(filepath.Clean(file))
	var best *graph.Node
	bestLen := -1
	for _, svc := range services {
		dir := filepath.ToSlash(filepath.Dir(svc.FilePath))
		if svc.FilePath == "" {
			dir = svc.Name
			if dir == "(root)" {
				dir = "."
			}
		}
		if dir != "." && file != dir && !strings.HasPrefix(file, dir+"/") {
			continue
		}
		specificity := len(dir)
		if dir == "." {
			specificity = 0
		}
		if specificity > bestLen || (specificity == bestLen && best != nil && svc.ID < best.ID) {
			best = svc
			bestLen = specificity
		}
	}
	return best
}

// resolveFullPath resolves a route path to its full form by prepending
// any router mount prefix from the same directory or an ancestor directory.
func resolveFullPath(filePath, routePath string, prefixByDir map[string]string) string {
	dir := filepath.Dir(filepath.ToSlash(filePath))

	// Walk up directory tree looking for a matching prefix.
	for dir != "" {
		if prefix, ok := prefixByDir[dir]; ok {
			return normalizePath(strings.TrimRight(prefix, "/") + "/" + strings.TrimLeft(routePath, "/"))
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	return routePath
}

// normalizePath cleans a URL path by collapsing double slashes
// and ensuring a leading slash.
func normalizePath(p string) string {
	// Collapse double slashes.
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}
