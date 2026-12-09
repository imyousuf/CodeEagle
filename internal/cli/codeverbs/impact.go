package codeverbs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/imyousuf/CodeEagle/internal/answer"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/spf13/cobra"
)

const (
	impactDefaultLimit          = 100
	impactMaxLimit              = 1000
	impactMaxDepth              = 3
	impactMaxVisited            = 500
	impactMaxCallersPerPkgLine  = 5
	impactMaxTestsInline        = 5
	impactMaxTestFilesInline    = 3
	impactMaxTestPreview        = 3
	impactMaxCallSitesPerCaller = 3
	impactMaxUnresolvedInline   = 5
)

// ImpactRequest carries parameters for the impact verb. Fields shared with
// Request (Target, Names, In, JSON, Fresh, Budget, Limit) intentionally keep
// identical JSON names and types so dispatchCodeVerb inspects Fresh cleanly.
type ImpactRequest struct {
	Target string   `json:"target,omitempty"`
	Names  []string `json:"names,omitempty"`
	In     string   `json:"in,omitempty"`
	Depth  int      `json:"depth,omitempty"`
	Tests  bool     `json:"tests,omitempty"`
	JSON   bool     `json:"json,omitempty"`
	Fresh  bool     `json:"fresh,omitempty"`
	Budget int      `json:"budget,omitempty"`
	Limit  int      `json:"limit,omitempty"`
}

// ImpactNode describes a resolved target symbol or file definition.
type ImpactNode struct {
	Name          string         `json:"name"`
	QualifiedName string         `json:"qualified_name,omitempty"`
	Type          graph.NodeType `json:"type"`
	FilePath      string         `json:"file_path"`
	Line          int            `json:"line,omitempty"`
	EndLine       int            `json:"end_line,omitempty"`
	Package       string         `json:"package,omitempty"`
	Signature     string         `json:"signature,omitempty"`
}

// ImpactCaller describes a caller, implementor, test, or unresolved call site.
type ImpactCaller struct {
	Name          string         `json:"name"`
	QualifiedName string         `json:"qualified_name,omitempty"`
	Type          graph.NodeType `json:"type"`
	FilePath      string         `json:"file_path"`
	Line          int            `json:"line,omitempty"`
	Lines         []int          `json:"lines,omitempty"`
	Package       string         `json:"package,omitempty"`
	Via           string         `json:"via,omitempty"`
	Confidence    string         `json:"confidence,omitempty"`
	Depth         int            `json:"depth,omitempty"`
	Resolved      bool           `json:"resolved"`
}

// ImpactPackageGroup groups production callers belonging to one package/dir.
type ImpactPackageGroup struct {
	Dir          string         `json:"dir"`
	Name         string         `json:"name,omitempty"`
	Service      string         `json:"service,omitempty"`
	TotalCallers int            `json:"total_callers"`
	FileCount    int            `json:"file_count"`
	Files        []string       `json:"files"`
	Callers      []ImpactCaller `json:"callers"`
	Omitted      int            `json:"omitted,omitempty"`
}

// ImpactEndpoint describes an API endpoint affected by the target or its callers.
type ImpactEndpoint struct {
	Name      string   `json:"name"`
	Method    string   `json:"method,omitempty"`
	Path      string   `json:"path,omitempty"`
	FilePath  string   `json:"file_path"`
	Line      int      `json:"line,omitempty"`
	Via       string   `json:"via,omitempty"`
	ViaFile   string   `json:"via_file,omitempty"`
	Service   string   `json:"service,omitempty"`
	Consumers []string `json:"consumers,omitempty"`
}

// ImpactService summarizes impact on one service in the knowledge graph.
type ImpactService struct {
	Name              string   `json:"name"`
	FilePath          string   `json:"file_path,omitempty"`
	Owner             bool     `json:"owner,omitempty"`
	DependsOnTarget   bool     `json:"depends_on_target,omitempty"`
	Callers           int      `json:"callers,omitempty"`
	Packages          int      `json:"packages,omitempty"`
	Implementors      int      `json:"implementors,omitempty"`
	Tests             int      `json:"tests,omitempty"`
	Endpoints         int      `json:"endpoints,omitempty"`
	ConsumedEndpoints []string `json:"consumed_endpoints,omitempty"`
}

// ImpactEntry holds the computed impact for one requested target.
type ImpactEntry struct {
	Target            string               `json:"target"`
	Found             bool                 `json:"found"`
	Ambiguous         bool                 `json:"ambiguous,omitempty"`
	IsFile            bool                 `json:"is_file,omitempty"`
	Targets           []ImpactNode         `json:"targets,omitempty"`
	TotalCallers      int                  `json:"total_callers"`
	TotalPackages     int                  `json:"total_packages"`
	TotalImplementors int                  `json:"total_implementors,omitempty"`
	TotalTests        int                  `json:"total_tests"`
	TotalTestFiles    int                  `json:"total_test_files,omitempty"`
	TotalEndpoints    int                  `json:"total_endpoints"`
	TotalServices     int                  `json:"total_services"`
	TotalUnresolved   int                  `json:"total_unresolved,omitempty"`
	DispatchTruncated bool                 `json:"dispatch_truncated,omitempty"`
	Truncated         bool                 `json:"truncated,omitempty"`
	Files             []string             `json:"files"`
	Implementors      []ImpactCaller       `json:"implementors,omitempty"`
	Packages          []ImpactPackageGroup `json:"packages"`
	Unresolved        []ImpactCaller       `json:"unresolved,omitempty"`
	Tests             []ImpactCaller       `json:"tests"`
	Endpoints         []ImpactEndpoint     `json:"endpoints"`
	Services          []ImpactService      `json:"services"`
}

// ImpactResult is the structured JSON payload returned by the impact verb.
// View, Generation and PendingEmbeddings are populated by Stamp.
type ImpactResult struct {
	Roots             []string      `json:"roots,omitempty"`
	Method            string        `json:"method"`
	View              string        `json:"view"`
	Generation        uint64        `json:"generation"`
	PendingEmbeddings int           `json:"pending_embeddings"`
	Depth             int           `json:"depth"`
	Entries           []ImpactEntry `json:"entries"`
}

func init() {
	Register(Verb{
		Name:   "impact",
		Op:     "impact",
		CLI:    impactCommand,
		MCP:    impactTool{},
		Handle: handleImpact,
	})
}

func callImpact(ctx context.Context, r ImpactRequest) (json.RawMessage, error) {
	d, ok := ctx.Value(dispatchKey{}).(Dispatch)
	if !ok {
		return nil, fmt.Errorf("code verb dispatcher unavailable")
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return d(ctx, "impact", b)
}

func impactCommand() *cobra.Command {
	var r ImpactRequest
	cmd := &cobra.Command{
		Use:   "impact <target>...",
		Short: "Group depth-1 callers by package, tests, endpoints and services within budget",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req := r
			req.Target = ""
			req.Names = answer.SplitNames(args)
			data, err := callImpact(cmd.Context(), req)
			if err != nil {
				return err
			}
			return renderImpact(cmd.OutOrStdout(), data, req)
		},
	}
	cmd.Flags().StringVar(&r.In, "in", "", "restrict target resolution to a repository-relative file or directory")
	cmd.Flags().IntVar(&r.Depth, "depth", 1, "caller traversal depth (1..3)")
	cmd.Flags().BoolVar(&r.Tests, "tests", false, "expand all affected tests instead of collapsing large lists")
	cmd.Flags().BoolVar(&r.JSON, "json", false, "print structured JSON")
	cmd.Flags().BoolVar(&r.Fresh, "fresh", false, "index latest changes before answering")
	cmd.Flags().IntVar(&r.Budget, "budget", answer.DefaultBudget, "maximum characters of text output")
	cmd.Flags().IntVar(&r.Limit, "limit", impactDefaultLimit, "maximum items per section (1..1000)")
	return cmd
}

type impactTool struct{}

func (impactTool) Name() string { return "impact" }

