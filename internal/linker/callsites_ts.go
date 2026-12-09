package linker

import (
	"encoding/json"
	"path"
	"sort"
	"strings"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type tsModuleConfig struct {
	node     *graph.Node
	aliases  map[string][]string
	patterns []string
	err      error
}

func newTSModuleConfig(n *graph.Node) *tsModuleConfig {
	c := &tsModuleConfig{node: n}
	if value := n.Properties["paths"]; value != "" {
		c.err = json.Unmarshal([]byte(value), &c.aliases)
	}
	for p := range c.aliases {
		c.patterns = append(c.patterns, p)
	}
	sort.Slice(c.patterns, func(i, j int) bool {
		a, b := c.patterns[i], c.patterns[j]
		if strings.Contains(a, "*") != strings.Contains(b, "*") {
			return !strings.Contains(a, "*")
		}
		if len(a) != len(b) {
			return len(a) > len(b)
		}
		return a < b
	})
	return c
}

func (g *scriptRelations) nearestConfig(dir string) *tsModuleConfig {
	if c, ok := g.nearestConfigs[dir]; ok {
		return c
	}
	c := g.configs[dir]
	if c == nil {
		if parent := path.Dir(dir); parent != dir {
			c = g.nearestConfig(parent)
		}
	}
	g.nearestConfigs[dir] = c
	return c
}

func (g *scriptRelations) tsModules(file, spec string) ([]string, error) {
	key := scriptModuleKey{"typescript", path.Dir(file), spec}
	if files, ok := g.moduleCache[key]; ok {
		return files, nil
	}
	var bases []string
	if strings.HasPrefix(spec, ".") {
		bases = []string{path.Join(path.Dir(file), spec)}
	} else {
		if cfg := g.nearestConfig(path.Dir(file)); cfg != nil {
			if cfg.err != nil {
				return nil, cfg.err
			}
			nearest := cfg.node
			root := path.Join(path.Dir(nearest.FilePath), nearest.Properties["base_url"])
			for _, pattern := range cfg.patterns {
				wildcard := ""
				matches := pattern == spec
				if i := strings.Index(pattern, "*"); i >= 0 && strings.HasPrefix(spec, pattern[:i]) && strings.HasSuffix(spec, pattern[i+1:]) && len(spec) >= len(pattern)-1 {
					matches = true
					wildcard = spec[i : len(spec)-len(pattern[i+1:])]
				}
				if matches {
					for _, target := range cfg.aliases[pattern] {
						bases = append(bases, path.Join(root, strings.ReplaceAll(target, "*", wildcard)))
					}
					break
				}
			}
			if len(bases) == 0 && nearest.Properties["base_url"] != "" {
				bases = append(bases, path.Join(root, spec))
			}
		}
	}
	for _, base := range bases {
		candidates := []string{base}
		if strings.HasSuffix(base, ".js") {
			candidates = append([]string{strings.TrimSuffix(base, ".js") + ".ts", strings.TrimSuffix(base, ".js") + ".tsx"}, candidates...)
		}
		if path.Ext(base) == "" {
			for _, ext := range []string{".ts", ".tsx", ".js", ".jsx"} {
				candidates = append(candidates, base+ext)
			}
			for _, ext := range []string{".ts", ".tsx", ".js", ".jsx"} {
				candidates = append(candidates, path.Join(base, "index"+ext))
			}
		}
		for _, candidate := range candidates {
			ok, err := g.moduleFile(candidate)
			if err != nil {
				return nil, err
			}
			if ok {
				files := []string{candidate}
				g.moduleCache[key] = files
				return files, nil
			}
		}
	}
	g.moduleCache[key] = nil
	return nil, nil
}
func (g *scriptRelations) tsName(file, name, recv string, external bool, depth int) ([]*graph.Node, error) {
	key := scriptNameKey{file: file, name: name, recv: recv, external: external, depth: depth}
	if ns, ok := g.nameCache[key]; ok {
		return ns, nil
	}
	ns, err := g.tsNameUncached(file, name, recv, external, depth)
	if err == nil {
		g.nameCache[key] = ns
	}
	return ns, err
}
func (g *scriptRelations) tsNameUncached(file, name, recv string, external bool, depth int) ([]*graph.Node, error) {
	targets, err := g.named(file, name, recv)
	if err != nil {
		return nil, err
	}
	if external {
		var public []*graph.Node
		for _, n := range targets {
			allowed := n.Exported
			if recv != "" {
				for _, class := range g.symbols[file][recv] {
					if class.Exported {
						allowed = true
					}
				}
			}
			if allowed {
				public = append(public, n)
			}
		}
		targets = public
	}
	if len(targets) > 0 {
		return targets, nil
	}
	_, err = g.references(file)
	if err != nil {
		return nil, err
	}
	exported := name
	if recv != "" {
		exported = recv
	}
	for _, b := range g.bindings[file]["export_binding\x00"+exported] {
		nn, rr := b.Name, ""
		if recv != "" {
			nn = name
			rr = b.Name
		}
		if b.ImportPath == "" {
			next, err := g.named(file, nn, rr)
			if err != nil {
				return nil, err
			}
			targets = append(targets, next...)
			continue
		}
		if depth >= 1 {
			continue
		}
		files, err := g.tsModules(file, b.ImportPath)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			next, err := g.tsName(f, nn, rr, true, depth+1)
			if err != nil {
				return nil, err
			}
			targets = append(targets, next...)
		}
	}
	return targets, nil
}

func (g *scriptRelations) typescript(site FileIndexEntry) ([]*graph.Node, error) {
	if site.QualKind == "unknown" {
		return nil, nil
	}
	files := []string{site.FilePath}
	if site.ImportPath != "" {
		var err error
		files, err = g.tsModules(site.FilePath, site.ImportPath)
		if err != nil {
			return nil, err
		}
	}
	var out []*graph.Node
	for _, file := range files {
		ns, err := g.tsName(file, site.Name, site.RecvType, site.ImportPath != "", 0)
		if err != nil {
			return nil, err
		}
		out = append(out, ns...)
	}
	return out, nil
}
