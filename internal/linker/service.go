package linker

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// linkServices ensures each top-level directory group has a NodeService node
// and creates EdgeContains edges from services to their file nodes.
func (l *Linker) linkServices(ctx context.Context) (int, error) {
	// Query all nodes and group by top-level directory.
	allNodes, err := l.store.QueryNodes(ctx, graph.NodeFilter{})
	if err != nil {
		return 0, err
	}

	// Build service index: which top-level groups already have a NodeService?
	existingServices := make(map[string]*graph.Node)
	for _, n := range allNodes {
		if n.Type == graph.NodeService {
			group := topDir(n.FilePath)
			existingServices[group] = n
		}
	}

	// Group file nodes by top-level directory.
	fileGroups := make(map[string][]*graph.Node)
	for _, n := range allNodes {
		if n.Type != graph.NodeFile {
			continue
		}
		group := topDir(n.FilePath)
		if group == "" {
			continue
		}
		fileGroups[group] = append(fileGroups[group], n)
	}

	linked := 0
	for group, files := range fileGroups {
		svc, exists := existingServices[group]
		if !exists {
			// Create auto-detected service node.
			svcID := graph.NewNodeID(string(graph.NodeService), group, group)
			svc = &graph.Node{
				ID:   svcID,
				Type: graph.NodeService,
				Name: group,
				Properties: map[string]string{
					"kind": "auto_detected",
				},
			}
			if err := l.store.AddNode(ctx, svc); err != nil {
				if l.verbose {
					l.log("  Warning: add auto-detected service %s: %v", group, err)
				}
				continue
			}
		}

		// Create EdgeContains from service → each file.
		for _, fileNode := range files {
			edge := &graph.Edge{
				ID:       graph.NewNodeID(string(graph.EdgeContains), svc.ID, fileNode.ID),
				Type:     graph.EdgeContains,
				SourceID: svc.ID,
				TargetID: fileNode.ID,
			}
			if err := l.store.AddEdge(ctx, edge); err != nil {
				// Ignore duplicate edge errors.
				continue
			}
		}
		linked++
	}

	return linked, nil
}

// linkServiceFiles restores membership for selected files using only known
// services. Service discovery remains global/background; a file replacement
// must not leave an existing service's containment edges stale until then.
func (l *Linker) linkServiceFiles(ctx context.Context) (int, error) {
	files, err := l.store.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeFile})
	if err != nil {
		return 0, err
	}
	services, err := l.store.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeService})
	if err != nil {
		return 0, err
	}
	byGroup := map[string]*graph.Node{}
	for _, s := range services {
		group := topDir(s.FilePath)
		if group == "" {
			group = s.Name
		}
		byGroup[group] = s
	}
	linked := 0
	for _, f := range files {
		if !l.selected(f) {
			continue
		}
		svc := byGroup[topDir(f.FilePath)]
		if svc == nil {
			continue
		}
		e := &graph.Edge{ID: graph.NewNodeID(string(graph.EdgeContains), svc.ID, f.ID), Type: graph.EdgeContains, SourceID: svc.ID, TargetID: f.ID, Properties: map[string]string{"owner_path": f.FilePath}}
		if err := l.store.AddEdge(ctx, e); err != nil {
			return linked, err
		}
		linked++
	}
	return linked, nil
}

// topDir extracts the top-level directory from a file path.
// For "hypatia/src/main.py" it returns "hypatia".
// For "main.py" (root level) it returns "(root)".
func topDir(filePath string) string {
	if filePath == "" {
		return ""
	}
	// Handle relative paths (which is the standard in CodeEagle).
	parts := strings.SplitN(filepath.ToSlash(filePath), "/", 2)
	if len(parts) == 0 || parts[0] == "" {
		return "(root)"
	}
	// If there's no separator, the file is at root level.
	if len(parts) == 1 {
		return "(root)"
	}
	return parts[0]
}
