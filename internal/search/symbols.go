package search

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

type SymbolRequest = kitsearch.SymbolRequest
type SymbolHit = kitsearch.SymbolHit
type SymbolResult = kitsearch.SymbolResult
type SymbolSearcher = kitsearch.SymbolSearcher

// Symbols uses persisted name/reference and adjacency indexes. The direct
// fallback shares one read transaction just like the daemon request handler.
func Symbols(ctx context.Context, store graph.Store, r SymbolRequest) (*SymbolResult, error) {
	if remote, ok := store.(SymbolSearcher); ok {
		return remote.SymbolSearch(ctx, r)
	}
	s, ok := store.(*embedded.BranchStore)
	if !ok {
		return nil, fmt.Errorf("symbol indexes unavailable")
	}
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" {
		return nil, fmt.Errorf("name is required")
	}
	switch r.Method {
	case "find_symbol", "refs", "callers", "impls":
	default:
		return nil, fmt.Errorf("unknown symbol operation %q", r.Method)
	}
	if r.Limit <= 0 {
		r.Limit = 20
	}
	if r.Limit > 200 {
		r.Limit = 200
	}
	result := &SymbolResult{View: s.WriteBranch(), Results: []SymbolHit{}}
	err := s.Snapshot(ctx, func(ctx context.Context) error {
		var err error
		result.Generation, err = s.Generation(ctx)
		if err != nil {
			return err
		}
		targets := map[string]*graph.Node{}
		// IDs are accepted as well as exact simple/qualified names.
		if n, e := s.GetNode(ctx, r.Name); e == nil {
			targets[n.ID] = n
		}
		for _, scope := range s.ReadBranches() {
			entries, e := s.View(scope, []string{scope}).SymbolsNamed(ctx, r.Name)
			if e != nil {
				return e
			}
			for _, entry := range entries {
				n, e := s.GetNode(ctx, entry.NodeID)
				if e == nil && (n.Name == r.Name || n.QualifiedName == r.Name) {
					targets[n.ID] = n
				}
			}
		}
		hits := map[string]SymbolHit{}
		add := func(n *graph.Node, target, kind string, resolved bool) {
			h := SymbolHit{ID: n.ID, Name: n.Name, QualifiedName: n.QualifiedName, Type: n.Type, FilePath: n.FilePath, Line: n.Line, TargetID: target, Kind: kind, Resolved: resolved}
			hits[n.ID+"\x00"+target+"\x00"+kind] = h
		}
		if r.Method == "find_symbol" {
			for _, n := range targets {
				add(n, "", "", false)
			}
		} else {
			names := map[string]bool{r.Name: true}
			for _, n := range targets {
				names[n.Name] = true
				if n.QualifiedName != "" {
					names[n.QualifiedName] = true
				}
				t := graph.EdgeType("")
				if r.Method == "callers" {
					t = graph.EdgeCalls
				}
				if r.Method == "impls" {
					t = graph.EdgeImplements
				}
				edges, e := s.GetEdges(ctx, n.ID, t)
				if e != nil {
					return e
				}
				for _, edge := range edges {
					if edge.TargetID != n.ID {
						continue
					}
					source, e := s.GetNode(ctx, edge.SourceID)
					if e == nil {
						add(source, n.ID, string(edge.Type), true)
					}
				}
			}
			if r.Method == "refs" {
				for _, scope := range s.ReadBranches() {
					for name := range names {
						entries, e := s.View(scope, []string{scope}).ReferencesTo(ctx, name)
						if e != nil {
							return e
						}
						for _, entry := range entries {
							n, e := s.GetNode(ctx, entry.NodeID)
							if e != nil {
								continue
							}
							// A fallback entry is evidence only if it belongs to the
							// visible version of the node (not its shadowed version).
							if n.Properties[graph.PropGraphSource] != scope {
								continue
							}
							add(n, "", entry.Kind, false)
						}
					}
				}
			}
		}
		for _, h := range hits {
			result.Results = append(result.Results, h)
		}
		sort.Slice(result.Results, func(i, j int) bool {
			a, b := result.Results[i], result.Results[j]
			if a.FilePath != b.FilePath {
				return a.FilePath < b.FilePath
			}
			if a.Line != b.Line {
				return a.Line < b.Line
			}
			if a.ID != b.ID {
				return a.ID < b.ID
			}
			if a.TargetID != b.TargetID {
				return a.TargetID < b.TargetID
			}
			return a.Kind < b.Kind
		})
		if len(result.Results) > r.Limit {
			result.Truncated = true
			result.Results = result.Results[:r.Limit]
		}
		return nil
	})
	return result, err
}