func (impactTool) Description() string {
	return "Analyze change impact for one or more symbols or files: groups depth-1 callers by package, lists affected tests, API endpoints, and services within budget. json=true returns structured data."
}

func (impactTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"target": map[string]any{"type": "string", "description": "Symbol name, qualified name, node ID, or repository-relative file path"},
			"names":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of targets"},
			"in":     map[string]any{"type": "string", "description": "Restrict target resolution to a repository-relative file or directory"},
			"depth":  map[string]any{"type": "integer", "minimum": 1, "maximum": impactMaxDepth, "description": "Traversal depth (default 1)"},
			"tests":  map[string]any{"type": "boolean", "description": "Expand all affected tests instead of collapsing large lists"},
			"json":   map[string]any{"type": "boolean", "description": "Return structured JSON"},
			"fresh":  map[string]any{"type": "boolean", "description": "Index latest changes before answering"},
			"budget": map[string]any{"type": "integer", "minimum": 1, "description": "Maximum characters of text output"},
			"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": impactMaxLimit, "description": "Maximum items per section"},
		},
		"anyOf": []any{
			map[string]any{"required": []string{"target"}},
			map[string]any{"required": []string{"names"}},
		},
	}
}

func (impactTool) Execute(ctx context.Context, args map[string]any) (string, bool) {
	b, err := json.Marshal(args)
	if err != nil {
		return err.Error(), false
	}
	var r ImpactRequest
	if err := json.Unmarshal(b, &r); err != nil {
		return err.Error(), false
	}
	data, err := callImpact(ctx, r)
	if err != nil {
		return err.Error(), false
	}
	var out bytes.Buffer
	if err := renderImpact(&out, data, r); err != nil {
		return err.Error(), false
	}
	return out.String(), true
}

func decodeImpact(b json.RawMessage) (ImpactRequest, error) {
	var r ImpactRequest
	if err := json.Unmarshal(b, &r); err != nil {
		return r, err
	}
	r.Names = answer.SplitNames(append(r.Names, r.Target))
	if len(r.Names) == 0 {
		return r, fmt.Errorf("target is required")
	}
	if r.Depth == 0 {
		r.Depth = 1
	}
	if r.Depth < 1 || r.Depth > impactMaxDepth {
		return r, fmt.Errorf("depth must be 1..%d", impactMaxDepth)
	}
	if r.Limit == 0 {
		r.Limit = impactDefaultLimit
	}
	if r.Limit < 1 || r.Limit > impactMaxLimit {
		return r, fmt.Errorf("limit must be 1..%d", impactMaxLimit)
	}
	if r.Budget < 0 {
		return r, fmt.Errorf("budget cannot be negative")
	}
	if r.In != "" {
		cleaned := filepath.ToSlash(filepath.Clean(strings.TrimSpace(r.In)))
		if cleaned == ".." || strings.HasPrefix(cleaned, "../") || filepath.IsAbs(r.In) {
			return r, fmt.Errorf("in path must be repository-relative")
		}
		r.In = cleaned
	}
	return r, nil
}

func handleImpact(ctx context.Context, s graph.Store, raw json.RawMessage) (json.RawMessage, error) {
	req, err := decodeImpact(raw)
	if err != nil {
		return nil, err
	}
	view, _ := ctx.Value(viewKey{}).(View)

	// Reuse main's materialized edges on an unchanged dirty view so impact avoids
	// triggering an unnecessary overlay resolution pass.
	readStore := s
	var branchStore *embedded.BranchStore
	if bs, ok := s.(*embedded.BranchStore); ok {
		mat, err := bs.MaterializedReadView(ctx)
		if err != nil {
			return nil, err
		}
		readStore = mat
		branchStore = mat
	}

	idx, err := newImpactContext(ctx, readStore, branchStore, view.Roots)
	if err != nil {
		return nil, err
	}

	res := ImpactResult{
		Roots:   view.Roots,
		Method:  "impact",
		Depth:   req.Depth,
		Entries: make([]ImpactEntry, 0, len(req.Names)),
	}
	for _, target := range req.Names {
		entry, err := idx.analyzeTarget(ctx, target, req)
		if err != nil {
			return nil, err
		}
		res.Entries = append(res.Entries, entry)
	}
	return json.Marshal(res)
}

type impactContext struct {
	store     graph.Store
	branch    *embedded.BranchStore
	roots     []string
	nodeCache map[string]*graph.Node
	edgeCache map[string][]*graph.Edge
	endpoints []*graph.Node
	services  []*graph.Node
	svcScopes []serviceScope
	svcByID   map[string]*graph.Node
}

type serviceScope struct {
	svc  *graph.Node
	dir  string // normalized dir prefix ("" or "." for repo root)
	root bool
}

func newImpactContext(ctx context.Context, s graph.Store, bs *embedded.BranchStore, roots []string) (*impactContext, error) {
	endpoints, err := s.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeAPIEndpoint})
	if err != nil {
		return nil, err
	}
	sortNodes(endpoints)

	services, err := s.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeService})
	if err != nil {
		return nil, err
	}
	sortNodes(services)

	ic := &impactContext{
		store:     s,
		branch:    bs,
		roots:     roots,
		nodeCache: make(map[string]*graph.Node, len(endpoints)+len(services)+32),
		edgeCache: make(map[string][]*graph.Edge),
		endpoints: endpoints,
		services:  services,
		svcByID:   make(map[string]*graph.Node, len(services)),
	}
	for _, ep := range endpoints {
		ic.nodeCache[ep.ID] = ep
	}
	for _, svc := range services {
		ic.nodeCache[svc.ID] = svc
		ic.svcByID[svc.ID] = svc
		scope := serviceScope{svc: svc}
		if svc.FilePath != "" {
			rel := ic.relPath(svc.FilePath)
			dir := filepath.ToSlash(filepath.Dir(rel))
			if dir == "." || dir == "" {
				scope.root = true
			} else {
				scope.dir = dir
			}
		} else if svc.Name != "" {
			if svc.Name == "(root)" {
				scope.root = true
			} else {
				scope.dir = filepath.ToSlash(strings.Trim(svc.Name, "/"))
			}
		}
		ic.svcScopes = append(ic.svcScopes, scope)
	}
	// Longest prefix first for nested services (e.g., services/billing before root).
	sort.SliceStable(ic.svcScopes, func(i, j int) bool {
		a, b := ic.svcScopes[i], ic.svcScopes[j]
		if a.root != b.root {
			return !a.root
		}
		if len(a.dir) != len(b.dir) {
			return len(a.dir) > len(b.dir)
		}
		return a.svc.Name < b.svc.Name
	})
	return ic, nil
}

func (ic *impactContext) relPath(p string) string {
	if p == "" {
		return ""
	}
	p = filepath.ToSlash(p)
	for _, root := range ic.roots {
		if root == "" {
			continue
		}
		r := filepath.ToSlash(filepath.Clean(root))
		if strings.HasPrefix(p, r+"/") {
			return strings.TrimPrefix(p, r+"/")
		}
	}
	return filepath.ToSlash(filepath.Clean(p))
}

func (ic *impactContext) getNode(ctx context.Context, id string) *graph.Node {
	if n, ok := ic.nodeCache[id]; ok {
		return n
	}
	n, err := ic.store.GetNode(ctx, id)
	if err != nil {
		ic.nodeCache[id] = nil
		return nil
	}
	ic.nodeCache[id] = n
	return n
}

func (ic *impactContext) getEdges(ctx context.Context, nodeID string) ([]*graph.Edge, error) {
	if edges, ok := ic.edgeCache[nodeID]; ok {
		return edges, nil
	}
	edges, err := ic.store.GetEdges(ctx, nodeID, "")
	if err != nil {
		return nil, err
	}
	ic.edgeCache[nodeID] = edges
	return edges, nil
}

func (ic *impactContext) serviceForPath(filePath string) *graph.Node {
	if filePath == "" || len(ic.svcScopes) == 0 {
		return nil
	}
	rel := ic.relPath(filePath)
	for _, sc := range ic.svcScopes {
		if sc.root {
			return sc.svc
		}
		if sc.dir != "" && (rel == sc.dir || strings.HasPrefix(rel, sc.dir+"/")) {
			return sc.svc
		}
	}
	return nil
}

