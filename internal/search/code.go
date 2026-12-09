package search

import (
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
	"path/filepath"
)

// PackageKey deliberately includes the directory: identically named packages
// in different services and external Go test packages are distinct.
func PackageKey(n *graph.Node) string {
	return filepath.ToSlash(filepath.Clean(filepath.Dir(n.FilePath))) + "\x00" + n.Name
}
func packageOwners(nodes []*graph.Node) map[string]*graph.Node {
	refs := map[string]bool{}
	owners := map[string]*graph.Node{}
	for _, n := range nodes {
		if n != nil && n.Type == graph.NodePackage && n.Properties["summary_owner"] != "" {
			refs[PackageKey(n)+"\x00"+n.Properties["summary_owner"]] = true
		}
	}
	rank := func(n *graph.Node) int {
		if refs[PackageKey(n)+"\x00"+n.ID] || n.Properties["summary_owner"] == n.ID {
			return 2
		}
		if n.Properties["summary_owner"] == "" && (n.Properties["summary_text"] != "" || n.Properties["package_card"] != "") {
			return 1
		}
		return 0
	}
	for _, n := range nodes {
		if n == nil || n.Type != graph.NodePackage {
			continue
		}
		k := PackageKey(n)
		old := owners[k]
		if old == nil || rank(n) > rank(old) || rank(n) == rank(old) && (n.FilePath < old.FilePath || n.FilePath == old.FilePath && n.ID < old.ID) {
			owners[k] = n
		}
	}
	return owners
}

// CanonicalPackages collapses per-file package nodes without mutating the graph
// or changing the order of unrelated nodes. The summary owner wins; otherwise
// the lowest path (then ID) is the stable representative.
func CanonicalPackages(nodes []*graph.Node) []*graph.Node {
	owners := packageOwners(nodes)
	seen := map[string]bool{}
	out := make([]*graph.Node, 0, len(nodes))
	for _, n := range nodes {
		if n == nil {
			continue
		}
		if n.Type != graph.NodePackage {
			out = append(out, n)
			continue
		}
		k := PackageKey(n)
		if !seen[k] {
			seen[k] = true
			out = append(out, owners[k])
		}
	}
	return out
}
func DeduplicateResults(results []Hit) []Hit {
	nodes := make([]*graph.Node, 0, len(results))
	for _, h := range results {
		nodes = append(nodes, h.Node)
	}
	return canonicalHits(results, packageOwners(nodes))
}
func canonicalHits(results []Hit, owners map[string]*graph.Node) []Hit {
	out := make([]Hit, 0, len(results))
	for _, h := range results {
		if h.Node == nil {
			continue
		}
		if h.Node.Type == graph.NodePackage {
			if owner := owners[PackageKey(h.Node)]; owner != nil {
				h.Node = owner
			}
		}
		out = append(out, h)
	}
	return kitsearch.DeduplicateResults(out)
}
func dedupeKeywords(ctx context.Context, store graph.Store, k *Keywords) *Keywords {
	if k == nil {
		return nil
	}
	var packages []*graph.Node
	for _, h := range k.Hits {
		if h.Node.Type == graph.NodePackage {
			packages = append(packages, h.Node)
		}
	}
	if len(packages) == 0 {
		return k
	}
	if all, e := store.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodePackage}); e == nil {
		packages = all
	}
	owners := packageOwners(packages)
	out := make(map[string]*KeywordResult, len(k.Hits))
	for _, h := range k.Hits {
		copy := *h
		if h.Node.Type == graph.NodePackage {
			if n := owners[PackageKey(h.Node)]; n != nil {
				copy.Node = n
			}
		}
		old := out[copy.Node.ID]
		if old == nil || copy.Share > old.Share || copy.Share == old.Share && copy.MatchCount > old.MatchCount {
			out[copy.Node.ID] = &copy
		}
	}
	copy := *k
	copy.Hits = out
	return &copy
}

type canonicalVectors struct {
	VectorSearcher
	owners map[string]*graph.Node
}

func (v canonicalVectors) Search(ctx context.Context, q string, k int) ([]Hit, error) {
	hits, e := v.VectorSearcher.Search(ctx, q, k)
	return canonicalHits(hits, v.owners), e
}
func hybridPackages(ctx context.Context, store graph.Store, vs VectorSearcher, query string, opts HybridOptions) (*HybridResult, error) {
	if len(opts.Types) > 0 && !opts.Types[graph.NodePackage] {
		return kitsearch.Hybrid(ctx, store, vs, query, opts)
	}
	nodes, e := store.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodePackage})
	if e != nil {
		return nil, e
	}
	owners := packageOwners(nodes)
	if len(owners) < len(nodes) {
		keep := opts.Keep
		opts.Keep = func(n *graph.Node) bool {
			if n.Type == graph.NodePackage {
				if owner := owners[PackageKey(n)]; owner != nil && owner.ID != n.ID {
					return false
				}
			}
			return keep == nil || keep(n)
		}
		vs = canonicalVectors{vs, owners}
	}
	return kitsearch.Hybrid(ctx, store, vs, query, opts)
}
