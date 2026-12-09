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

	"github.com/imyousuf/CodeEagle/internal/answer"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/spf13/cobra"
)

const flowDescription = "Trace upstream callers and downstream HTTP calls across services for an endpoint path or symbol"
const flowMaxVisited = 256
const flowMaxDepth = 4

// Flow paths contain execution-order nodes and the original directed graph
// edges, so a handler transition can retain its reverse Exposes evidence.
type FlowNode struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Type     graph.NodeType `json:"type"`
	FilePath string         `json:"file_path"`
	Line     int            `json:"line,omitempty"`
	Service  string         `json:"service,omitempty"`
	Method   string         `json:"http_method,omitempty"`
	Path     string         `json:"path,omitempty"`
}
type FlowEdge struct {
	Type       graph.EdgeType `json:"type"`
	SourceID   string         `json:"source_id"`
	TargetID   string         `json:"target_id"`
	Confidence string         `json:"confidence,omitempty"`
}
type FlowPath struct {
	RootID     string     `json:"root_id"`
	Nodes      []FlowNode `json:"nodes"`
	Edges      []FlowEdge `json:"edges"`
	Confidence string     `json:"confidence"`
}
type FlowEntry struct {
	Entry
	Found           bool       `json:"found"`
	Ambiguous       bool       `json:"ambiguous,omitempty"`
	TotalTargets    int        `json:"total_targets"`
	Upstream        []FlowPath `json:"upstream"`
	Downstream      []FlowPath `json:"downstream"`
	TotalUpstream   int        `json:"total_upstream"`
	TotalDownstream int        `json:"total_downstream"`
}
type FlowResult struct {
	Roots             []string    `json:"roots,omitempty"`
	Method            string      `json:"method"`
	View              string      `json:"view"`
	Generation        uint64      `json:"generation"`
	PendingEmbeddings int         `json:"pending_embeddings"`
	Entries           []FlowEntry `json:"entries"`
}

func init() {
	Register(Verb{Name: "flow", Op: "flow", CLI: flowCommand, MCP: flowTool{}, Handle: handleFlow})
}

func flowCommand() *cobra.Command {
	var r Request
	cmd := &cobra.Command{Use: "flow <endpoint-path|symbol>...", Short: flowDescription, Args: cobra.MinimumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		r.Names = answer.SplitNames(args)
		data, err := call(cmd.Context(), "flow", r)
		if err != nil {
			return err
		}
		return renderFlow(cmd.OutOrStdout(), data, r)
	}}
	cmd.Flags().StringVar(&r.In, "in", "", "restrict target definitions to a repository-relative file or directory")
	cmd.Flags().BoolVar(&r.JSON, "json", false, "print structured JSON")
	cmd.Flags().BoolVar(&r.Fresh, "fresh", false, "index latest changes before answering")
	cmd.Flags().IntVar(&r.Budget, "budget", answer.DefaultBudget, "maximum characters of text output")
	cmd.Flags().IntVar(&r.Limit, "limit", 100, "maximum paths per direction (up to 1000)")
	return cmd
}

type flowTool struct{}

func (flowTool) Name() string { return "flow" }
func (flowTool) Description() string {
	return flowDescription + ". Includes call sites, handlers and destination endpoints with locations; ambiguous links are labelled low confidence. Returns compact text; json=true returns structured paths."
}
func (flowTool) Parameters() map[string]any { return (tool{name: "flow"}).Parameters() }
func (flowTool) Execute(ctx context.Context, args map[string]any) (string, bool) {
	raw, err := json.Marshal(args)
	if err != nil {
		return err.Error(), false
	}
	var r Request
	if err = json.Unmarshal(raw, &r); err != nil {
		return err.Error(), false
	}
	data, err := call(ctx, "flow", r)
	if err != nil {
		return err.Error(), false
	}
	var out bytes.Buffer
	if err = renderFlow(&out, data, r); err != nil {
		return err.Error(), false
	}
	return out.String(), true
}