func impactTargetNode(n *graph.Node) bool {
	if n == nil {
		return false
	}
	if symbol(n) {
		return true
	}
	switch n.Type {
	case graph.NodeAPIEndpoint, graph.NodeDBModel, graph.NodeDomainModel, graph.NodeDTO, graph.NodeViewModel, graph.NodeService:
		return true
	}
	return false
}

// resolveTargets locates target nodes by ID, exact symbol/qualified name, or
// repository-relative file path without performing a full graph scan when the
// BranchStore symbol index is available.
func (ic *impactContext) resolveTargets(ctx context.Context, target, in string) (nodes []*graph.Node, isFile bool, err error) {
	seen := map[string]bool{}
	add := func(n *graph.Node) {
		if n == nil || seen[n.ID] {
			return
		}
		if in != "" && !under(ic.relPath(n.FilePath), in) {
			return
		}
		seen[n.ID] = true
		ic.nodeCache[n.ID] = n
		nodes = append(nodes, n)
	}

	// 1. Exact node ID lookup (O(1)).
	if n := ic.getNode(ctx, target); n != nil && (impactTargetNode(n) || n.Type == graph.NodeFile || n.Type == graph.NodeTestFile) {
		if n.Type == graph.NodeFile || n.Type == graph.NodeTestFile {
			isFile = true
		}
		add(n)
		return nodes, isFile, nil
	}

	// 2. Indexed symbol lookup on BranchStore (O(matches)).
	if ic.branch != nil {
		for _, scope := range ic.branch.ReadBranches() {
			entries, e := ic.branch.View(scope, []string{scope}).SymbolsNamed(ctx, target)
			if e != nil {
				return nil, false, e
			}
			for _, entry := range entries {
				n := ic.getNode(ctx, entry.NodeID)
				if n == nil || !impactTargetNode(n) {
					continue
				}
				if n.Name == target || n.QualifiedName == target || (n.Type == graph.NodeAPIEndpoint && n.Properties["path"] == target) {
					add(n)
				}
			}
		}
		// Check services and endpoints already loaded in memory (tiny slices).
		for _, svc := range ic.services {
			if svc.Name == target || svc.QualifiedName == target {
				add(svc)
			}
		}
		for _, ep := range ic.endpoints {
			if ep.Name == target || ep.Properties["path"] == target || ep.Properties["full_path"] == target {
				add(ep)
			}
		}
	}

	// 3. Exact file-path lookup via file index when no symbol matched.
	if len(nodes) == 0 {
		cleanPath := filepath.ToSlash(filepath.Clean(target))
		if fileNodes, e := ic.store.QueryNodes(ctx, graph.NodeFilter{FilePath: cleanPath}); e == nil && len(fileNodes) > 0 {
			isFile = true
			for _, n := range fileNodes {
				if impactTargetNode(n) || n.Type == graph.NodeFile || n.Type == graph.NodeTestFile {
					add(n)
				}
			}
			if len(nodes) > 0 {
				sortNodes(nodes)
				return nodes, true, nil
			}
		}
	}

	// 4. Fallback NameMatch query for non-BranchStore stores (e.g., memstore) or
	// BranchStore tests populated directly via AddNode without ReplaceFile.
	if len(nodes) == 0 {
		short := target
		if i := strings.LastIndexByte(target, '.'); i >= 0 && i+1 < len(target) {
			short = target[i+1:]
		}
		matched, e := ic.store.QueryNodes(ctx, graph.NodeFilter{
			NameMatch: func(name string) bool {
				return name == target || name == short
			},
		})
		if e != nil {
			return nil, false, e
		}
		for _, n := range matched {
			if !impactTargetNode(n) {
				continue
			}
			if n.ID == target || n.Name == target || n.QualifiedName == target {
				add(n)
			}
		}
	}

	sortNodes(nodes)
	return nodes, isFile, nil
}

