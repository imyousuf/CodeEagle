package linker

import (
	"context"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// linkAPICalls matches NodeDependency nodes with kind=api_call to
// NodeAPIEndpoint nodes, creating EdgeConsumes edges and service-level
// EdgeDependsOn edges.
func (l *Linker) linkAPICalls(ctx context.Context) (int, error) {
	// Query all API call dependency nodes.
	apiCalls, err := l.store.QueryNodes(ctx, graph.NodeFilter{
		Type:       graph.NodeDependency,
		Properties: map[string]string{"kind": "api_call"},
	})
	if err != nil {
		return 0, err
	}
	if len(apiCalls) == 0 {
		return 0, nil
	}

	// Query all API endpoint nodes.
	endpoints, err := l.store.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeAPIEndpoint})
	if err != nil {
		return 0, err
	}
	if len(endpoints) == 0 {
		return 0, nil
	}

	// Keep all endpoints at a path: different methods and services frequently
	// share a URL. A map to one node silently picked an arbitrary destination.
	var endpointIndex []apiEndpointPath
	for _, ep := range endpoints {
		fullPath := ep.Properties["full_path"]
		if fullPath == "" {
			fullPath = ep.Properties["path"]
		}
		if fullPath == "" {
			continue
		}
		normalized := normalizeAPIPath(fullPath)
		endpointIndex = append(endpointIndex, apiEndpointPath{node: ep, path: normalized, segments: urlSegments(normalized)})
		// A directory-level mount can be incomplete when multiple routers are
		// registered there. Keep the declared route as weaker suffix evidence.
		if raw := normalizeAPIPath(ep.Properties["path"]); ep.Properties["path"] != "" && raw != normalized {
			endpointIndex = append(endpointIndex, apiEndpointPath{node: ep, path: raw, segments: urlSegments(raw)})
		}
	}
	sort.Slice(endpointIndex, func(i, j int) bool { return endpointIndex[i].node.ID < endpointIndex[j].node.ID })

	// Query services for service-level edge creation.
	services, err := l.store.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeService})
	if err != nil {
		return 0, err
	}

	// Track service-level edges to avoid duplicates.
	serviceDeps := make(map[string]bool)
	resolved := 0

	for _, call := range apiCalls {
		if !l.selected(call) {
			continue
		}
		callPath := call.Properties["path"]
		if callPath == "" || strings.EqualFold(callPath, "UNKNOWN") {
			continue
		}

		normalized := normalizeAPIPath(callPath)
		matches := matchAPICandidates(normalized, call.Properties["http_method"], endpointIndex)
		if len(matches) == 0 {
			continue
		}
		confidence := "static"
		if len(matches) > 1 {
			confidence = "low"
		}
		if len(matches) == 1 && matches[0].Properties["full_path"] != "" {
			full := normalizeAPIPath(matches[0].Properties["full_path"])
			if apiPathScore(normalized, urlSegments(normalized), apiEndpointPath{path: full, segments: urlSegments(full)}) == 0 {
				confidence = "low"
			}
		}
		for _, ep := range matches {

			// Create EdgeConsumes from the calling dependency → endpoint.
			consumeEdge := &graph.Edge{
				ID:       graph.NewNodeID(string(graph.EdgeConsumes), call.ID, ep.ID),
				Type:     graph.EdgeConsumes,
				SourceID: call.ID,
				TargetID: ep.ID,
				Properties: map[string]string{
					"resolved":   strconv.FormatBool(confidence != "low"),
					"confidence": confidence,
					"owner_path": call.FilePath,
				},
			}
			if err := l.store.AddEdge(ctx, consumeEdge); err != nil {
				continue
			}

			// Create service-level EdgeDependsOn if both sides have services.
			callerSvc := serviceAtPath(call.FilePath, services)
			endpointSvc := serviceAtPath(ep.FilePath, services)

			if confidence != "low" && callerSvc != nil && endpointSvc != nil && callerSvc.ID != endpointSvc.ID {
				depKey := callerSvc.ID + "→" + endpointSvc.ID
				if !serviceDeps[depKey] {
					depEdge := &graph.Edge{
						ID:       graph.NewNodeID(string(graph.EdgeDependsOn), callerSvc.ID, endpointSvc.ID),
						Type:     graph.EdgeDependsOn,
						SourceID: callerSvc.ID,
						TargetID: endpointSvc.ID,
						Properties: map[string]string{
							"kind":       "api_dependency",
							"owner_path": call.FilePath,
						},
					}
					if err := l.store.AddEdge(ctx, depEdge); err == nil {
						serviceDeps[depKey] = true
					}
				}
			}
		}

		resolved++
	}

	return resolved, nil
}