func handleFlow(ctx context.Context, s graph.Store, raw json.RawMessage) (json.RawMessage, error) {
	r, err := decode(raw)
	if err != nil {
		return nil, err
	}
	if r.In != "" && (filepath.IsAbs(r.In) || filepath.Clean(r.In) == ".." || strings.HasPrefix(filepath.ToSlash(filepath.Clean(r.In)), "../")) {
		return nil, fmt.Errorf("in path must be repository-relative")
	}
	var result FlowResult
	run := func(ctx context.Context) error {
		view, _ := ctx.Value(viewKey{}).(View)
		readStore := s
		var bs *embedded.BranchStore
		if branch, ok := s.(*embedded.BranchStore); ok {
			var e error
			bs, e = branch.MaterializedReadView(ctx)
			if e != nil {
				return e
			}
			readStore = bs
		}
		ic, e := newImpactContext(ctx, readStore, bs, view.Roots)
		if e != nil {
			return e
		}
		result = FlowResult{Method: "flow", Roots: view.Roots, Entries: []FlowEntry{}}
		for _, name := range r.Names {
			f := &flowContext{impactContext: ic, ctx: ctx, limit: r.Limit, seenPaths: map[string]bool{}}
			entry, e := f.analyze(name, r.In)
			if e != nil {
				return e
			}
			result.Entries = append(result.Entries, entry)
		}
		return ctx.Err()
	}
	if bs, ok := s.(*embedded.BranchStore); ok {
		err = bs.Snapshot(ctx, run)
	} else {
		err = run(ctx)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

type flowContext struct {
	*impactContext
	ctx         context.Context
	limit       int
	seenPaths   map[string]bool
	truncated   bool
	work        int
	symbolCache map[string][]*graph.Node
}

func (f *flowContext) allow() bool {
	f.work++
	if f.work > 4096 {
		f.truncated = true
		return false
	}
	return true
}

func (f *flowContext) symbols(name, in string) ([]*graph.Node, error) {
	if f.symbolCache == nil {
		f.symbolCache = map[string][]*graph.Node{}
	}
	key := name + "\x00" + in
	if ns, ok := f.symbolCache[key]; ok {
		return ns, nil
	}
	var ns []*graph.Node
	if f.branch != nil {
		seen := map[string]bool{}
		for _, scope := range f.branch.ReadBranches() {
			entries, err := f.branch.View(scope, []string{scope}).SymbolsNamed(f.ctx, name)
			if err != nil {
				return nil, err
			}
			for _, entry := range entries {
				n := f.getNode(f.ctx, entry.NodeID)
				if n != nil && !seen[n.ID] && (n.Name == name || n.QualifiedName == name) && (in == "" || under(f.relPath(n.FilePath), in)) {
					seen[n.ID] = true
					ns = append(ns, n)
				}
			}
		}
	} else {
		var err error
		ns, _, err = f.resolveTargets(f.ctx, name, in)
		if err != nil {
			return nil, err
		}
	}
	sortNodes(ns)
	f.symbolCache[key] = ns
	return ns, nil
}

func flowCallable(n *graph.Node) bool {
	if n == nil {
		return false
	}
	return n.Type == graph.NodeFunction || n.Type == graph.NodeMethod || n.Type == graph.NodeTestFunction || n.Type == graph.NodeModule
}
func flowEndpointPath(n *graph.Node) string {
	if p := n.Properties["full_path"]; p != "" {
		return p
	}
	return n.Properties["path"]
}
func (f *flowContext) roots(name, in string) ([]*graph.Node, error) {
	var nodes []*graph.Node
	seen := map[string]bool{}
	add := func(n *graph.Node) {
		if n != nil && !seen[n.ID] && (in == "" || under(f.relPath(n.FilePath), in)) {
			seen[n.ID] = true
			nodes = append(nodes, n)
		}
	}
	if n := f.getNode(f.ctx, name); n != nil {
		if flowCallable(n) || n.Type == graph.NodeAPIEndpoint || n.Properties["kind"] == "api_call" {
			add(n)
		}
	}
	method, path := "", name
	if m, p, ok := strings.Cut(name, " "); ok && strings.HasPrefix(p, "/") {
		method, path = strings.ToUpper(m), p
	}
	for _, ep := range f.endpoints {
		if ep.Name == name || strings.TrimRight(flowEndpointPath(ep), "/") == strings.TrimRight(path, "/") || strings.TrimRight(ep.Properties["path"], "/") == strings.TrimRight(path, "/") {
			if method == "" || strings.EqualFold(method, ep.Properties["http_method"]) {
				add(ep)
			}
		}
	}
	if len(nodes) == 0 {
		ns, err := f.symbols(name, in)
		if err != nil {
			return nil, err
		}
		for _, n := range ns {
			if flowCallable(n) {
				add(n)
			}
		}
	}
	sortNodes(nodes)
	return nodes, nil
}

func (f *flowContext) handlers(ep *graph.Node) ([]*graph.Node, error) {
	es, err := f.getEdges(f.ctx, ep.ID)
	if err != nil {
		return nil, err
	}
	var out []*graph.Node
	seen := map[string]bool{}
	handlerName := strings.TrimSuffix(ep.Properties["handler"], "()")
	if i := strings.LastIndexByte(handlerName, '.'); i >= 0 {
		handlerName = handlerName[i+1:]
	}
	for _, e := range es {
		if e.Type == graph.EdgeExposes && e.TargetID == ep.ID {
			n := f.getNode(f.ctx, e.SourceID)
			if flowCallable(n) && n.Type != graph.NodeModule && (handlerName == "" || handlerName == n.Name) && !seen[n.ID] {
				seen[n.ID] = true
				out = append(out, n)
			}
		}
	}
	if len(out) == 0 && ep.Properties["handler"] != "" {
		name := strings.TrimSuffix(ep.Properties["handler"], "()")
		if i := strings.LastIndexByte(name, '.'); i >= 0 {
			name = name[i+1:]
		}
		dir := filepath.ToSlash(filepath.Dir(ep.FilePath))
		ns, e := f.symbols(name, dir)
		if e != nil {
			return nil, e
		}
		for _, n := range ns {
			if flowCallable(n) && n.Type != graph.NodeModule && filepath.ToSlash(filepath.Dir(n.FilePath)) == dir {
				out = append(out, n)
			}
		}
	}
	sortNodes(out)
	return out, nil
}

func (f *flowContext) handlerEvidence(ep, fn *graph.Node) (*graph.Edge, error) {
	es, err := f.getEdges(f.ctx, ep.ID)
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		if e.Type == graph.EdgeExposes && e.SourceID == fn.ID && e.TargetID == ep.ID {
			return e, nil
		}
	}
	return &graph.Edge{Type: "Handler", SourceID: ep.ID, TargetID: fn.ID, Properties: map[string]string{"confidence": "low"}}, nil
}

func (f *flowContext) incoming(n *graph.Node, typ graph.EdgeType) ([]*graph.Edge, error) {
	es, err := f.getEdges(f.ctx, n.ID)
	if err != nil {
		return nil, err
	}
	var out []*graph.Edge
	for _, e := range es {
		if e.Type == typ && e.TargetID == n.ID {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *flowContext) path(root string, nodes []*graph.Node, edges []*graph.Edge) FlowPath {
	p := FlowPath{RootID: root, Nodes: []FlowNode{}, Edges: []FlowEdge{}, Confidence: "static"}
	for _, n := range nodes {
		service := ""
		if svc := f.serviceForPath(n.FilePath); svc != nil {
			service = svc.Name
		}
		p.Nodes = append(p.Nodes, FlowNode{ID: n.ID, Name: n.Name, Type: n.Type, FilePath: f.relPath(n.FilePath), Line: n.Line, Service: service, Method: n.Properties["http_method"], Path: flowEndpointPath(n)})
	}
	for _, e := range edges {
		confidence := e.Properties["confidence"]
		if confidence == "low" || e.Properties["resolved"] == "false" {
			p.Confidence = "low"
		}
		p.Edges = append(p.Edges, FlowEdge{Type: e.Type, SourceID: e.SourceID, TargetID: e.TargetID, Confidence: confidence})
	}
	return p
}
func (f *flowContext) addPath(paths *[]FlowPath, p FlowPath, direction string) {
	var ids []string
	for _, n := range p.Nodes {
		ids = append(ids, n.ID)
	}
	key := direction + "\x00" + p.RootID + "\x00" + strings.Join(ids, "\x00")
	if f.seenPaths[key] {
		return
	}
	f.seenPaths[key] = true
	if len(*paths) >= 1000 {
		f.truncated = true
		return
	}
	*paths = append(*paths, p)
}

func (f *flowContext) upstream(ep *graph.Node, root string, handler *graph.Node, paths *[]FlowPath) error {
	var handlerEdge *graph.Edge
	if handler != nil {
		var err error
		handlerEdge, err = f.handlerEvidence(ep, handler)
		if err != nil {
			return err
		}
	}
	add := func(nodes []*graph.Node, edges []*graph.Edge) {
		if handler != nil {
			nodes = append(nodes, handler)
			edges = append(edges, handlerEdge)
		}
		f.addPath(paths, f.path(root, nodes, edges), "upstream")
	}
	consumes, err := f.incoming(ep, graph.EdgeConsumes)
	if err != nil {
		return err
	}
	for _, consume := range consumes {
		if !f.allow() {
			return nil
		}
		if err := f.ctx.Err(); err != nil {
			return err
		}
		api := f.getNode(f.ctx, consume.SourceID)
		if api == nil || api.Properties["kind"] != "api_call" {
			continue
		}
		calls, err := f.incoming(api, graph.EdgeCalls)
		if err != nil {
			return err
		}
		if len(calls) == 0 {
			add([]*graph.Node{api, ep}, []*graph.Edge{consume})
		}
		for _, call := range calls {
			if !f.allow() {
				return nil
			}
			fn := f.getNode(f.ctx, call.SourceID)
			if !flowCallable(fn) {
				continue
			}
			callers, err := f.incoming(fn, graph.EdgeCalls)
			if err != nil {
				return err
			}
			added := false
			for _, edge := range callers {
				if !f.allow() {
					return nil
				}
				caller := f.getNode(f.ctx, edge.SourceID)
				if !flowCallable(caller) || caller.ID == fn.ID {
					continue
				}
				add([]*graph.Node{caller, fn, api, ep}, []*graph.Edge{edge, call, consume})
				added = true
			}
			if !added {
				add([]*graph.Node{fn, api, ep}, []*graph.Edge{call, consume})
			}
		}
	}
	return nil
}

func (f *flowContext) downstream(root string, start []*graph.Node, paths *[]FlowPath) error {
	type frame struct {
		nodes []*graph.Node
		edges []*graph.Edge
		depth int
	}
	queue := []frame{{nodes: start}}
	if len(start) == 2 && start[0].Type == graph.NodeAPIEndpoint {
		edge, err := f.handlerEvidence(start[0], start[1])
		if err != nil {
			return err
		}
		queue[0].edges = []*graph.Edge{edge}
	}
	seen := map[string]bool{}
	for len(queue) > 0 {
		if err := f.ctx.Err(); err != nil {
			return err
		}
		cur := queue[0]
		queue = queue[1:]
		n := cur.nodes[len(cur.nodes)-1]
		if seen[n.ID] {
			continue
		}
		seen[n.ID] = true
		if len(seen) > flowMaxVisited {
			f.truncated = true
			break
		}
		es, err := f.getEdges(f.ctx, n.ID)
		if err != nil {
			return err
		}
		es = append([]*graph.Edge(nil), es...)
		sort.Slice(es, func(i, j int) bool { return es[i].ID < es[j].ID })
		for _, e := range es {
			if !f.allow() {
				return nil
			}
			if e.SourceID != n.ID {
				continue
			}
			next := f.getNode(f.ctx, e.TargetID)
			if next == nil {
				continue
			}
			if n.Properties["kind"] == "api_call" && e.Type == graph.EdgeConsumes && next.Type == graph.NodeAPIEndpoint {
				ns := append(append([]*graph.Node(nil), cur.nodes...), next)
				edges := append(append([]*graph.Edge(nil), cur.edges...), e)
				f.addPath(paths, f.path(root, ns, edges), "downstream")
			} else if e.Type == graph.EdgeCalls && (flowCallable(next) || next.Properties["kind"] == "api_call") {
				if cur.depth >= flowMaxDepth {
					f.truncated = true
					continue
				}
				queue = append(queue, frame{nodes: append(append([]*graph.Node(nil), cur.nodes...), next), edges: append(append([]*graph.Edge(nil), cur.edges...), e), depth: cur.depth + 1})
			}
		}
	}
	return nil
}

func (f *flowContext) analyze(name, in string) (FlowEntry, error) {
	e := FlowEntry{Entry: Entry{Target: name, Files: []string{}}, Upstream: []FlowPath{}, Downstream: []FlowPath{}}
	roots, err := f.roots(name, in)
	if err != nil {
		return e, err
	}
	e.Found = len(roots) > 0
	e.Ambiguous = len(roots) > 1
	e.TotalTargets = len(roots)
	if len(roots) > flowMaxVisited {
		roots = roots[:flowMaxVisited]
		f.truncated = true
	}
	for _, root := range roots {
		if !f.allow() {
			break
		}
		e.Definitions = append(e.Definitions, Definition{Node: &graph.Node{ID: root.ID, Name: root.Name, QualifiedName: root.QualifiedName, Type: root.Type, FilePath: f.relPath(root.FilePath), Line: root.Line, EndLine: root.EndLine, Package: root.Package, Signature: root.Signature}})
		if root.Type == graph.NodeAPIEndpoint {
			if err := f.upstream(root, root.ID, nil, &e.Upstream); err != nil {
				return e, err
			}
			handlers, err := f.handlers(root)
			if err != nil {
				return e, err
			}
			for _, fn := range handlers {
				if err := f.downstream(root.ID, []*graph.Node{root, fn}, &e.Downstream); err != nil {
					return e, err
				}
			}
		} else {
			exposes := map[string]bool{}
			edges, err := f.getEdges(f.ctx, root.ID)
			if err != nil {
				return e, err
			}
			for _, edge := range edges {
				if edge.Type == graph.EdgeExposes && edge.SourceID == root.ID {
					exposes[edge.TargetID] = true
				}
			}
			for _, ep := range f.endpoints {
				handler := strings.TrimSuffix(ep.Properties["handler"], "()")
				if i := strings.LastIndexByte(handler, '.'); i >= 0 {
					handler = handler[i+1:]
				}
				if !exposes[ep.ID] && handler != root.Name {
					continue
				}
				handlers, err := f.handlers(ep)
				if err != nil {
					return e, err
				}
				for _, fn := range handlers {
					if fn.ID == root.ID {
						if err := f.upstream(ep, root.ID, root, &e.Upstream); err != nil {
							return e, err
						}
					}
				}
			}
			callers, err := f.incoming(root, graph.EdgeCalls)
			if err != nil {
				return e, err
			}
			for _, edge := range callers {
				if !f.allow() {
					break
				}
				if caller := f.getNode(f.ctx, edge.SourceID); flowCallable(caller) && caller.ID != root.ID {
					f.addPath(&e.Upstream, f.path(root.ID, []*graph.Node{caller, root}, []*graph.Edge{edge}), "upstream")
				}
			}
			if err := f.downstream(root.ID, []*graph.Node{root}, &e.Downstream); err != nil {
				return e, err
			}
		}
	}
	for _, paths := range [][]FlowPath{e.Upstream, e.Downstream} {
		sort.Slice(paths, func(i, j int) bool { return flowPathKey(paths[i]) < flowPathKey(paths[j]) })
	}
	e.TotalUpstream = len(e.Upstream)
	e.TotalDownstream = len(e.Downstream)
	e.Total = e.TotalUpstream + e.TotalDownstream
	files := map[string]bool{}
	for _, n := range roots {
		files[f.relPath(n.FilePath)] = true
	}
	for _, paths := range [][]FlowPath{e.Upstream, e.Downstream} {
		for _, p := range paths {
			for _, n := range p.Nodes {
				files[n.FilePath] = true
			}
		}
	}
	e.Files = sortedKeys(files)
	if len(e.Upstream) > f.limit {
		e.Upstream = e.Upstream[:f.limit]
	}
	if len(e.Downstream) > f.limit {
		e.Downstream = e.Downstream[:f.limit]
	}
	e.Omitted = e.Total - len(e.Upstream) - len(e.Downstream)
	e.Truncated = f.truncated || e.Omitted > 0
	return e, nil
}

func flowPathKey(p FlowPath) string {
	var parts []string
	for _, n := range p.Nodes {
		parts = append(parts, n.FilePath+":"+fmt.Sprintf("%08d", n.Line)+":"+n.ID)
	}
	return strings.Join(parts, "\x00")
}
func renderFlow(w io.Writer, data json.RawMessage, r Request) error {
	if r.JSON {
		return renderPayload(w, data, r)
	}
	var result FlowResult
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	text := Result{Method: "flow", Roots: result.Roots, View: result.View, Generation: result.Generation, PendingEmbeddings: result.PendingEmbeddings}
	for _, entry := range result.Entries {
		e := entry.Entry
		e.Omitted = 0
		for _, section := range []struct {
			name  string
			paths []FlowPath
			total int
		}{{"upstream", entry.Upstream, entry.TotalUpstream}, {"downstream", entry.Downstream, entry.TotalDownstream}} {
			s := Section{Name: section.name, Total: section.total, Truncated: entry.Truncated, Hits: []search.SymbolHit{}}
			for _, p := range section.paths {
				var parts []string
				for _, n := range p.Nodes {
					location := n.FilePath
					if n.Line > 0 {
						location += ":" + strconv.Itoa(n.Line)
					}
					label := n.Name
					if n.Type == graph.NodeAPIEndpoint && n.Path != "" {
						label = strings.TrimSpace(n.Method + " " + n.Path)
					}
					if n.Service != "" {
						label += " [" + n.Service + "]"
					}
					parts = append(parts, label+" ("+location+")")
				}
				s.Hits = append(s.Hits, search.SymbolHit{Name: "flow", Text: strings.Join(parts, " -> "), Via: "flow", Confidence: p.Confidence, Resolved: p.Confidence != "low"})
			}
			e.Sections = append(e.Sections, s)
		}
		if entry.Ambiguous {
			e.Definitions = append([]Definition(nil), e.Definitions...)
			for i := range e.Definitions {
				e.Definitions[i].Doc = "ambiguous target; use --in or a node ID"
			}
		}
		text.Entries = append(text.Entries, e)
		if entry.Truncated && entry.Omitted == 0 {
			i := len(text.Entries) - 1
			text.Entries[i].Sections = append(text.Entries[i].Sections, Section{Name: "truncated", Total: 1, Hits: []search.SymbolHit{{Text: "Flow traversal reached its depth or work limit; query an intermediate symbol."}}})
		}
	}
	raw, err := json.Marshal(text)
	if err != nil {
		return err
	}
	return renderPayload(w, raw, r)
}