func (ic *impactContext) analyzeTarget(ctx context.Context, target string, req ImpactRequest) (ImpactEntry, error) {
	entry := ImpactEntry{
		Target:    target,
		Files:     []string{},
		Packages:  []ImpactPackageGroup{},
		Tests:     []ImpactCaller{},
		Endpoints: []ImpactEndpoint{},
		Services:  []ImpactService{},
	}

	targets, isFile, err := ic.resolveTargets(ctx, target, req.In)
	if err != nil {
		return entry, err
	}
	if len(targets) == 0 {
		return entry, nil
	}

	entry.Found = true
	entry.IsFile = isFile

	fileSet := map[string]bool{}
	addFile := func(p string) {
		rel := ic.relPath(p)
		if rel != "" {
			fileSet[rel] = true
		}
	}

	for _, t := range targets {
		addFile(t.FilePath)
		if isFile && (t.Type == graph.NodeFile || t.Type == graph.NodeTestFile) {
			continue
		}
		entry.Targets = append(entry.Targets, ImpactNode{
			Name:          t.Name,
			QualifiedName: t.QualifiedName,
			Type:          t.Type,
			FilePath:      ic.relPath(t.FilePath),
			Line:          t.Line,
			EndLine:       t.EndLine,
			Package:       t.Package,
			Signature:     t.Signature,
		})
	}

	// Keep ambiguous symbol definitions separate: never merge unrelated symbols.
	if !isFile && len(targets) > 1 {
		entry.Ambiguous = true
		entry.Files = sortedKeys(fileSet)
		return entry, nil
	}

	// Track impacted entities keyed by node ID.
	seedIDs := map[string]bool{}
	for _, t := range targets {
		seedIDs[t.ID] = true
	}

	callersByID := map[string]ImpactCaller{}
	callerNodesByID := map[string]*graph.Node{}
	testsByID := map[string]ImpactCaller{}
	implsByID := map[string]ImpactCaller{}
	implNodesByID := map[string]*graph.Node{}
	unresolvedByID := map[string]ImpactCaller{}

	type epAcc struct {
		node      *graph.Node
		via       string
		viaFile   string
		consumers map[string]bool
	}
	endpointsByID := map[string]*epAcc{}
	addEndpoint := func(ep *graph.Node, via, viaFile string) {
		if ep == nil || ep.Type != graph.NodeAPIEndpoint {
			return
		}
		if _, ok := endpointsByID[ep.ID]; !ok {
			endpointsByID[ep.ID] = &epAcc{node: ep, via: via, viaFile: ic.relPath(viaFile), consumers: map[string]bool{}}
		}
		addFile(ep.FilePath)
	}

	// Bounded BFS up to req.Depth.
	type queueItem struct {
		node  *graph.Node
		depth int
	}
	queue := make([]queueItem, 0, len(targets))
	visited := make(map[string]int, len(targets))
	for _, t := range targets {
		queue = append(queue, queueItem{node: t, depth: 0})
		visited[t.ID] = 0
		if t.Type == graph.NodeAPIEndpoint {
			addEndpoint(t, "target", t.FilePath)
		}
	}

	mergeCaller := func(dst map[string]ImpactCaller, n *graph.Node, lines []int, via, confidence string, depth int, resolved bool) {
		addFile(n.FilePath)
		rel := ic.relPath(n.FilePath)
		if existing, ok := dst[n.ID]; ok {
			existing.Lines = mergeSortedInts(existing.Lines, lines)
			if depth > 0 && (existing.Depth == 0 || depth < existing.Depth) {
				existing.Depth = depth
			}
			if !existing.Resolved && resolved {
				existing.Resolved = true
				existing.Via = via
				existing.Confidence = confidence
			}
			dst[n.ID] = existing
			return
		}
		dst[n.ID] = ImpactCaller{
			Name:          n.Name,
			QualifiedName: n.QualifiedName,
			Type:          n.Type,
			FilePath:      rel,
			Line:          n.Line,
			Lines:         mergeSortedInts(nil, lines),
			Package:       n.Package,
			Via:           via,
			Confidence:    confidence,
			Depth:         depth,
			Resolved:      resolved,
		}
	}

	svcDependents := map[string]bool{}
	visitedCount := len(targets)

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		edges, err := ic.getEdges(ctx, cur.node.ID)
		if err != nil {
			return entry, err
		}

		// Check outgoing EdgeExposes on targets and affected callers/implementors.
		for _, edge := range edges {
			if edge.Type == graph.EdgeExposes && edge.SourceID == cur.node.ID {
				ep := ic.getNode(ctx, edge.TargetID)
				if ep != nil && ep.Type == graph.NodeAPIEndpoint {
					via := cur.node.Name
					if cur.node.QualifiedName != "" {
						via = cur.node.QualifiedName
					}
					addEndpoint(ep, via, cur.node.FilePath)
				}
			}
		}

		if cur.depth >= req.Depth {
			continue
		}
		nextDepth := cur.depth + 1

		for _, edge := range edges {
			if edge.TargetID != cur.node.ID {
				continue
			}
			if edge.Properties["dispatch_truncated"] == "true" {
				entry.DispatchTruncated = true
			}
			src := ic.getNode(ctx, edge.SourceID)
			if src == nil || seedIDs[src.ID] {
				continue
			}

			lines := parseImpactLineNumbers(edge.Properties["lines"])
			conf := edge.Properties["confidence"]

			switch edge.Type {
			case graph.EdgeCalls:
				if src.Type == graph.NodePackage {
					continue
				}
				if conf == "" {
					conf = "static"
				}
				if isTest(src) {
					mergeCaller(testsByID, src, lines, string(edge.Type), conf, nextDepth, true)
					continue
				}
				mergeCaller(callersByID, src, lines, string(edge.Type), conf, nextDepth, true)
				callerNodesByID[src.ID] = src
				if _, seen := visited[src.ID]; !seen {
					if visitedCount >= impactMaxVisited {
						entry.Truncated = true
						continue
					}
					visited[src.ID] = nextDepth
					visitedCount++
					queue = append(queue, queueItem{node: src, depth: nextDepth})
				}

			case graph.EdgeTests:
				if conf == "" {
					conf = "static"
				}
				mergeCaller(testsByID, src, lines, string(edge.Type), conf, nextDepth, true)

			case graph.EdgeImplements:
				if src.Type == graph.NodePackage {
					continue
				}
				if conf == "" {
					conf = edge.Properties["kind"]
				}
				if isTest(src) {
					mergeCaller(testsByID, src, lines, string(edge.Type), conf, nextDepth, true)
					continue
				}
				mergeCaller(implsByID, src, lines, string(edge.Type), conf, nextDepth, true)
				implNodesByID[src.ID] = src
				if _, seen := visited[src.ID]; !seen {
					if visitedCount >= impactMaxVisited {
						entry.Truncated = true
						continue
					}
					visited[src.ID] = nextDepth
					visitedCount++
					queue = append(queue, queueItem{node: src, depth: nextDepth})
				}

			case graph.EdgeConsumes:
				if cur.node.Type == graph.NodeAPIEndpoint {
					// Track consumer service / file directly on the endpoint.
					addFile(src.FilePath)
					if acc := endpointsByID[cur.node.ID]; acc != nil {
						if svc := ic.serviceForPath(src.FilePath); svc != nil {
							acc.consumers[svc.Name] = true
						} else if rel := ic.relPath(src.FilePath); rel != "" {
							acc.consumers[rel] = true
						}
					}
				} else if !isTest(src) && src.Type != graph.NodePackage {
					mergeCaller(callersByID, src, lines, string(edge.Type), conf, nextDepth, true)
					callerNodesByID[src.ID] = src
				}

			case graph.EdgeDependsOn:
				if cur.node.Type == graph.NodeService && src.Type == graph.NodeService {
					svcDependents[src.ID] = true
					addFile(src.FilePath)
				} else if cur.node.Type != graph.NodeFunction && cur.node.Type != graph.NodeMethod && src.Type != graph.NodePackage && src.Type != graph.NodeService {
					if isTest(src) {
						mergeCaller(testsByID, src, lines, string(edge.Type), conf, nextDepth, true)
					} else {
						mergeCaller(callersByID, src, lines, string(edge.Type), conf, nextDepth, true)
						callerNodesByID[src.ID] = src
					}
				}

			case graph.EdgeImports:
				if cur.node.Type == graph.NodeFile || cur.node.Type == graph.NodePackage || cur.node.Type == graph.NodeModule {
					if src.Type == graph.NodePackage {
						continue
					}
					if isTest(src) {
						mergeCaller(testsByID, src, lines, string(edge.Type), conf, nextDepth, true)
					} else {
						mergeCaller(callersByID, src, lines, string(edge.Type), conf, nextDepth, true)
						callerNodesByID[src.ID] = src
					}
				}
			}
		}
	}

	// Collect unresolvable (name-only) call sites from the BranchStore reference
	// index, matching search.Symbols' separation of resolved vs name-only hits.
	if ic.branch != nil {
		refNames := map[string]bool{}
		for _, t := range targets {
			if t.Type == graph.NodeFunction || t.Type == graph.NodeMethod || t.Type == graph.NodeInterface {
				if t.Name != "" {
					refNames[t.Name] = true
				}
			}
		}
		for _, scope := range ic.branch.ReadBranches() {
			scoped := ic.branch.View(scope, []string{scope})
			for name := range refNames {
				refs, e := scoped.ReferencesTo(ctx, name)
				if e != nil {
					return entry, e
				}
				for _, ref := range refs {
					if ref.Kind != "call" || ref.QualKind != "unknown" {
						continue
					}
					n := ic.getNode(ctx, ref.NodeID)
					if n == nil || seedIDs[n.ID] || n.Type == graph.NodePackage {
						continue
					}
					if n.Properties[graph.PropGraphSource] != scope {
						continue
					}
					// Skip if already resolved as a caller or test.
					if _, ok := callersByID[n.ID]; ok {
						continue
					}
					if _, ok := testsByID[n.ID]; ok {
						continue
					}
					var lines []int
					if ref.Line > 0 {
						lines = []int{ref.Line}
					}
					mergeCaller(unresolvedByID, n, lines, "name-only", "low", 1, false)
				}
			}
		}
	}

	// Discover endpoints whose handler property references a target or affected caller
	// (e.g., Go http.HandleFunc("/orders", HandleOrder) where EdgeExposes starts
	// at SetupRoutes rather than HandleOrder).
	affectedHandlers := make([]*graph.Node, 0, len(targets)+len(callerNodesByID)+len(implNodesByID))
	for _, t := range targets {
		if t.Type == graph.NodeFunction || t.Type == graph.NodeMethod {
			affectedHandlers = append(affectedHandlers, t)
		}
	}
	for _, c := range callerNodesByID {
		if c.Type == graph.NodeFunction || c.Type == graph.NodeMethod {
			affectedHandlers = append(affectedHandlers, c)
		}
	}
	for _, impl := range implNodesByID {
		if impl.Type == graph.NodeFunction || impl.Type == graph.NodeMethod {
			affectedHandlers = append(affectedHandlers, impl)
		}
	}
	sortNodes(affectedHandlers)

	for _, ep := range ic.endpoints {
		if _, already := endpointsByID[ep.ID]; already {
			continue
		}
		handler := strings.TrimSpace(ep.Properties["handler"])
		if handler == "" {
			continue
		}
		for _, fn := range affectedHandlers {
			if ic.matchesEndpointHandler(ep, handler, fn) {
				via := fn.Name
				if fn.QualifiedName != "" {
					via = fn.QualifiedName
				}
				addEndpoint(ep, via, fn.FilePath)
				break
			}
		}
	}

	// For every impacted endpoint, resolve its owning service (via incoming
	// EdgeExposes from NodeService or path prefix) and API consumers (via incoming
	// EdgeConsumes).
	epOwnerSvc := map[string]*graph.Node{}
	epConsumerSvcs := map[string][]*graph.Node{}
	for epID, acc := range endpointsByID {
		edges, err := ic.getEdges(ctx, epID)
		if err != nil {
			return entry, err
		}
		for _, edge := range edges {
			if edge.TargetID != epID {
				continue
			}
			src := ic.getNode(ctx, edge.SourceID)
			if src == nil {
				continue
			}
			switch edge.Type {
			case graph.EdgeExposes:
				if src.Type == graph.NodeService {
					epOwnerSvc[epID] = src
				}
			case graph.EdgeConsumes:
				addFile(src.FilePath)
				if svc := ic.serviceForPath(src.FilePath); svc != nil {
					acc.consumers[svc.Name] = true
					epConsumerSvcs[epID] = append(epConsumerSvcs[epID], svc)
				} else if rel := ic.relPath(src.FilePath); rel != "" {
					acc.consumers[rel] = true
				}
			}
		}
		if epOwnerSvc[epID] == nil {
			epOwnerSvc[epID] = ic.serviceForPath(acc.node.FilePath)
		}
	}

	// Group depth-1 (and deeper when requested) production callers by package dir.
	type pkgAcc struct {
		dir     string
		name    string
		service string
		files   map[string]bool
		callers []ImpactCaller
	}
	pkgGroups := map[string]*pkgAcc{}
	for _, c := range callersByID {
		dir := packageDirKey(c.FilePath, c.Package)
		g, ok := pkgGroups[dir]
		if !ok {
			svcName := ""
			if svc := ic.serviceForPath(c.FilePath); svc != nil {
				svcName = svc.Name
			}
			g = &pkgAcc{
				dir:     dir,
				name:    c.Package,
				service: svcName,
				files:   map[string]bool{},
			}
			pkgGroups[dir] = g
		}
		if g.name == "" && c.Package != "" {
			g.name = c.Package
		}
		if c.FilePath != "" {
			g.files[c.FilePath] = true
		}
		g.callers = append(g.callers, c)
	}

	entry.TotalCallers = len(callersByID)
	entry.TotalPackages = len(pkgGroups)
	for _, g := range pkgGroups {
		sortImpactCallers(g.callers)
		omitted := 0
		shown := g.callers
		if len(shown) > req.Limit {
			omitted = len(shown) - req.Limit
			shown = shown[:req.Limit]
			entry.Truncated = true
		}
		entry.Packages = append(entry.Packages, ImpactPackageGroup{
			Dir:          g.dir,
			Name:         g.name,
			Service:      g.service,
			TotalCallers: len(g.callers),
			FileCount:    len(g.files),
			Files:        sortedKeys(g.files),
			Callers:      shown,
			Omitted:      omitted,
		})
	}
	sort.Slice(entry.Packages, func(i, j int) bool {
		a, b := entry.Packages[i], entry.Packages[j]
		if a.TotalCallers != b.TotalCallers {
			return a.TotalCallers > b.TotalCallers
		}
		if a.Dir != b.Dir {
			return a.Dir < b.Dir
		}
		return a.Name < b.Name
	})
	if len(entry.Packages) > req.Limit {
		entry.Packages = entry.Packages[:req.Limit]
		entry.Truncated = true
	}

	// Implementors.
	entry.TotalImplementors = len(implsByID)
	for _, im := range implsByID {
		entry.Implementors = append(entry.Implementors, im)
	}
	sortImpactCallers(entry.Implementors)
	if len(entry.Implementors) > req.Limit {
		entry.Implementors = entry.Implementors[:req.Limit]
		entry.Truncated = true
	}

	// Unresolved (name-only) call sites.
	entry.TotalUnresolved = len(unresolvedByID)
	for _, u := range unresolvedByID {
		entry.Unresolved = append(entry.Unresolved, u)
	}
	sortImpactCallers(entry.Unresolved)
	if len(entry.Unresolved) > req.Limit {
		entry.Unresolved = entry.Unresolved[:req.Limit]
		entry.Truncated = true
	}

	// Tests.
	entry.TotalTests = len(testsByID)
	testFileSet := map[string]bool{}
	for _, tc := range testsByID {
		entry.Tests = append(entry.Tests, tc)
		if tc.FilePath != "" {
			testFileSet[tc.FilePath] = true
		}
	}
	entry.TotalTestFiles = len(testFileSet)
	sortImpactCallers(entry.Tests)
	if len(entry.Tests) > req.Limit {
		entry.Tests = entry.Tests[:req.Limit]
		entry.Truncated = true
	}

	// Endpoints.
	entry.TotalEndpoints = len(endpointsByID)
	for epID, acc := range endpointsByID {
		ep := acc.node
		epPath := ep.Properties["full_path"]
		if epPath == "" {
			epPath = ep.Properties["path"]
		}
		method := ep.Properties["http_method"]
		displayName := ep.Name
		if method != "" && epPath != "" {
			displayName = method + " " + epPath
		}
		svcName := ""
		if svc := epOwnerSvc[epID]; svc != nil {
			svcName = svc.Name
		}
		entry.Endpoints = append(entry.Endpoints, ImpactEndpoint{
			Name:      displayName,
			Method:    method,
			Path:      epPath,
			FilePath:  ic.relPath(ep.FilePath),
			Line:      ep.Line,
			Via:       acc.via,
			ViaFile:   acc.viaFile,
			Service:   svcName,
			Consumers: sortedKeys(acc.consumers),
		})
	}
	sort.Slice(entry.Endpoints, func(i, j int) bool {
		a, b := entry.Endpoints[i], entry.Endpoints[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.FilePath != b.FilePath {
			return a.FilePath < b.FilePath
		}
		return a.Line < b.Line
	})
	if len(entry.Endpoints) > req.Limit {
		entry.Endpoints = entry.Endpoints[:req.Limit]
		entry.Truncated = true
	}

	// Services aggregation.
	type svcAcc struct {
		svc               *graph.Node
		owner             bool
		dependsOnTarget   bool
		callers           int
		pkgs              map[string]bool
		implementors      int
		tests             int
		endpoints         map[string]bool
		consumedEndpoints map[string]bool
	}
	svcMap := map[string]*svcAcc{}
	getSvcAcc := func(svc *graph.Node) *svcAcc {
		if svc == nil {
			return nil
		}
		acc, ok := svcMap[svc.ID]
		if !ok {
			acc = &svcAcc{
				svc:               svc,
				pkgs:              map[string]bool{},
				endpoints:         map[string]bool{},
				consumedEndpoints: map[string]bool{},
			}
			svcMap[svc.ID] = acc
		}
		return acc
	}

	for _, t := range targets {
		if t.Type == graph.NodeService {
			getSvcAcc(t).owner = true
		} else if svc := ic.serviceForPath(t.FilePath); svc != nil {
			getSvcAcc(svc).owner = true
		}
	}
	for _, c := range callersByID {
		if svc := ic.serviceForPath(c.FilePath); svc != nil {
			acc := getSvcAcc(svc)
			acc.callers++
			acc.pkgs[packageDirKey(c.FilePath, c.Package)] = true
		}
	}
	for _, im := range implsByID {
		if svc := ic.serviceForPath(im.FilePath); svc != nil {
			getSvcAcc(svc).implementors++
		}
	}
	for _, tc := range testsByID {
		if svc := ic.serviceForPath(tc.FilePath); svc != nil {
			getSvcAcc(svc).tests++
		}
	}
	for epID, acc := range endpointsByID {
		epName := acc.node.Name
		if m, p := acc.node.Properties["http_method"], firstNonEmpty(acc.node.Properties["full_path"], acc.node.Properties["path"]); m != "" && p != "" {
			epName = m + " " + p
		}
		if svc := epOwnerSvc[epID]; svc != nil {
			getSvcAcc(svc).endpoints[epName] = true
		}
		for _, cSvc := range epConsumerSvcs[epID] {
			getSvcAcc(cSvc).consumedEndpoints[epName] = true
		}
	}
	for svcID := range svcDependents {
		if svc := ic.svcByID[svcID]; svc != nil {
			getSvcAcc(svc).dependsOnTarget = true
		}
	}

	entry.TotalServices = len(svcMap)
	for _, acc := range svcMap {
		entry.Services = append(entry.Services, ImpactService{
			Name:              acc.svc.Name,
			FilePath:          ic.relPath(acc.svc.FilePath),
			Owner:             acc.owner,
			DependsOnTarget:   acc.dependsOnTarget,
			Callers:           acc.callers,
			Packages:          len(acc.pkgs),
			Implementors:      acc.implementors,
			Tests:             acc.tests,
			Endpoints:         len(acc.endpoints),
			ConsumedEndpoints: sortedKeys(acc.consumedEndpoints),
		})
	}
	sort.Slice(entry.Services, func(i, j int) bool {
		a, b := entry.Services[i], entry.Services[j]
		scoreA := a.Callers + a.Implementors + a.Endpoints + len(a.ConsumedEndpoints)
		scoreB := b.Callers + b.Implementors + b.Endpoints + len(b.ConsumedEndpoints)
		if scoreA != scoreB {
			return scoreA > scoreB
		}
		if a.DependsOnTarget != b.DependsOnTarget {
			return a.DependsOnTarget
		}
		if a.Tests != b.Tests {
			return a.Tests > b.Tests
		}
		if a.Owner != b.Owner {
			return a.Owner
		}
		return a.Name < b.Name
	})
	if len(entry.Services) > req.Limit {
		entry.Services = entry.Services[:req.Limit]
		entry.Truncated = true
	}

	entry.Files = sortedKeys(fileSet)
	return entry, nil
}