// paramPattern matches URL path parameters like {id}, :id, <id>.
var paramPattern = regexp.MustCompile(`\{[^}]+\}|:[a-zA-Z_][a-zA-Z0-9_]*|<[^>]+>`)

// normalizeURLPath normalizes a URL path for matching:
// - Lowercase
// - Strip trailing slash
// - Replace path parameters ({id}, :id, <id>) with *
func normalizeURLPath(p string) string {
	return strings.ToLower(normalizeAPIPath(p))
}

// URL hosts are removed before matching; path literals remain case sensitive.
func normalizeAPIPath(p string) string {
	p = strings.TrimSpace(p)
	if parsed, err := url.Parse(p); err == nil && parsed.Host != "" && (parsed.Scheme == "http" || parsed.Scheme == "https" || parsed.Scheme == "") {
		p = parsed.EscapedPath()
	}
	p, _, _ = strings.Cut(p, "?")
	p, _, _ = strings.Cut(p, "#")
	p = strings.ReplaceAll(p, "${", "{")
	p = strings.TrimRight(p, "/")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	// Replace path parameters with wildcard.
	p = paramPattern.ReplaceAllString(p, "*")
	return p
}

type apiEndpointPath struct {
	node     *graph.Node
	path     string
	segments []string
}

func urlSegments(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// Compare aligned suffixes by whole segment. Wildcards can stand for a host,
// gateway prefix or one path parameter; a static segment must anchor a match.
// Prefer full and then most-specific suffix matches, never map iteration order.
func apiPathScore(call string, a []string, ep apiEndpointPath) int {
	b := ep.segments
	n := min(len(a), len(b))
	if n == 0 {
		if call == "/" && ep.path == "/" {
			return 10000
		}
		return 0
	}
	anchors := 0
	for i := 1; i <= n; i++ {
		x, y := a[len(a)-i], b[len(b)-i]
		if x == "*" || y == "*" {
			continue
		}
		if x != y {
			return 0
		}
		anchors++
	}
	if anchors == 0 {
		return 0
	}
	score := anchors*100 + n
	if len(a) == len(b) {
		score += 10000
	}
	return score
}

func matchAPICandidates(callPath, method string, index []apiEndpointPath) []*graph.Node {
	a := urlSegments(callPath)
	method = strings.ToUpper(method)
	best := 0
	var matches []*graph.Node
	seen := map[string]bool{}
	for _, ep := range index {
		m := strings.ToUpper(ep.node.Properties["http_method"])
		if m == "" {
			m = strings.ToUpper(ep.node.Properties["method"])
		}
		if method != "" && method != "UNKNOWN" && method != "ANY" && m != "" && m != "ANY" && m != "UNKNOWN" && m != method {
			continue
		}
		score := apiPathScore(callPath, a, ep)
		if score > 0 && method != "" && method != "UNKNOWN" && method != "ANY" && method == m {
			score += 10
		}
		if score == 0 || score < best {
			continue
		}
		if score > best {
			matches = nil
			clear(seen)
			best = score
		}
		if !seen[ep.node.ID] {
			matches = append(matches, ep.node)
			seen[ep.node.ID] = true
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].ID < matches[j].ID })
	return matches
}

// matchSegments checks whether two URL segment slices match, treating *
// in either side as a wildcard that matches any single segment.
func matchSegments(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] == "*" || b[i] == "*" {
			continue
		}
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
