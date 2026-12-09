package search

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/linker"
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
		if r.Method == "callers" {
			// Reuse main's materialized edges and indexes on an identical
			// worktree, preserving the requested view/generation metadata.
			s, err = s.MaterializedReadView(ctx)
			if err != nil {
				return err
			}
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
		lineNumbers := func(value string) []int {
			var lines []int
			for _, part := range strings.Split(value, ",") {
				if n, e := strconv.Atoi(part); e == nil && n > 0 {
					lines = append(lines, n)
				}
			}
			return lines
		}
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
			if i := strings.LastIndexByte(r.Name, '.'); i >= 0 {
				names[r.Name[i+1:]] = true
			}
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
					if edge.Properties["dispatch_truncated"] == "true" {
						result.Truncated = true
					}
					if r.Method == "refs" && edge.Type != graph.EdgeCalls && edge.Type != graph.EdgeImplements && edge.Type != graph.EdgeTests && edge.Type != graph.EdgeDocuments {
						continue
					}
					source, e := s.GetNode(ctx, edge.SourceID)
					if e == nil && source.Type != graph.NodePackage {
						positions := lineNumbers(edge.Properties["lines"])
						if r.Method == "refs" && edge.Type == graph.EdgeCalls && len(positions) > 0 {
							for _, line := range positions {
								h := SymbolHit{ID: source.ID, Name: source.Name, QualifiedName: source.QualifiedName, Type: source.Type, FilePath: source.FilePath, Line: line, Lines: []int{line}, TargetID: n.ID, Kind: string(edge.Type), Resolved: true, Confidence: edge.Properties["confidence"]}
								hits[source.ID+"\x00"+n.ID+"\x00site:"+strconv.Itoa(line)] = h
							}
						} else {
							add(source, n.ID, string(edge.Type), true)
							key := source.ID + "\x00" + n.ID + "\x00" + string(edge.Type)
							h := hits[key]
							h.Lines = positions
							h.Confidence = edge.Properties["confidence"]
							hits[key] = h
						}
					}
				}
			}
			if r.Method == "refs" || r.Method == "callers" {
				resolvedRefs := map[string][]*graph.Edge{}
				for _, scope := range s.ReadBranches() {
					for name := range names {
						entries, e := s.View(scope, []string{scope}).ReferencesTo(ctx, name)
						if e != nil {
							return e
						}
						positioned := map[string]bool{}
						for _, entry := range entries {
							if entry.Kind == "call" || entry.Kind == "reference" {
								positioned[entry.NodeID] = true
							}
						}
						for _, entry := range entries {
							// Resolved callers already came from adjacency above.
							// Only unknown calls and external imports without a
							// local target need source-node reads in this fallback.
							external := len(targets) == 0 && entry.QualKind == "import"
							if r.Method == "callers" && (entry.Kind != "call" || (entry.QualKind != "unknown" && !external)) {
								continue
							}
							n, e := s.GetNode(ctx, entry.NodeID)
							if e != nil {
								continue
							}
							// A fallback entry is evidence only if it belongs to the
							// visible version of the node (not its shadowed version).
							if n.Properties[graph.PropGraphSource] != scope {
								continue
							}
							if n.Type == graph.NodePackage {
								continue
							}
							if r.Method == "callers" {
								if len(targets) == 0 && entry.Kind == "call" && entry.QualKind == "import" && (r.Name == entry.Qual+"."+entry.Name || r.Name == entry.ImportPath+"."+entry.Name) {
									h := SymbolHit{ID: n.ID, Name: n.Name, QualifiedName: n.QualifiedName, Type: n.Type, FilePath: n.FilePath, Line: n.Line, Lines: []int{entry.Line}, Kind: string(graph.EdgeCalls), Resolved: true, Confidence: "static", Via: "external"}
									key := n.ID + "\x00external:" + entry.ImportPath
									if old, ok := hits[key]; ok {
										h.Lines = append(old.Lines, entry.Line)
										sort.Ints(h.Lines)
									}
									hits[key] = h
									continue
								}
								if entry.Kind != "call" || entry.QualKind != "unknown" {
									continue
								}
								h := SymbolHit{ID: n.ID, Name: n.Name, QualifiedName: n.QualifiedName, Type: n.Type, FilePath: n.FilePath, Line: n.Line, Lines: []int{entry.Line}, Kind: "name-only", Via: "name-only"}
								key := n.ID + "\x00name-only"
								if old, ok := hits[key]; ok {
									h.Lines = append(old.Lines, entry.Line)
									sort.Ints(h.Lines)
								}
								hits[key] = h
								continue
							}
							if entry.Kind == "call" || entry.Kind == "reference" {
								if entry.QualKind == "unknown" || len(targets) == 0 {
									key := n.ID + "\x00name-only:" + strconv.Itoa(entry.Line)
									hits[key] = SymbolHit{ID: n.ID, Name: n.Name, QualifiedName: n.QualifiedName, Type: n.Type, FilePath: n.FilePath, Line: entry.Line, Lines: []int{entry.Line}, Kind: entry.Kind, Via: "name-only"}
									continue
								}
								es, ok := resolvedRefs[entry.FilePath]
								if !ok {
									var e error
									es, e = linker.ResolveGoReferences(ctx, s, entry.FilePath)
									if e != nil {
										return e
									}
									resolvedRefs[entry.FilePath] = es
								}
								for _, edge := range es {
									if edge.SourceID != entry.NodeID || targets[edge.TargetID] == nil {
										continue
									}
									has := false
									for _, line := range lineNumbers(edge.Properties["lines"]) {
										if line == entry.Line {
											has = true
										}
									}
									if !has {
										continue
									}
									key := n.ID + "\x00" + edge.TargetID + "\x00site:" + strconv.Itoa(entry.Line)
									if _, ok := hits[key]; !ok {
										hits[key] = SymbolHit{ID: n.ID, Name: n.Name, QualifiedName: n.QualifiedName, Type: n.Type, FilePath: n.FilePath, Line: entry.Line, Lines: []int{entry.Line}, Kind: entry.Kind, TargetID: edge.TargetID, Resolved: true, Confidence: edge.Properties["confidence"]}
									}
								}
								continue
							}
							if n.Language == "go" {
								if entry.Kind == "unresolved_calls" && !positioned[entry.NodeID] && entry.Line > 1 {
									h := SymbolHit{ID: n.ID, Name: n.Name, QualifiedName: n.QualifiedName, Type: n.Type, FilePath: n.FilePath, Line: entry.Line, Lines: []int{entry.Line}, Kind: entry.Kind, Via: "name-only"}
									hits[n.ID+"\x00legacy:"+strconv.Itoa(entry.Line)] = h
								}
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
			if (a.Via == "name-only") != (b.Via == "name-only") {
				return b.Via == "name-only"
			}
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
