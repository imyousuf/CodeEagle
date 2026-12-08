package summaries

import (
	"context"
	"encoding/json"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Changes captures only package metadata about files actually replaced/deleted.
// It forwards ReplaceFile so the indexer's batched write path remains enabled.
type Changes struct {
	graph.Store
	Roots                         []string
	Old                           map[string]*graph.Node
	paths, imports, targets, dirs map[string]bool
	stable                        map[string]bool
}

func Capture(store graph.Store, roots []string) *Changes {
	return &Changes{Store: store, Roots: roots, Old: map[string]*graph.Node{}, paths: map[string]bool{}, imports: map[string]bool{}, targets: map[string]bool{}, dirs: map[string]bool{}, stable: map[string]bool{}}
}
func IsPackage(n *graph.Node) bool {
	return (n.Type == graph.NodePackage || n.Type == graph.NodeModule) && n.FilePath != "" && n.Package != ""
}
func Directory(root, dir string) string {
	base := filepath.Base(root)
	if dir == base {
		dir = "."
	} else if strings.HasPrefix(filepath.ToSlash(dir), base+"/") {
		dir = strings.TrimPrefix(filepath.ToSlash(dir), base+"/")
	}
	return filepath.Join(root, dir)
}
func Files(roots []string, dir string) []string {
	set := map[string]bool{}
	for _, root := range roots {
		entries, err := os.ReadDir(Directory(root, dir))
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				set[filepath.Join(dir, entry.Name())] = true
			}
		}
	}
	return ordered(set)
}
func ordered(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for path := range set {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}
func (c *Changes) remember(ctx context.Context, nodes []*graph.Node) {
	for _, n := range nodes {
		if IsPackage(n) {
			if old := c.Old[n.ID]; old == nil || old.Properties["package_card"] == "" {
				c.Old[n.ID] = n
			}
			if owner := n.Properties["summary_owner"]; owner != "" && c.Old[owner] == nil {
				if p, e := c.GetNode(ctx, owner); e == nil {
					c.Old[owner] = p
				}
			}
		}
		if n.Type == graph.NodeFile && (n.Language == "typescript" || n.Language == "javascript") {
			id := graph.NewNodeID(string(graph.NodePackage), filepath.Dir(n.FilePath), n.Language)
			if c.Old[id] == nil {
				if p, e := c.GetNode(ctx, id); e == nil {
					c.Old[id] = p
				}
			}
		}
	}
}
func dependencies(nodes []*graph.Node) string {
	var values []string
	for _, n := range nodes {
		if n.Type == graph.NodeDependency {
			values = append(values, n.Name+"\x00"+n.Properties["kind"]+"\x00"+n.Properties["path"])
		}
	}
	sort.Strings(values)
	b, _ := json.Marshal(values)
	return string(b)
}
func publicFacts(nodes []*graph.Node) string {
	c := indexer.BuildPackageCard(nodes, "", nil)
	var files []string
	for _, n := range nodes {
		if n.Type == graph.NodeFile || n.Type == graph.NodeTestFile {
			files = append(files, string(n.Type)+"\x00"+n.FilePath)
		}
	}
	sort.Strings(files)
	b, _ := json.Marshal(struct {
		Surface               string
		Imports, Tests, Files []string
	}{c.SurfaceDigest(), c.Imports, c.Tests, files})
	return string(b)
}
func (c *Changes) target(ctx context.Context, path string) error {
	c.targets[path] = true
	nodes, e := c.QueryNodes(ctx, graph.NodeFilter{FilePath: path})
	if e != nil {
		return e
	}
	c.remember(ctx, nodes)
	return nil
}
func (c *Changes) capture(ctx context.Context, path string, next []*graph.Node) error {
	c.paths[path] = true
	previous, err := c.QueryNodes(ctx, graph.NodeFilter{FilePath: path})
	if err != nil {
		return err
	}
	c.remember(ctx, previous)
	c.stable[path] = publicFacts(previous) == publicFacts(next)
	ext := strings.ToLower(filepath.Ext(path))
	if strings.HasPrefix(strings.ToLower(filepath.Base(path)), "readme") || ext == ".md" || ext == ".txt" {
		// Prose is read from disk, not public declarations. Its first paragraph
		// and full-body digest must be rebuilt even when parse facts match.
		c.stable[path] = false
		dir := filepath.Dir(path)
		if !c.dirs[dir] {
			c.dirs[dir] = true
			for _, p := range Files(c.Roots, dir) {
				ns, e := c.QueryNodes(ctx, graph.NodeFilter{FilePath: p})
				if e != nil {
					return e
				}
				c.remember(ctx, ns)
			}
		}
	}
	if dependencies(previous) != dependencies(next) {
		c.imports[path] = true
		for _, n := range previous {
			if n.Type != graph.NodeDependency {
				continue
			}
			edges, e := c.GetEdges(ctx, n.ID, graph.EdgeImports)
			if e != nil {
				return e
			}
			for _, edge := range edges {
				if edge.SourceID != n.ID {
					continue
				}
				if target, e := c.GetNode(ctx, edge.TargetID); e == nil && target.FilePath != "" {
					if err := c.target(ctx, target.FilePath); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}
func (c *Changes) ReplaceFile(ctx context.Context, path string, nodes []*graph.Node, edges []*graph.Edge) error {
	if err := c.capture(ctx, path, nodes); err != nil {
		return err
	}
	return c.Store.(interface {
		ReplaceFile(context.Context, string, []*graph.Node, []*graph.Edge) error
	}).ReplaceFile(ctx, path, nodes, edges)
}
func (c *Changes) DeleteByFile(ctx context.Context, path string) error {
	if err := c.capture(ctx, path, nil); err != nil {
		return err
	}
	return c.Store.DeleteByFile(ctx, path)
}
func (c *Changes) ChangedPaths() []string { return ordered(c.paths) }
func (c *Changes) StablePaths() []string {
	set := map[string]bool{}
	for p, stable := range c.stable {
		if stable {
			set[p] = true
		}
	}
	return ordered(set)
}
func (c *Changes) ImporterPaths() []string { return ordered(c.targets) }
func (c *Changes) Reset() {
	c.Old = map[string]*graph.Node{}
	c.paths = map[string]bool{}
	c.imports = map[string]bool{}
	c.targets = map[string]bool{}
	c.dirs = map[string]bool{}
	c.stable = map[string]bool{}
}
func (c *Changes) CardPaths(ctx context.Context) ([]string, error) {
	for path := range c.imports {
		nodes, e := c.QueryNodes(ctx, graph.NodeFilter{FilePath: path})
		if e != nil {
			return nil, e
		}
		for _, n := range nodes {
			if n.Type != graph.NodeDependency {
				continue
			}
			edges, e := c.GetEdges(ctx, n.ID, graph.EdgeImports)
			if e != nil {
				return nil, e
			}
			for _, edge := range edges {
				if edge.SourceID != n.ID {
					continue
				}
				if target, e := c.GetNode(ctx, edge.TargetID); e == nil && target.FilePath != "" {
					if err := c.target(ctx, target.FilePath); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	all := map[string]bool{}
	for p := range c.paths {
		all[p] = true
	}
	for p := range c.targets {
		all[p] = true
	}
	return ordered(all), nil
}
