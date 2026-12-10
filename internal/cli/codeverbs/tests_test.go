package codeverbs

import (
	"context"
	"fmt"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph/memstore"
)

func TestIsTestMultiLanguage(t *testing.T) {
	wantTest := []string{
		"internal/worker/supervisor_test.go",
		"services/billing/test_invoice.py",
		"services/billing/invoice_test.py",
		"tests/unit/billing.py",
		"frontend/src/components/Button.test.tsx",
		"frontend/src/components/Button.spec.ts",
		"frontend/src/components/__tests__/Button.tsx",
		"java/src/test/com/acme/InvoiceTest.java",
		"java/src/it/com/acme/InvoiceIT.java",
		"app/spec/models/invoice_spec.rb",
		"src/InvoiceTests.cs",
		"crates/core/tests/integration.rs",
	}
	for _, p := range wantTest {
		if !isTestFilePath(p) {
			t.Errorf("isTestFilePath(%q) = false, want true", p)
		}
	}
	wantNonTest := []string{
		"internal/worker/supervisor.go",
		"services/billing/invoice.py",
		"frontend/src/components/Button.tsx",
		"internal/cli/codeverbs/contest.go",
	}
	for _, p := range wantNonTest {
		if isTestFilePath(p) {
			t.Errorf("isTestFilePath(%q) = true, want false", p)
		}
	}
}

func TestFindTestsCrossDirectoryPythonAndTypeScript(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()

	pyTarget := &graph.Node{
		ID: "py_fn", Type: graph.NodeFunction, Name: "CreateInvoice",
		FilePath: "services/billing/invoice.py", Language: "python", Line: 10,
	}
	pyTest := &graph.Node{
		ID: "py_test", Type: graph.NodeTestFunction, Name: "test_create_invoice",
		FilePath: "tests/billing/test_invoice.py", Language: "python", Line: 5,
	}
	tsTarget := &graph.Node{
		ID: "ts_fn", Type: graph.NodeFunction, Name: "Button",
		FilePath: "packages/web/src/components/Button.tsx", Language: "typescript", Line: 12,
	}
	tsTest := &graph.Node{
		ID: "ts_test", Type: graph.NodeTestFunction, Name: "describe Button renders",
		FilePath: "packages/web/src/components/__tests__/Button.test.tsx", Language: "typescript", Line: 3,
	}
	for _, n := range []*graph.Node{pyTarget, pyTest, tsTarget, tsTest} {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}

	// Self-contained helper: no full-graph slice passed.
	pyHits, err := findTestsForTargets(ctx, s, []*graph.Node{pyTarget})
	if err != nil {
		t.Fatal(err)
	}
	if len(pyHits) != 1 || pyHits[0].ID != "py_test" || pyHits[0].Via != "name" {
		t.Fatalf("python cross-dir hits = %+v, want py_test via name", pyHits)
	}

	tsHits, err := findTestsForTargets(ctx, s, []*graph.Node{tsTarget})
	if err != nil {
		t.Fatal(err)
	}
	if len(tsHits) != 1 || tsHits[0].ID != "ts_test" || tsHits[0].Via != "name" {
		t.Fatalf("ts cross-dir hits = %+v, want ts_test via name", tsHits)
	}
}

