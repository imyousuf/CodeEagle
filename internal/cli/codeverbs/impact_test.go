package codeverbs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/imyousuf/CodeEagle/internal/answer"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	"github.com/imyousuf/CodeEagle/internal/parser/manifest"
	"github.com/imyousuf/CodeEagle/internal/testutil/synthrepo"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph/memstore"
)

func executeImpact(t *testing.T, ctx context.Context, s graph.Store, req ImpactRequest) (ImpactResult, string) {
	t.Helper()
	v, ok := Lookup("impact")
	if !ok {
		t.Fatal("missing impact verb")
	}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	data, err := v.Handle(ctx, s, b)
	if err != nil {
		t.Fatalf("impact handle failed: %v", err)
	}
	var res ImpactResult
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("unmarshal impact result: %v\n%s", err, string(data))
	}
	var out bytes.Buffer
	if err := renderImpact(&out, data, req); err != nil {
		t.Fatalf("render impact: %v", err)
	}
	return res, out.String()
}

func assertImpactGolden(t *testing.T, name, got string) {
	t.Helper()
	goldenPath := filepath.Join("testdata", "impact", name+".golden")
	if os.Getenv("UPDATE_GOLDENS") == "1" {
		if err := os.MkdirAll(filepath.Dir(goldenPath), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goldenPath, []byte(got), 0644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("golden %s unavailable: %v\nACTUAL:\n%s", goldenPath, err, got)
	}
	if got != string(want) {
		t.Fatalf("golden %s differs\nACTUAL:\n%s\nEXPECTED:\n%s", goldenPath, got, string(want))
	}
}

// buildImpactStackFixture creates a realistic multi-package, multi-service Go
// repository indexed through the real parser/indexer/linker/BranchStore pipeline,
// plus a cross-service API consumer edge to exercise every impact dimension.
func buildImpactStackFixture(t *testing.T) (context.Context, *embedded.BranchStore) {
	t.Helper()
	ctx := context.Background()
	repoDir := t.TempDir()

	files := map[string]string{
		"go.mod": "module example.test/shop\n\ngo 1.24.0\n",
		"orders/orders.go": `package orders

func CreateOrder(id string) error {
	return validate(id)
}

func validate(id string) error { return nil }
func SharedHelper() {}
`,
		"orders/orders_test.go": `package orders

import "testing"

func TestCreateOrder(t *testing.T) {
	_ = CreateOrder("ord-1")
}
`,
		"api/routes.go": `package api

import (
	"net/http"
	"example.test/shop/orders"
)

func RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/orders", HandleCreateOrder)
}

func HandleCreateOrder(w http.ResponseWriter, r *http.Request) {
	_ = orders.CreateOrder("from-http")
}
`,
		"billing/charge.go": `package billing

import "example.test/shop/orders"

func Charge(id string) error {
	return orders.CreateOrder(id)
}

func SharedHelper() {}
`,
		"worker/sync.go": `package worker

import "example.test/shop/orders"

func SyncOrders() {
	_ = orders.CreateOrder("sync-1")
	_ = orders.CreateOrder("sync-2")
}

func RetryOrders() {
	_ = orders.CreateOrder("retry-1")
}

func RunLoop() {
	SyncOrders()
}
`,
		"worker/sync_test.go": `package worker

import (
	"testing"
	"example.test/shop/orders"
)

func TestWorkerCreateOrder(t *testing.T) {
	_ = orders.CreateOrder("worker-test")
}
`,
	}
	for rel, content := range files {
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	reg := parser.NewRegistry()
	reg.Register(golang.NewParser())
	reg.Register(manifest.NewParser())

	idx := indexer.NewIndexer(indexer.IndexerConfig{
		GraphStore:     s,
		LayerStore:     s,
		ParserRegistry: reg,
		RepoRoots:      []string{repoDir},
		Logger:         func(string, ...any) {},
	})
	if err := indexer.SyncFiles(ctx, idx, []string{repoDir}, t.TempDir(), false, "main"); err != nil {
		t.Fatal(err)
	}

	// Add a frontend service consuming the exposed /orders endpoint so cross-service
	// endpoint consumption is exercised alongside Go callers and services.
	webSvc := &graph.Node{
		ID:       graph.NewNodeID(string(graph.NodeService), "web/package.json", "web"),
		Type:     graph.NodeService,
		Name:     "web",
		FilePath: "web/package.json",
	}
	if err := s.AddNode(ctx, webSvc); err != nil {
		t.Fatal(err)
	}
	webCall := &graph.Node{
		ID:       graph.NewNodeID(string(graph.NodeDependency), "web/orders.ts", "api:/orders"),
		Type:     graph.NodeDependency,
		Name:     "/orders",
		FilePath: "web/orders.ts",
		Line:     14,
		Properties: map[string]string{
			"kind": "api_call",
			"path": "/orders",
		},
	}
	if err := s.AddNode(ctx, webCall); err != nil {
		t.Fatal(err)
	}

	lnk := linker.NewLinker(s, nil, func(string, ...any) {}, false)
	if err := lnk.RunAll(ctx); err != nil {
		t.Fatal(err)
	}

	view, err := s.WithDirtyLayers(ctx, []string{repoDir})
	if err != nil {
		t.Fatal(err)
	}
	return WithView(ctx, []string{repoDir}, ""), view
}

func TestImpactStackAndGoldens(t *testing.T) {
	ctx, s := buildImpactStackFixture(t)

	t.Run("full_stack_depth1", func(t *testing.T) {
		res, text := executeImpact(t, ctx, s, ImpactRequest{Target: "CreateOrder", Budget: answer.DefaultBudget})
		if len(res.Entries) != 1 {
			t.Fatalf("expected 1 entry, got %d", len(res.Entries))
		}
		e := res.Entries[0]
		if !e.Found || e.Ambiguous {
			t.Fatalf("expected unambiguous found entry: %+v", e)
		}
		// Depth-1 production callers: worker (SyncOrders, RetryOrders), api (HandleCreateOrder), billing (Charge).
		// Depth-2 caller RunLoop must NOT appear at depth=1.
		if e.TotalCallers != 4 || e.TotalPackages != 3 {
			t.Fatalf("expected 4 callers in 3 pkgs, got %d callers in %d pkgs: %+v\n%s", e.TotalCallers, e.TotalPackages, e.Packages, text)
		}
		if strings.Contains(text, "RunLoop") {
			t.Fatalf("depth-2 caller RunLoop leaked into depth-1 output:\n%s", text)
		}
		// Tests: orders/orders_test.go TestCreateOrder and worker/sync_test.go TestWorkerCreateOrder.
		if e.TotalTests != 2 {
			t.Fatalf("expected 2 tests, got %d: %+v\n%s", e.TotalTests, e.Tests, text)
		}
		// Endpoint: ANY /orders exposed via HandleCreateOrder and consumed by web.
		if e.TotalEndpoints != 1 {
			t.Fatalf("expected 1 endpoint, got %d: %+v\n%s", e.TotalEndpoints, e.Endpoints, text)
		}
		if len(e.Endpoints[0].Consumers) != 1 || e.Endpoints[0].Consumers[0] != "web" {
			t.Fatalf("expected web consumer on endpoint, got %+v", e.Endpoints[0])
		}
		// Services: worker, api, billing, orders, web.
		if e.TotalServices < 4 {
			t.Fatalf("expected >=4 affected services, got %d: %+v\n%s", e.TotalServices, e.Services, text)
		}
		if utf8.RuneCountInString(text) > answer.DefaultBudget {
			t.Fatalf("output exceeded default budget (%d > %d):\n%s", utf8.RuneCountInString(text), answer.DefaultBudget, text)
		}
		assertImpactGolden(t, "full_stack", text)
	})

	t.Run("depth2", func(t *testing.T) {
		res, text := executeImpact(t, ctx, s, ImpactRequest{Target: "CreateOrder", Depth: 2, Budget: answer.DefaultBudget})
		e := res.Entries[0]
		if e.TotalCallers != 5 {
			t.Fatalf("expected 5 callers at depth 2 (including RunLoop), got %d:\n%s", e.TotalCallers, text)
		}
		if !strings.Contains(text, "RunLoop") || !strings.Contains(text, "[d2]") {
			t.Fatalf("expected depth-2 caller RunLoop [d2]:\n%s", text)
		}
		assertImpactGolden(t, "depth2", text)
	})

	t.Run("ambiguous", func(t *testing.T) {
		res, text := executeImpact(t, ctx, s, ImpactRequest{Target: "SharedHelper", Budget: answer.DefaultBudget})
		e := res.Entries[0]
		if !e.Found || !e.Ambiguous || len(e.Targets) != 2 {
			t.Fatalf("expected ambiguous entry with 2 targets: %+v\n%s", e, text)
		}
		assertImpactGolden(t, "ambiguous", text)
	})

	t.Run("scoped_with_in", func(t *testing.T) {
		res, _ := executeImpact(t, ctx, s, ImpactRequest{Target: "SharedHelper", In: "billing"})
		e := res.Entries[0]
		if !e.Found || e.Ambiguous || len(e.Targets) != 1 || e.Targets[0].FilePath != "billing/charge.go" {
			t.Fatalf("expected single target in billing: %+v", e)
		}
	})
}

func TestImpactGoRelationsRealPipeline(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	files, _ := synthrepo.GoRelationsFixture()
	var paths []string
	for rel, content := range files {
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, rel)
	}

	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	reg := parser.NewRegistry()
	reg.Register(golang.NewParser())
	reg.Register(manifest.NewParser())
	idx := indexer.NewIndexer(indexer.IndexerConfig{
		GraphStore:     s,
		LayerStore:     s,
		ParserRegistry: reg,
		RepoRoots:      []string{repoDir},
		Logger:         func(string, ...any) {},
	})
	if err := indexer.SyncFiles(ctx, idx, []string{repoDir}, t.TempDir(), false, "main"); err != nil {
		t.Fatal(err)
	}
	if err := linker.NewLinker(s, nil, nil, false).RunScoped(ctx, paths); err != nil {
		t.Fatal(err)
	}
	view, err := s.WithDirtyLayers(ctx, []string{repoDir})
	if err != nil {
		t.Fatal(err)
	}
	ctx = WithView(ctx, []string{repoDir}, "")

	// Target without --in is ambiguous (api/api.go and other/cli/other.go).
	res, _ := executeImpact(t, ctx, view, ImpactRequest{Target: "Target"})
	if !res.Entries[0].Ambiguous || len(res.Entries[0].Targets) != 2 {
		t.Fatalf("expected ambiguous Target: %+v", res.Entries[0])
	}

	// Target scoped to api resolves client/use.go Run (L4,5).
	res, text := executeImpact(t, ctx, view, ImpactRequest{Target: "Target", In: "api"})
	e := res.Entries[0]
	if e.TotalCallers != 1 || e.TotalPackages != 1 || e.Packages[0].Dir != "client" {
		t.Fatalf("unexpected api.Target impact: %+v\n%s", e, text)
	}
	if !strings.Contains(text, "Run (L4,5)") {
		t.Fatalf("expected call-site lines (L4,5) in text:\n%s", text)
	}

	// Method T.M resolves typed + interface dispatch calls from Run.
	res, text = executeImpact(t, ctx, view, ImpactRequest{Target: "T.M"})
	e = res.Entries[0]
	if e.TotalCallers != 1 || len(e.Packages[0].Callers[0].Lines) < 3 {
		t.Fatalf("expected T.M called at 3 sites in Run: %+v\n%s", e, text)
	}

	// Interface I resolves T as an implementor.
	res, text = executeImpact(t, ctx, view, ImpactRequest{Target: "I", In: "api"})
	e = res.Entries[0]
	if e.TotalImplementors != 1 || e.Implementors[0].Name != "T" {
		t.Fatalf("expected T to implement I: %+v\n%s", e, text)
	}
	if !strings.Contains(text, "implementors (1):") {
		t.Fatalf("expected implementors section:\n%s", text)
	}

	// Verify unresolved (name-only) call site is reported separately when a
	// symbol is called only via an untyped receiver (unknown.OnlyOther()).
	extraPath := filepath.Join(repoDir, "client", "dyn.go")
	extraBody := "package cli\nfunc Dyn() { unknown.OnlyOther() }\n"
	if err := os.WriteFile(extraPath, []byte(extraBody), 0600); err != nil {
		t.Fatal(err)
	}
	if err := idx.IndexFile(ctx, extraPath); err != nil {
		t.Fatal(err)
	}
	res, text = executeImpact(t, ctx, view, ImpactRequest{Target: "OnlyOther", In: "other/cli"})
	e = res.Entries[0]
	if e.TotalUnresolved != 1 || !strings.Contains(text, "unresolved (name-only, 1):") {
		t.Fatalf("expected 1 unresolved name-only caller for OnlyOther: %+v\n%s", e, text)
	}
}

func TestImpactBudgetAndHighFanOut(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()

	// Target symbol in core/engine.go.
	target := &graph.Node{
		ID:            "fn:core:Process",
		Type:          graph.NodeFunction,
		Name:          "Process",
		QualifiedName: "core.Process",
		Package:       "core",
		FilePath:      "core/engine.go",
		Line:          10,
		EndLine:       40,
		Signature:     "func Process(ctx context.Context) error",
	}
	if err := s.AddNode(ctx, target); err != nil {
		t.Fatal(err)
	}

	// Services.
	for _, svc := range []*graph.Node{
		{ID: "svc:core", Type: graph.NodeService, Name: "core", FilePath: "core/go.mod"},
		{ID: "svc:edge", Type: graph.NodeService, Name: "edge", FilePath: "edge/go.mod"},
		{ID: "svc:apps", Type: graph.NodeService, Name: "apps", FilePath: "apps/go.mod"},
		{ID: "svc:portal", Type: graph.NodeService, Name: "portal", FilePath: "portal/package.json"},
	} {
		if err := s.AddNode(ctx, svc); err != nil {
			t.Fatal(err)
		}
	}

	// 25 calling packages under apps/pkg00..apps/pkg24 with 3 callers each (75 callers).
	for p := 0; p < 25; p++ {
		pkgDir := fmt.Sprintf("apps/pkg%02d", p)
		pkgName := fmt.Sprintf("pkg%02d", p)
		for c := 0; c < 3; c++ {
			id := fmt.Sprintf("fn:%s:Call%d", pkgName, c)
			n := &graph.Node{
				ID:            id,
				Type:          graph.NodeFunction,
				Name:          fmt.Sprintf("Call%d", c),
				QualifiedName: fmt.Sprintf("%s.Call%d", pkgName, c),
				Package:       pkgName,
				FilePath:      fmt.Sprintf("%s/caller_%d.go", pkgDir, c),
				Line:          10 + c*5,
			}
			if err := s.AddNode(ctx, n); err != nil {
				t.Fatal(err)
			}
			if err := s.AddEdge(ctx, &graph.Edge{
				ID:       fmt.Sprintf("e:%s->target", id),
				Type:     graph.EdgeCalls,
				SourceID: id,
				TargetID: target.ID,
				Properties: map[string]string{
					"confidence": "static",
					"lines":      fmt.Sprintf("%d", 12+c*5),
				},
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	// An HTTP handler in edge/ exposing an endpoint consumed by portal.
	handler := &graph.Node{
		ID:            "fn:edge:HandleProcess",
		Type:          graph.NodeFunction,
		Name:          "HandleProcess",
		QualifiedName: "edge.HandleProcess",
		Package:       "edge",
		FilePath:      "edge/handler.go",
		Line:          20,
	}
	ep := &graph.Node{
		ID:       "ep:edge:process",
		Type:     graph.NodeAPIEndpoint,
		Name:     "POST /v1/process",
		FilePath: "edge/handler.go",
		Line:     12,
		Properties: map[string]string{
			"http_method": "POST",
			"path":        "/v1/process",
			"handler":     "HandleProcess",
		},
	}
	consumer := &graph.Node{
		ID:         "dep:portal:process",
		Type:       graph.NodeDependency,
		Name:       "/v1/process",
		FilePath:   "portal/src/api.ts",
		Line:       7,
		Properties: map[string]string{"kind": "api_call", "path": "/v1/process"},
	}
	for _, n := range []*graph.Node{handler, ep, consumer} {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []*graph.Edge{
		{ID: "e:h->t", Type: graph.EdgeCalls, SourceID: handler.ID, TargetID: target.ID, Properties: map[string]string{"confidence": "static", "lines": "22"}},
		{ID: "e:h->ep", Type: graph.EdgeExposes, SourceID: handler.ID, TargetID: ep.ID},
		{ID: "e:svc->ep", Type: graph.EdgeExposes, SourceID: "svc:edge", TargetID: ep.ID},
		{ID: "e:c->ep", Type: graph.EdgeConsumes, SourceID: consumer.ID, TargetID: ep.ID},
	} {
		if err := s.AddEdge(ctx, e); err != nil {
			t.Fatal(err)
		}
	}

	// 8 tests across 4 test files -> should collapse automatically by default.
	for i := 0; i < 8; i++ {
		tid := fmt.Sprintf("test:%d", i)
		tn := &graph.Node{
			ID:       tid,
			Type:     graph.NodeTestFunction,
			Name:     fmt.Sprintf("TestProcess%d", i),
			Package:  "core",
			FilePath: fmt.Sprintf("core/engine_%d_test.go", i%4),
			Line:     5 + i*10,
		}
		if err := s.AddNode(ctx, tn); err != nil {
			t.Fatal(err)
		}
		if err := s.AddEdge(ctx, &graph.Edge{
			ID:       fmt.Sprintf("e:%s->t", tid),
			Type:     graph.EdgeTests,
			SourceID: tid,
			TargetID: target.ID,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Default 2000-char budget: strictly within budget and preserves all four dimensions.
	res, text := executeImpact(t, ctx, s, ImpactRequest{Target: "Process", Budget: answer.DefaultBudget})
	if n := utf8.RuneCountInString(text); n > answer.DefaultBudget {
		t.Fatalf("exceeded default budget: %d > %d\n%s", n, answer.DefaultBudget, text)
	}
	for _, want := range []string{"callers by package (76 in 26 pkgs):", "tests: 8 in 4 files", "--tests to list", "endpoints (1):", "POST /v1/process", "services (4):"} {
		if !strings.Contains(text, want) {
			t.Fatalf("expected %q in budgeted output:\n%s", want, text)
		}
	}

	// Tight budget (600 chars): trims excess packages first while keeping tests,
	// endpoints, and services visible!
	_, tight := executeImpact(t, ctx, s, ImpactRequest{Target: "Process", Budget: 600})
	if n := utf8.RuneCountInString(tight); n > 600 {
		t.Fatalf("exceeded tight budget: %d > 600\n%s", n, tight)
	}
	for _, want := range []string{"callers by package", "more pkg", "tests:", "endpoints (1):", "services (4):"} {
		if !strings.Contains(tight, want) {
			t.Fatalf("expected %q preserved under tight 600-char budget:\n%s", want, tight)
		}
	}
	assertImpactGolden(t, "budgeted", tight)

	// --tests expands the collapsed test list.
	_, expanded := executeImpact(t, ctx, s, ImpactRequest{Target: "Process", Tests: true, Budget: 8000})
	if !strings.Contains(expanded, "tests (8 in 4 files):") || !strings.Contains(expanded, "TestProcess0") {
		t.Fatalf("expected expanded test list:\n%s", expanded)
	}

	// JSON preserves complete file inventory even when --limit truncates items.
	limited, _ := executeImpact(t, ctx, s, ImpactRequest{Target: "Process", Limit: 2})
	if !limited.Entries[0].Truncated {
		t.Fatalf("expected Truncated=true under Limit=2")
	}
	if len(limited.Entries[0].Files) < 75 {
		t.Fatalf("expected complete file inventory preserved under Limit=2, got %d files", len(limited.Entries[0].Files))
	}
	_ = res
}

func TestImpactLatencyOnLargeBranchStore(t *testing.T) {
	ctx := context.Background()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	// Populate 120 files with 10 symbols each (1,200+ nodes) using ReplaceFile
	// so symbol and adjacency indexes are exercised realistically.
	targetID := graph.NewNodeID(string(graph.NodeFunction), "core/hot.go", "HotFunc")
	if err := s.ReplaceFile(ctx, "core/hot.go", []*graph.Node{
		{ID: graph.NewNodeID(string(graph.NodeFile), "core/hot.go", "core/hot.go"), Type: graph.NodeFile, Name: "hot.go", FilePath: "core/hot.go"},
		{ID: targetID, Type: graph.NodeFunction, Name: "HotFunc", QualifiedName: "core.HotFunc", Package: "core", FilePath: "core/hot.go", Line: 5},
	}, nil); err != nil {
		t.Fatal(err)
	}

	for f := 0; f < 120; f++ {
		filePath := fmt.Sprintf("pkg%03d/file.go", f)
		pkgName := fmt.Sprintf("pkg%03d", f)
		nodes := []*graph.Node{
			{ID: graph.NewNodeID(string(graph.NodeFile), filePath, filePath), Type: graph.NodeFile, Name: "file.go", FilePath: filePath},
		}
		var edges []*graph.Edge
		for j := 0; j < 10; j++ {
			fnName := fmt.Sprintf("Fn_%d_%d", f, j)
			fnID := graph.NewNodeID(string(graph.NodeFunction), filePath, fnName)
			nodes = append(nodes, &graph.Node{
				ID:            fnID,
				Type:          graph.NodeFunction,
				Name:          fnName,
				QualifiedName: pkgName + "." + fnName,
				Package:       pkgName,
				FilePath:      filePath,
				Line:          10 + j*5,
			})
			// First 15 files each have 1 caller to HotFunc.
			if f < 15 && j == 0 {
				edges = append(edges, &graph.Edge{
					ID:         graph.NewNodeID(string(graph.EdgeCalls), fnID, targetID),
					Type:       graph.EdgeCalls,
					SourceID:   fnID,
					TargetID:   targetID,
					Properties: map[string]string{"confidence": "static", "lines": "12"},
				})
			}
		}
		if err := s.ReplaceFile(ctx, filePath, nodes, edges); err != nil {
			t.Fatal(err)
		}
	}

	// Warm one call then measure indexed query latency.
	start := time.Now()
	res, text := executeImpact(t, ctx, s, ImpactRequest{Target: "HotFunc", Budget: answer.DefaultBudget})
	elapsed := time.Since(start)

	if res.Entries[0].TotalCallers != 15 || res.Entries[0].TotalPackages != 15 {
		t.Fatalf("expected 15 callers in 15 pkgs, got %d in %d:\n%s", res.Entries[0].TotalCallers, res.Entries[0].TotalPackages, text)
	}
	if utf8.RuneCountInString(text) > answer.DefaultBudget {
		t.Fatalf("exceeded budget: %d > %d", utf8.RuneCountInString(text), answer.DefaultBudget)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("impact took too long on 1,200-node BranchStore: %v", elapsed)
	}
	t.Logf("impact on 1,200-node BranchStore completed in %v (%d chars)", elapsed, utf8.RuneCountInString(text))
}

func TestImpactCLI_MCP_Stamp_FileAndValidation(t *testing.T) {
	ctx, s := buildImpactStackFixture(t)
	dispatch := func(c context.Context, op string, payload json.RawMessage) (json.RawMessage, error) {
		v, ok := Lookup(op)
		if !ok {
			t.Fatalf("missing verb %q", op)
		}
		return v.Handle(ctx, s, payload)
	}

	// CLI command test (text + --json).
	var impactCmdFound bool
	for _, cmd := range Commands(dispatch) {
		if cmd.Name() != "impact" {
			continue
		}
		impactCmdFound = true
		var textOut bytes.Buffer
		cmd.SetOut(&textOut)
		cmd.SetArgs([]string{"CreateOrder"})
		if err := cmd.ExecuteContext(ctx); err != nil {
			t.Fatalf("CLI text failed: %v", err)
		}
		if !strings.Contains(textOut.String(), "callers by package") || !strings.Contains(textOut.String(), "endpoints (1):") {
			t.Fatalf("unexpected CLI output:\n%s", textOut.String())
		}

		var jsonOut bytes.Buffer
		cmd.SetOut(&jsonOut)
		cmd.SetArgs([]string{"CreateOrder", "--json"})
		if err := cmd.ExecuteContext(ctx); err != nil {
			t.Fatalf("CLI json failed: %v", err)
		}
		var parsed ImpactResult
		if err := json.Unmarshal(jsonOut.Bytes(), &parsed); err != nil {
			t.Fatalf("invalid CLI JSON: %v\n%s", err, jsonOut.String())
		}
		if parsed.Method != "impact" || len(parsed.Entries) != 1 || parsed.Entries[0].TotalCallers != 4 {
			t.Fatalf("unexpected CLI JSON payload: %+v", parsed)
		}
	}
	if !impactCmdFound {
		t.Fatal("impact command missing from Commands()")
	}

	// MCP tool test.
	var toolFound bool
	for _, tool := range Tools(dispatch) {
		if tool.Name() != "impact" {
			continue
		}
		toolFound = true
		out, ok := tool.Execute(ctx, map[string]any{"target": "CreateOrder", "json": true})
		if !ok || !json.Valid([]byte(out)) {
			t.Fatalf("MCP json failed: ok=%v out=%s", ok, out)
		}
		txt, ok := tool.Execute(ctx, map[string]any{"target": "CreateOrder", "budget": 1000})
		if !ok || !strings.Contains(txt, "impact") || utf8.RuneCountInString(txt) > 1000 {
			t.Fatalf("MCP text failed: ok=%v len=%d out=%s", ok, utf8.RuneCountInString(txt), txt)
		}
	}
	if !toolFound {
		t.Fatal("impact tool missing from Tools()")
	}

	// Stamp envelope compatibility.
	raw, err := Stamp("impact", json.RawMessage(`{"method":"impact","entries":[]}`), "main", 42, 3)
	if err != nil {
		t.Fatal(err)
	}
	var stamped ImpactResult
	if err := json.Unmarshal(raw, &stamped); err != nil {
		t.Fatal(err)
	}
	if stamped.View != "main" || stamped.Generation != 42 || stamped.PendingEmbeddings != 3 {
		t.Fatalf("unexpected stamp: %+v", stamped)
	}

	// File target & missing target & multi-target.
	res, text := executeImpact(t, ctx, s, ImpactRequest{Target: "orders/orders.go,MissingSymbol"})
	if len(res.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(res.Entries))
	}
	if !res.Entries[0].IsFile || !res.Entries[0].Found || res.Entries[0].TotalCallers < 4 {
		t.Fatalf("unexpected file target impact: %+v\n%s", res.Entries[0], text)
	}
	if res.Entries[1].Found || !strings.Contains(text, "impact MissingSymbol: no matching symbol") {
		t.Fatalf("unexpected missing target entry: %+v\n%s", res.Entries[1], text)
	}

	// Input validation.
	v, _ := Lookup("impact")
	for _, bad := range []ImpactRequest{
		{},
		{Target: "CreateOrder", Depth: -1},
		{Target: "CreateOrder", Depth: 4},
		{Target: "CreateOrder", Limit: -1},
		{Target: "CreateOrder", Limit: 1001},
		{Target: "CreateOrder", Budget: -1},
		{Target: "CreateOrder", In: "../outside"},
		{Target: "CreateOrder", In: "/etc/passwd"},
	} {
		b, _ := json.Marshal(bad)
		if _, err := v.Handle(ctx, s, b); err == nil {
			t.Fatalf("expected validation error for %+v", bad)
		}
	}
}
