package oracle

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCompilerRelations(t *testing.T) {
	dir := t.TempDir()
	for path, body := range map[string]string{"go.mod": "module example.test/fixture\n\ngo 1.27.0\n", "fixture.go": `package fixture
type I interface { M() }
type T struct{}
func (T) M() {}
func Target[A any](a A) {}
func Caller(i I) {
 Target[int](1)
 Target("two")
 T{}.M()
 i.M()
 f := Target[int]
 f(3)
}
`} {
		if e := os.WriteFile(filepath.Join(dir, path), []byte(body), 0644); e != nil {
			t.Fatal(e)
		}
	}
	o, e := Load(dir)
	if e != nil {
		t.Fatal(e)
	}
	calls := Filter(o.Calls, "Target")
	if len(calls) != 2 {
		t.Fatalf("static calls: %+v", calls)
	}
	if calls[0].Line != 7 || calls[1].Line != 8 || calls[0].CallerLine != 6 {
		t.Fatalf("positions %+v", calls)
	}
	if len(Filter(o.Refs, "Target")) != 3 {
		t.Fatal("reference to function value missing")
	}
	if len(o.Definitions("Target")) != 1 {
		t.Fatal("missing definition")
	}
	if len(o.Definitions("fixture.T")) != 1 || len(o.Definitions("T.M")) != 1 {
		t.Fatal("qualified type/method lookup failed")
	}
	if got := o.Implementors("I"); len(got) != 1 {
		t.Fatalf("implementors %+v", got)
	}
	o.Dispatch()
	found := false
	for _, s := range o.Calls {
		if s.Kind == "interface" && s.Line == 10 {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing CHA dispatch: %+v", o.Calls)
	}
}

func TestDispatchWithoutSSAOnInterfaceVariable(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.test/dispatch\n\ngo 1.27.0\n",
		"iface.go": `package dispatch

type Runner interface {
	Run(x int) int
}

type Fast struct{}

func (Fast) Run(x int) int { return x + 1 }

type Slow struct{ factor int }

func (s *Slow) Run(x int) int { return x * s.factor }

type Unrelated struct{}

func (Unrelated) Run(x string) string { return x }

type Pair struct {
	A int
	B string
}

func Invoke(r Runner) int {
	// Include a keyed composite literal inside new(...) (Go 1.26/1.27 syntax
	// that panicked x/tools v0.43.0 SSA with "unexpected expr: *ast.KeyValueExpr").
	_ = new(Pair{A: 1, B: "ok"})
	return r.Run(42)
}

func InvokeExpr(r Runner) int {
	return Runner.Run(r, 7)
}
`,
	}
	for path, body := range files {
		if e := os.WriteFile(filepath.Join(dir, path), []byte(body), 0644); e != nil {
			t.Fatal(e)
		}
	}
	o, e := Load(dir)
	if e != nil {
		t.Fatal(e)
	}
	o.Dispatch()
	fastCalls := Filter(o.Calls, "Fast.Run")
	slowCalls := Filter(o.Calls, "Slow.Run")
	unrelatedCalls := Filter(o.Calls, "Unrelated.Run")
	if len(fastCalls) != 2 {
		t.Fatalf("expected 2 interface dispatches to Fast.Run (method val + method expr), got %+v", fastCalls)
	}
	if len(slowCalls) != 2 {
		t.Fatalf("expected 2 interface dispatches to Slow.Run, got %+v", slowCalls)
	}
	if len(unrelatedCalls) != 0 {
		t.Fatalf("unexpected dispatch to non-implementor Unrelated.Run: %+v", unrelatedCalls)
	}
	for _, s := range append(fastCalls, slowCalls...) {
		if s.Kind != "interface" {
			t.Fatalf("expected interface kind, got %+v", s)
		}
		if s.Line != 28 && s.Line != 32 {
			t.Fatalf("unexpected dispatch line %+v", s)
		}
		if s.CallerLine != 24 && s.CallerLine != 31 {
			t.Fatalf("expected CallerLine 24 or 31, got %+v", s)
		}
	}
}

func TestDefinitionsMethodsFieldsConstsAndAliases(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.work":        "go 1.27.0\n\nuse (\n\t.\n\t./pkg/kit\n)\n",
		"go.mod":         "module example.test/app\n\ngo 1.27.0\n\nrequire example.test/app/pkg/kit v0.0.0\n",
		"pkg/kit/go.mod": "module example.test/app/pkg/kit\n\ngo 1.27.0\n",
		"pkg/kit/search/hybrid.go": `package search

const EdgeDuplicateOf = "DuplicateOf"

type Store struct{}

func (*Store) NeedsReindex() bool { return false }

func Hybrid() {}
`,
		"internal/config/config.go": `package config

import kitsearch "example.test/app/pkg/kit/search"

type AgentsConfig struct {
	AutoSummarize bool
}

type Config struct {
	Agents AgentsConfig
}

func Use() {
	kitsearch.Hybrid()
}
`,
	}
	for path, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(path))
		if e := os.MkdirAll(filepath.Dir(full), 0755); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(full, []byte(body), 0644); e != nil {
			t.Fatal(e)
		}
	}
	o, e := Load(dir)
	if e != nil {
		t.Fatal(e)
	}
	for _, want := range []string{
		"NeedsReindex",
		"Store.NeedsReindex",
		"(*Store).NeedsReindex",
		"EdgeDuplicateOf",
		"search.EdgeDuplicateOf",
		"kitsearch.EdgeDuplicateOf",
		"Hybrid",
		"search.Hybrid",
		"kitsearch.Hybrid",
		"AutoSummarize",
		"AgentsConfig.AutoSummarize",
		"Agents.AutoSummarize",
		"Config.Agents.AutoSummarize",
	} {
		if defs := o.Definitions(want); len(defs) == 0 {
			t.Errorf("Definitions(%q) returned empty; expected match", want)
		}
	}
	for _, missing := range []string{
		"NoSuchSymbol",
		"Agents.NoSuchField",
		"kitsearch.NoSuchFunc",
		"Store.NoSuchMethod",
	} {
		if defs := o.Definitions(missing); len(defs) != 0 {
			t.Errorf("Definitions(%q) returned %+v; expected empty", missing, defs)
		}
	}
}
