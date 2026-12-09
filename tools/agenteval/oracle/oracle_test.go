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
