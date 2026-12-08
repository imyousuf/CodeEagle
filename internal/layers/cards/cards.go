package cards

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"maps"
	"sort"
	"strings"
)

type PackageCard struct {
	KnownBodyDigest                      string            `json:"-"`
	Doc                                  string            `json:"doc,omitempty"`
	README                               string            `json:"readme,omitempty"`
	Signatures                           map[string]string `json:"signatures"`
	Endpoints, Imports, Importers, Tests []string
	Blobs                                []string `json:"-"`
}

func (c PackageCard) Clone() PackageCard { c.Signatures = maps.Clone(c.Signatures); return c }
func digest(v any) string                { b, _ := json.Marshal(v); return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

// Runtime dependency evidence stays in the card but outside the public-surface
// digest: changing a private import or test must not request an LLM refresh.
func (c PackageCard) SurfaceDigest() string {
	return digest(struct {
		Doc, README string
		Signatures  map[string]string
		Endpoints   []string
	}{c.Doc, c.README, c.Signatures, c.Endpoints})
}
func (c PackageCard) BodyDigest() string {
	if c.KnownBodyDigest != "" {
		return c.KnownBodyDigest
	}
	return digest(c.Blobs)
}
func unique(v []string) []string {
	sort.Strings(v)
	out := []string{}
	for _, s := range v {
		if s != "" && (len(out) == 0 || out[len(out)-1] != s) {
			out = append(out, s)
		}
	}
	return out
}
func BuildPackageCard(nodes []*graph.Node, readme string, importers []string) PackageCard {
	c := PackageCard{Signatures: map[string]string{}, Importers: unique(importers)}
	if readme != "" {
		c.Blobs = append(c.Blobs, "README\x00"+digest(readme))
	}
	readme = strings.TrimSpace(readme)
	for _, p := range strings.Split(readme, "\n\n") {
		p = strings.TrimSpace(p)
		if p != "" && !strings.HasPrefix(p, "#") {
			c.README = p
			break
		}
	}
	var docs []string
	for _, n := range nodes {
		switch n.Type {
		case graph.NodePackage, graph.NodeModule:
			if n.DocComment != "" {
				docs = append(docs, n.DocComment)
			}
		case graph.NodeFile:
			c.Blobs = append(c.Blobs, n.FilePath+"\x00"+n.Properties["content_hash"])
		case graph.NodeDependency:
			c.Imports = append(c.Imports, n.Name)
		case graph.NodeAPIEndpoint:
			c.Endpoints = append(c.Endpoints, n.Name+" "+n.Signature+" "+n.Properties["method"]+" "+n.Properties["path"])
		case graph.NodeTestFunction:
			c.Tests = append(c.Tests, n.Name)
		default:
			if n.Exported {
				key := n.QualifiedName
				if key == "" {
					key = n.Name
				}
				c.Signatures[key] = string(n.Type) + " " + n.Signature
			}
		}
	}
	c.Doc = strings.Join(unique(docs), "\n")
	c.Endpoints = unique(c.Endpoints)
	c.Imports = unique(c.Imports)
	c.Tests = unique(c.Tests)
	c.Blobs = unique(c.Blobs)
	return c
}