func (ic *impactContext) matchesEndpointHandler(ep *graph.Node, handler string, fn *graph.Node) bool {
	handler = strings.TrimSuffix(strings.TrimSpace(handler), "()")
	if handler == "" || fn == nil || fn.Name == "" {
		return false
	}
	if fn.QualifiedName != "" && handler == fn.QualifiedName {
		return true
	}
	epDir := filepath.ToSlash(filepath.Dir(ic.relPath(ep.FilePath)))
	fnDir := filepath.ToSlash(filepath.Dir(ic.relPath(fn.FilePath)))
	sameDir := epDir == fnDir

	epSvc := ic.serviceForPath(ep.FilePath)
	fnSvc := ic.serviceForPath(fn.FilePath)
	sameSvc := epSvc != nil && fnSvc != nil && epSvc.ID == fnSvc.ID

	if handler == fn.Name {
		return sameDir || sameSvc
	}
	if strings.HasSuffix(handler, "."+fn.Name) {
		qual := strings.TrimSuffix(handler, "."+fn.Name)
		if i := strings.LastIndexByte(qual, '.'); i >= 0 {
			qual = qual[i+1:]
		}
		if sameDir {
			return true
		}
		if fn.Package != "" && qual == fn.Package {
			return true
		}
		if recv := strings.TrimPrefix(fn.Properties["receiver"], "*"); recv != "" && strings.EqualFold(qual, recv) {
			return true
		}
		if fnDir != "." && qual == filepath.Base(fnDir) {
			return true
		}
		return sameSvc && len(fn.Name) >= 4
	}
	return false
}