func TestFindTestsFileLevelEdgeTestsAndDeduplication(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()

	srcFile := &graph.Node{ID: "f_auth", Type: graph.NodeFile, Name: "auth.py", FilePath: "backend/auth.py", Language: "python"}
	fn := &graph.Node{ID: "fn_verify", Type: graph.NodeFunction, Name: "verify_token", FilePath: "backend/auth.py", Language: "python", Line: 20}
	testFile := &graph.Node{ID: "tf_auth", Type: graph.NodeTestFile, Name: "test_auth.py", FilePath: "backend/tests/test_auth.py", Language: "python", Line: 1}
	for _, n := range []*graph.Node{srcFile, fn, testFile} {
		if err := s.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddEdge(ctx, &graph.Edge{ID: "e_tf", Type: graph.EdgeTests, SourceID: "tf_auth", TargetID: "f_auth"}); err != nil {
		t.Fatal(err)
	}

	// Without symbol-level hits, file-level EdgeTests surfaces test_auth.py.
	hits, err := findTestsForTargets(ctx, s, []*graph.Node{fn})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != "tf_auth" || hits[0].Via != string(graph.EdgeTests) {
		t.Fatalf("file-level EdgeTests hits = %+v, want tf_auth", hits)
	}

	// Once a symbol-level test call exists in test_auth.py, the file node is
	// not emitted redundantly.
	testFn := &graph.Node{ID: "t_verify", Type: graph.NodeTestFunction, Name: "test_verify_token", FilePath: "backend/tests/test_auth.py", Language: "python", Line: 12}
	if err := s.AddNode(ctx, testFn); err != nil {
		t.Fatal(err)
	}
	if err := s.AddEdge(ctx, &graph.Edge{ID: "e_call", Type: graph.EdgeCalls, SourceID: "t_verify", TargetID: "fn_verify"}); err != nil {
		t.Fatal(err)
	}
	hits, err = findTestsForTargets(ctx, s, []*graph.Node{fn})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != "t_verify" || hits[0].Via != string(graph.EdgeCalls) {
		t.Fatalf("deduplicated hits = %+v, want only t_verify via Calls", hits)
	}
}

type fakeRefStore struct {
	graph.Store
	refs map[string][]embedded.FileIndexEntry
}

func (f *fakeRefStore) ReferencesTo(_ context.Context, name string) ([]embedded.FileIndexEntry, error) {
	return f.refs[name], nil
}

func TestFindTestsUsesReferencesToAcrossDirectories(t *testing.T) {
	ctx := context.Background()
	base := memstore.New()
	target := &graph.Node{ID: "sym", Type: graph.NodeFunction, Name: "reconcileState", FilePath: "internal/engine/state.go", Line: 15}
	testFn := &graph.Node{ID: "tst", Type: graph.NodeTestFunction, Name: "TestEndToEndFlow", FilePath: "internal/e2e/flow_test.go", Line: 42}
	for _, n := range []*graph.Node{target, testFn} {
		if err := base.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	store := &fakeRefStore{
		Store: base,
		refs: map[string][]embedded.FileIndexEntry{
			"reconcileState": {{NodeID: "tst", FilePath: "internal/e2e/flow_test.go", Name: "reconcileState", Kind: "call"}},
		},
	}

	hits, err := findTestsForTargets(ctx, store, []*graph.Node{target})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != "tst" || hits[0].Via != "reference" || hits[0].Confidence != "medium" {
		t.Fatalf("ReferencesTo hits = %+v, want tst via reference/medium", hits)
	}
}

type guardedTestStore struct {
	graph.Store
	fullScans     int
	getEdgesCalls int
}

func (g *guardedTestStore) QueryNodes(ctx context.Context, f graph.NodeFilter) ([]*graph.Node, error) {
	if f.FilePath == "" && f.Type == "" && f.Package == "" && f.NamePattern == "" && f.NameMatch == nil {
		g.fullScans++
	}
	return g.Store.QueryNodes(ctx, f)
}

func (g *guardedTestStore) GetEdges(ctx context.Context, nodeID string, edgeType graph.EdgeType) ([]*graph.Edge, error) {
	g.getEdgesCalls++
	return g.Store.GetEdges(ctx, nodeID, edgeType)
}

func TestFindTestsIsBoundedAndNeverFullScans(t *testing.T) {
	ctx := context.Background()
	base := memstore.New()
	var targets []*graph.Node
	for i := 0; i < 40; i++ {
		n := &graph.Node{
			ID: fmt.Sprintf("t%02d", i), Type: graph.NodeFunction, Name: fmt.Sprintf("Fn%02d", i),
			FilePath: fmt.Sprintf("pkg/f%02d.go", i), Line: 1,
		}
		if err := base.AddNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		targets = append(targets, n)
	}

	gs := &guardedTestStore{Store: base}
	if _, err := findTestsForTargets(ctx, gs, targets); err != nil {
		t.Fatal(err)
	}
	if gs.fullScans != 0 {
		t.Fatalf("findTestsForTargets performed %d unfiltered full-graph scans, want 0", gs.fullScans)
	}
	// Capped at maxTestTargets (20) * 2 edge types = 40 GetEdges calls.
	if gs.getEdgesCalls > maxTestTargets*3 {
		t.Fatalf("GetEdges called %d times for 40 targets, want bounded <= %d", gs.getEdgesCalls, maxTestTargets*3)
	}
}
