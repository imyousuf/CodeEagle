package codeverbs

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/layers/cards"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func init() {
	register("pkg", "Show the canonical package card and the freshness of its model summary", handler("pkg", packageView))
}
func packageView(_ context.Context, _ graph.Store, nodes []*graph.Node, r Request, target string) (Entry, error) {
	e := Entry{Target: target}
	owners := search.CanonicalPackages(nodes)
	var candidates []*graph.Node
	hasPackage := map[string]bool{}
	for _, n := range owners {
		if n.Type == graph.NodePackage {
			candidates = append(candidates, n)
			hasPackage[filepath.Dir(n.FilePath)] = true
		}
	}
	// Python/TS directories may have module nodes but no Package node/card.
	synthetic := map[string]*graph.Node{}
	for _, n := range nodes {
		dir := filepath.Dir(n.FilePath)
		if n.FilePath == "" || hasPackage[dir] || !symbol(n) {
			continue
		}
		if synthetic[dir] == nil {
			synthetic[dir] = &graph.Node{Type: graph.NodePackage, Name: filepath.Base(dir), Package: filepath.Base(dir), FilePath: n.FilePath, Language: n.Language}
		}
	}
	for _, n := range synthetic {
		candidates = append(candidates, n)
	}
	sortNodes(candidates)
	var selected []*graph.Node
	for _, owner := range candidates {
		dir := filepath.ToSlash(filepath.Dir(owner.FilePath))
		matches := target == dir || target == owner.Name || target == owner.Package || target == owner.QualifiedName
		for _, module := range nodes {
			if (module.Type == graph.NodeModule || module.Type == graph.NodeService) && filepath.Base(module.FilePath) == "go.mod" {
				rel, err := filepath.Rel(filepath.Dir(module.FilePath), filepath.Dir(owner.FilePath))
				if err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
					importPath := module.Name
					if rel != "." {
						importPath += "/" + filepath.ToSlash(rel)
					}
					matches = matches || target == importPath
				}
			}
		}
		if !matches {
			continue
		}
		selected = append(selected, owner)
	}
	e.Total = len(selected)
	e.Omitted = max(0, len(selected)-r.Limit)
	e.Truncated = e.Omitted > 0
	for i, owner := range selected {
		var facts []*graph.Node
		dir := filepath.Dir(owner.FilePath)
		for _, n := range nodes {
			if filepath.Dir(n.FilePath) != dir {
				continue
			}
			if owner.Language == "go" && n.Package != "" && owner.Name != "" && n.Package != owner.Name {
				continue
			}
			facts = append(facts, n)
		}
		e.Files = append(e.Files, nodeFiles(facts)...)
		if i >= r.Limit {
			continue
		}
		p := Package{Node: owner}
		stored := owner.Properties["package_card"]
		if stored == "" || json.Unmarshal([]byte(stored), &p.Card) != nil {
			p.Card = cards.BuildPackageCard(facts, "", nil)
			p.Computed = true
		}
		current := cards.BuildPackageCard(facts, p.Card.README, p.Card.Importers)
		currentJSON, _ := json.Marshal(current)
		storedJSON, _ := json.Marshal(p.Card)
		if !bytes.Equal(currentJSON, storedJSON) {
			p.Card = current
			p.Computed = true
		}
		p.Summary = owner.Properties["summary_text"]
		p.Stale = owner.Properties["stale"] == "true" || owner.Properties["approximate"] == "true"
		if p.Summary != "" {
			// Prefer the summary's actual digest, not a newer card's publication.
			surface := owner.Properties["summary_surface_digest"]
			body := owner.Properties["summary_body_digest"]
			p.Stale = p.Stale || surface == "" || body == "" || surface != current.SurfaceDigest() || body != current.BodyDigest()
		}
		e.Packages = append(e.Packages, p)
	}
	sort.Strings(e.Files)
	e.Files = uniqueStrings(e.Files)
	return e, nil
}
func uniqueStrings(in []string) []string {
	out := []string{}
	for _, s := range in {
		if len(out) == 0 || out[len(out)-1] != s {
			out = append(out, s)
		}
	}
	return out
}