func packageDirKey(filePath, pkgName string) string {
	if filePath != "" {
		dir := filepath.ToSlash(filepath.Dir(filePath))
		if dir != "" && dir != "." {
			return dir
		}
	}
	if pkgName != "" {
		return pkgName
	}
	return "."
}

func parseImpactLineNumbers(value string) []int {
	if value == "" {
		return nil
	}
	var lines []int
	for _, part := range strings.Split(value, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(part)); err == nil && n > 0 {
			lines = append(lines, n)
		}
	}
	return mergeSortedInts(nil, lines)
}

func mergeSortedInts(a, b []int) []int {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	combined := make([]int, 0, len(a)+len(b))
	combined = append(combined, a...)
	combined = append(combined, b...)
	sort.Ints(combined)
	out := combined[:0]
	for _, v := range combined {
		if v > 0 && (len(out) == 0 || out[len(out)-1] != v) {
			out = append(out, v)
		}
	}
	return out
}

func sortImpactCallers(cs []ImpactCaller) {
	sort.Slice(cs, func(i, j int) bool {
		a, b := cs[i], cs[j]
		if a.Resolved != b.Resolved {
			return a.Resolved
		}
		if a.Depth != b.Depth {
			return a.Depth < b.Depth
		}
		if a.FilePath != b.FilePath {
			return a.FilePath < b.FilePath
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.QualifiedName < b.QualifiedName
	})
}

func sortedKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// --- Text & JSON rendering ---

func renderImpact(w io.Writer, payload json.RawMessage, req ImpactRequest) error {
	if req.JSON {
		var value any
		if err := json.Unmarshal(payload, &value); err != nil {
			return err
		}
		return json.NewEncoder(w).Encode(value)
	}
	var res ImpactResult
	if err := json.Unmarshal(payload, &res); err != nil {
		return err
	}
	budget := req.Budget
	if budget <= 0 {
		budget = answer.DefaultBudget
	}
	_, err := io.WriteString(w, formatImpactText(res, req, budget))
	return err
}

type impactLine struct {
	text       string
	shortText  string
	isHeader   bool
	isSecHead  bool
	isPkgLine  bool
	isBlank    bool
	isNote     bool
	secID      int
	itemsCount int
	filesCount int
}

func formatImpactText(res ImpactResult, req ImpactRequest, budget int) string {
	var lines []impactLine
	nextSecID := 1
	for idx, entry := range res.Entries {
		if idx > 0 {
			lines = append(lines, impactLine{text: "", isBlank: true})
		}
		lines = append(lines, buildEntryLines(entry, res.Depth, req, &nextSecID)...)
	}
	if len(lines) == 0 {
		return "impact: no targets\n"
	}
	return fitImpactLines(lines, res, req, budget)
}

func buildEntryLines(e ImpactEntry, depth int, req ImpactRequest, nextSecID *int) []impactLine {
	var out []impactLine
	if !e.Found {
		out = append(out, impactLine{
			text:     fmt.Sprintf("impact %s: no matching symbol", e.Target),
			isHeader: true,
		})
		return out
	}

	if e.Ambiguous {
		out = append(out, impactLine{
			text:     fmt.Sprintf("impact %s: ambiguous (%s; use --in <dir> or qualified name)", e.Target, plural(len(e.Targets), "definition", "definitions")),
			isHeader: true,
		})
		secID := *nextSecID
		*nextSecID++
		for _, t := range e.Targets {
			sig := t.Signature
			if sig == "" {
				sig = string(t.Type) + " " + t.Name
			}
			out = append(out, impactLine{
				text:       fmt.Sprintf("  %s %s", formatNodeLoc(t.FilePath, t.Line), sig),
				secID:      secID,
				itemsCount: 1,
				filesCount: 1,
			})
		}
		return out
	}

	out = append(out, impactLine{
		text:     formatImpactHeader(e, depth),
		isHeader: true,
	})

	// 1. Implementors (for interfaces / base types).
	if e.TotalImplementors > 0 {
		secID := *nextSecID
		*nextSecID++
		out = append(out, impactLine{
			text:      fmt.Sprintf("implementors (%d):", e.TotalImplementors),
			isSecHead: true,
			secID:     secID,
		})
		for _, im := range e.Implementors {
			out = append(out, impactLine{
				text:       "  " + formatCallerItem(im, false),
				secID:      secID,
				itemsCount: 1,
				filesCount: 1,
			})
		}
	}

	// 2. Depth-1 (or multi-depth) production callers grouped by package.
	if e.TotalCallers > 0 {
		secID := *nextSecID
		*nextSecID++
		out = append(out, impactLine{
			text:      fmt.Sprintf("callers by package (%d in %s):", e.TotalCallers, plural(e.TotalPackages, "pkg", "pkgs")),
			isSecHead: true,
			secID:     secID,
		})
		for _, pkg := range e.Packages {
			full, short := formatPackageGroupLine(pkg, depth > 1)
			out = append(out, impactLine{
				text:       full,
				shortText:  short,
				isPkgLine:  true,
				secID:      secID,
				itemsCount: pkg.TotalCallers,
				filesCount: pkg.FileCount,
			})
		}
		if e.DispatchTruncated {
			out = append(out, impactLine{
				text:   "  note: interface dispatch capped at 50 implementations",
				isNote: true,
				secID:  secID,
			})
		}
	}

	// 3. Unresolved (name-only) call sites, clearly separated from resolved callers.
	if e.TotalUnresolved > 0 {
		secID := *nextSecID
		*nextSecID++
		show := min(len(e.Unresolved), impactMaxUnresolvedInline)
		parts := make([]string, 0, show+1)
		for _, u := range e.Unresolved[:show] {
			parts = append(parts, formatCallerItem(u, false))
		}
		if rem := e.TotalUnresolved - show; rem > 0 {
			parts = append(parts, fmt.Sprintf("+%d more", rem))
		}
		short := fmt.Sprintf("unresolved (name-only): %s", plural(e.TotalUnresolved, "call site", "call sites"))
		full := fmt.Sprintf("unresolved (name-only, %d): %s", e.TotalUnresolved, strings.Join(parts, ", "))
		out = append(out, impactLine{
			text:       full,
			shortText:  short,
			secID:      secID,
			itemsCount: e.TotalUnresolved,
		})
	}

	// 4. Tests.
	if e.TotalTests > 0 {
		testFiles := uniqueCallerFiles(e.Tests)
		totalTestFiles := max(e.TotalTestFiles, len(testFiles))
		collapse := !req.Tests && (e.TotalTests > impactMaxTestsInline || totalTestFiles > impactMaxTestFilesInline)
		if collapse {
			full, short := formatCollapsedImpactTests(e.TotalTests, totalTestFiles, testFiles)
			out = append(out, impactLine{
				text:       full,
				shortText:  short,
				itemsCount: e.TotalTests,
				filesCount: totalTestFiles,
			})
		} else {
			secID := *nextSecID
			*nextSecID++
			out = append(out, impactLine{
				text:      fmt.Sprintf("tests (%d in %s):", e.TotalTests, plural(totalTestFiles, "file", "files")),
				isSecHead: true,
				secID:     secID,
			})
			for _, tc := range e.Tests {
				label := formatCallerItem(tc, depth > 1)
				if tc.Via != "" {
					if tc.Confidence != "" {
						label += fmt.Sprintf(" [%s/%s]", tc.Via, tc.Confidence)
					} else {
						label += fmt.Sprintf(" [%s]", tc.Via)
					}
				}
				out = append(out, impactLine{
					text:       "  " + label,
					secID:      secID,
					itemsCount: 1,
					filesCount: 1,
				})
			}
		}
	}

	// 5. Endpoints.
	if e.TotalEndpoints > 0 {
		secID := *nextSecID
		*nextSecID++
		out = append(out, impactLine{
			text:      fmt.Sprintf("endpoints (%d):", e.TotalEndpoints),
			isSecHead: true,
			secID:     secID,
		})
		for _, ep := range e.Endpoints {
			out = append(out, impactLine{
				text:       "  " + formatEndpointLine(ep),
				shortText:  "  " + ep.Name,
				secID:      secID,
				itemsCount: 1,
				filesCount: 1,
			})
		}
	}

	// 6. Services.
	if e.TotalServices > 0 {
		secID := *nextSecID
		*nextSecID++
		out = append(out, impactLine{
			text:      fmt.Sprintf("services (%d):", e.TotalServices),
			isSecHead: true,
			secID:     secID,
		})
		for _, svc := range e.Services {
			out = append(out, impactLine{
				text:       "  " + formatServiceLine(svc),
				shortText:  "  " + svc.Name,
				secID:      secID,
				itemsCount: 1,
			})
		}
	}

	return out
}

func formatImpactHeader(e ImpactEntry, depth int) string {
	var subject string
	switch {
	case e.IsFile:
		subject = fmt.Sprintf("%s (file, %s)", e.Target, plural(len(e.Targets), "symbol", "symbols"))
	case len(e.Targets) == 1:
		t := e.Targets[0]
		name := t.Name
		if t.QualifiedName != "" && t.QualifiedName != t.Name {
			name = t.QualifiedName
		}
		loc := formatNodeLoc(t.FilePath, t.Line)
		if loc != "" {
			subject = fmt.Sprintf("%s (%s, %s)", name, t.Type, loc)
		} else {
			subject = fmt.Sprintf("%s (%s)", name, t.Type)
		}
	default:
		subject = e.Target
	}
	if depth > 1 {
		subject = strings.TrimSuffix(subject, ")") + fmt.Sprintf(", depth %d)", depth)
	}

	if e.TotalCallers == 0 && e.TotalImplementors == 0 && e.TotalTests == 0 && e.TotalEndpoints == 0 && e.TotalServices == 0 && e.TotalUnresolved == 0 {
		return fmt.Sprintf("impact %s — no callers, tests, endpoints or services", subject)
	}

	var counts []string
	if e.TotalImplementors > 0 {
		counts = append(counts, plural(e.TotalImplementors, "impl", "impls"))
	}
	counts = append(counts, fmt.Sprintf("%s in %s", plural(e.TotalCallers, "caller", "callers"), plural(e.TotalPackages, "pkg", "pkgs")))
	counts = append(counts, plural(e.TotalTests, "test", "tests"))
	counts = append(counts, plural(e.TotalEndpoints, "endpoint", "endpoints"))
	counts = append(counts, plural(e.TotalServices, "service", "services"))
	if e.TotalUnresolved > 0 {
		counts = append(counts, plural(e.TotalUnresolved, "unresolved", "unresolved"))
	}
	return fmt.Sprintf("impact %s — %s", subject, strings.Join(counts, ", "))
}

func formatNodeLoc(filePath string, line int) string {
	if filePath == "" {
		return ""
	}
	if line > 0 {
		return fmt.Sprintf("%s:%d", filePath, line)
	}
	return filePath
}

func formatCallerItem(c ImpactCaller, showDepth bool) string {
	name := c.Name
	if c.QualifiedName != "" && c.QualifiedName != c.Name {
		name = c.QualifiedName
	}
	loc := formatNodeLoc(c.FilePath, c.Line)
	var b strings.Builder
	if loc != "" {
		b.WriteString(loc)
		b.WriteByte(' ')
	}
	b.WriteString(name)
	if len(c.Lines) > 0 {
		b.WriteString(" (L")
		b.WriteString(formatIntList(c.Lines, impactMaxCallSitesPerCaller))
		b.WriteByte(')')
	}
	if showDepth && c.Depth > 1 {
		fmt.Fprintf(&b, " [d%d]", c.Depth)
	}
	return b.String()
}

func formatPackageGroupLine(pkg ImpactPackageGroup, showDepth bool) (full, short string) {
	label := pkg.Dir
	if pkg.Name != "" && pkg.Name != filepath.Base(pkg.Dir) && pkg.Name != pkg.Dir {
		label = fmt.Sprintf("%s (%s)", pkg.Dir, pkg.Name)
	}
	short = fmt.Sprintf("  %s: %s in %s", label, plural(pkg.TotalCallers, "caller", "callers"), plural(pkg.FileCount, "file", "files"))

	show := min(len(pkg.Callers), impactMaxCallersPerPkgLine)
	parts := make([]string, 0, show+1)
	for _, c := range pkg.Callers[:show] {
		parts = append(parts, formatCallerItem(c, showDepth))
	}
	if rem := pkg.TotalCallers - show; rem > 0 {
		parts = append(parts, fmt.Sprintf("+%d more", rem))
	}
	full = fmt.Sprintf("  %s (%d in %s): %s", label, pkg.TotalCallers, plural(pkg.FileCount, "file", "files"), strings.Join(parts, ", "))
	return full, short
}

func formatCollapsedImpactTests(total, totalFiles int, previewFiles []string) (full, short string) {
	if totalFiles == 0 {
		totalFiles = len(previewFiles)
	}
	short = fmt.Sprintf("tests: %d in %s  --tests to list", total, plural(totalFiles, "file", "files"))
	if len(previewFiles) == 0 {
		return short, short
	}
	preview := previewFiles
	if len(preview) > impactMaxTestPreview {
		preview = preview[:impactMaxTestPreview]
	}
	suffix := ""
	if rem := totalFiles - len(preview); rem > 0 {
		suffix = fmt.Sprintf(", +%d", rem)
	}
	full = fmt.Sprintf("tests: %d in %s (%s%s)  --tests to list",
		total, plural(totalFiles, "file", "files"), strings.Join(preview, ", "), suffix)
	return full, short
}

func formatEndpointLine(ep ImpactEndpoint) string {
	var meta []string
	if loc := formatNodeLoc(ep.FilePath, ep.Line); loc != "" {
		meta = append(meta, loc)
	}
	if ep.Via != "" && ep.Via != "target" {
		meta = append(meta, "via "+ep.Via)
	}
	line := ep.Name
	if len(meta) > 0 {
		line += " (" + strings.Join(meta, ", ") + ")"
	}
	if len(ep.Consumers) > 0 {
		line += " -> consumed by " + strings.Join(ep.Consumers, ", ")
	}
	return line
}

func formatServiceLine(svc ImpactService) string {
	var parts []string
	if svc.Callers > 0 {
		parts = append(parts, plural(svc.Callers, "caller", "callers"))
	}
	if svc.Packages > 0 {
		parts = append(parts, plural(svc.Packages, "pkg", "pkgs"))
	}
	if svc.Implementors > 0 {
		parts = append(parts, plural(svc.Implementors, "impl", "impls"))
	}
	if svc.Endpoints > 0 {
		parts = append(parts, plural(svc.Endpoints, "endpoint", "endpoints"))
	}
	if len(svc.ConsumedEndpoints) > 0 {
		parts = append(parts, "consumes "+strings.Join(svc.ConsumedEndpoints, ", "))
	}
	if svc.DependsOnTarget {
		parts = append(parts, "depends on target")
	}
	if svc.Tests > 0 {
		parts = append(parts, plural(svc.Tests, "test", "tests"))
	}
	if svc.Owner {
		parts = append(parts, "owner")
	}
	if len(parts) == 0 {
		return svc.Name
	}
	return fmt.Sprintf("%s (%s)", svc.Name, strings.Join(parts, ", "))
}

func formatIntList(nums []int, capN int) string {
	show := min(len(nums), capN)
	parts := make([]string, 0, show+1)
	for _, n := range nums[:show] {
		parts = append(parts, strconv.Itoa(n))
	}
	if rem := len(nums) - show; rem > 0 {
		parts = append(parts, fmt.Sprintf("+%d", rem))
	}
	return strings.Join(parts, ",")
}

func uniqueCallerFiles(cs []ImpactCaller) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range cs {
		if c.FilePath != "" && !seen[c.FilePath] {
			seen[c.FilePath] = true
			out = append(out, c.FilePath)
		}
	}
	sort.Strings(out)
	return out
}

func fitImpactLines(lines []impactLine, res ImpactResult, req ImpactRequest, budget int) string {
	shortened := make([]bool, len(lines))
	var pkgIndices []int
	var otherDroppable []int
	for i, l := range lines {
		if l.isHeader || l.isSecHead || l.isBlank || l.isNote {
			continue
		}
		if l.isPkgLine {
			pkgIndices = append(pkgIndices, i)
		} else {
			otherDroppable = append(otherDroppable, i)
		}
	}

	anyTruncated := false
	for _, e := range res.Entries {
		if e.Truncated {
			anyTruncated = true
			break
		}
	}

	render := func(keepPkgs, keepOther int) (string, int) {
		dropped := make([]bool, len(lines))
		droppedPkgsBySec := map[int]int{}
		droppedPkgCallersBySec := map[int]int{}
		for _, idx := range pkgIndices[keepPkgs:] {
			dropped[idx] = true
			sec := lines[idx].secID
			droppedPkgsBySec[sec]++
			droppedPkgCallersBySec[sec] += lines[idx].itemsCount
		}
		for _, idx := range otherDroppable[keepOther:] {
			dropped[idx] = true
		}

		activeSec := map[int]bool{}
		for i, l := range lines {
			if dropped[i] || l.isHeader || l.isSecHead || l.isBlank || l.isNote {
				continue
			}
			if l.secID > 0 {
				activeSec[l.secID] = true
			}
		}

		lastPkgInSec := map[int]int{}
		for i, l := range lines {
			if l.isPkgLine && !dropped[i] {
				lastPkgInSec[l.secID] = i
			}
		}

		var out []string
		omittedOther := 0
		omittedUnreportedPkgs := 0
		for i, l := range lines {
			if dropped[i] {
				if l.isPkgLine {
					if _, hasSurvivor := lastPkgInSec[l.secID]; !hasSurvivor {
						omittedUnreportedPkgs += max(l.itemsCount, 1)
					}
				} else {
					omittedOther += max(l.itemsCount, 1)
				}
				continue
			}
			if (l.isSecHead || l.isNote) && l.secID > 0 && !activeSec[l.secID] {
				continue
			}
			text := l.text
			if shortened[i] && l.shortText != "" {
				text = l.shortText
			}
			out = append(out, text)
			if l.isPkgLine && lastPkgInSec[l.secID] == i && droppedPkgsBySec[l.secID] > 0 {
				nextBudget := max(budget*2, 8000)
				out = append(out, fmt.Sprintf("  … +%s (%s; --budget %d)",
					plural(droppedPkgsBySec[l.secID], "more pkg", "more pkgs"),
					plural(droppedPkgCallersBySec[l.secID], "caller", "callers"),
					nextBudget))
			}
		}
		totalOmitted := omittedOther + omittedUnreportedPkgs
		if totalOmitted > 0 || anyTruncated {
			nextBudget := max(budget*2, 8000)
			if totalOmitted > 0 {
				out = append(out, fmt.Sprintf("… +%s omitted (--budget %d or --in <dir>)", plural(totalOmitted, "item", "items"), nextBudget))
			} else {
				nextLimit := max(req.Limit*2, 200)
				out = append(out, fmt.Sprintf("… results capped (--limit %d or --budget %d)", nextLimit, nextBudget))
			}
		}
		s := strings.Join(out, "\n") + "\n"
		return s, utf8.RuneCountInString(s)
	}

	text, n := render(len(pkgIndices), len(otherDroppable))
	if n <= budget {
		return text
	}

	// Step 1: progressively shorten verbose package/endpoint/service/test lines
	// while keeping every section visible.
	for i := len(lines) - 1; i >= 0; i-- {
		if !shortened[i] && lines[i].shortText != "" && lines[i].shortText != lines[i].text {
			shortened[i] = true
			if text, n = render(len(pkgIndices), len(otherDroppable)); n <= budget {
				return text
			}
		}
	}

	// Step 2: trim excess calling packages first so tests, endpoints, and
	// services remain visible on high-fan-out symbols.
	if len(pkgIndices) > 1 {
		if _, nMin := render(1, len(otherDroppable)); nMin <= budget {
			lo, hi := 1, len(pkgIndices)
			for lo < hi {
				mid := (lo + hi + 1) / 2
				if _, nm := render(mid, len(otherDroppable)); nm <= budget {
					lo = mid
				} else {
					hi = mid - 1
				}
			}
			text, _ = render(lo, len(otherDroppable))
			return text
		}
	}

	// Step 3: trim remaining sections (with at least 1 package if it fits, else 0).
	keepPkgs := min(1, len(pkgIndices))
	if keepPkgs == 1 {
		if _, n0 := render(1, 0); n0 > budget {
			keepPkgs = 0
		}
	}
	if _, n0 := render(keepPkgs, 0); n0 <= budget {
		lo, hi := 0, len(otherDroppable)
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if _, nm := render(keepPkgs, mid); nm <= budget {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		text, _ = render(keepPkgs, lo)
		return text
	}
	text, _ = render(0, 0)
	return text
}
