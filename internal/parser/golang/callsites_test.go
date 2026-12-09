package golang

import (
	goparser "go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/parser"
)

func TestCallSiteEvidence(t *testing.T) {
	tests := []struct {
		name, imports, decl, body, callee, qual, kind, recv, path string
		call                                                      bool
	}{
		{name: "package function", imports: `"example.org/dep"`, body: `dep.Target()`, callee: "Target", qual: "dep", kind: "import", path: "example.org/dep", call: true},
		{name: "aliased import", imports: `d "example.org/dep"`, body: `d.Target()`, callee: "Target", qual: "d", kind: "import", path: "example.org/dep", call: true},
		{name: "dot import", imports: `. "example.org/dep"`, body: `Target()`, callee: "Target", kind: "import", path: "example.org/dep", call: true},
		{name: "bare", body: `Target()`, callee: "Target", kind: "bare", call: true},
		{name: "field chain", imports: `d "example.org/dep"`, decl: `type Inner struct{Store d.Store}; type Outer struct{Child *Inner}`, body: `var x Outer; x.Child.Store.Target()`, callee: "Target", qual: "x.Child.Store", kind: "recv_field", recv: "d.Store", path: "example.org/dep", call: true},
		{name: "receiver field", imports: `d "example.org/dep"`, decl: `type Outer struct{Store d.Store}`, body: `r.Store.Target()`, callee: "Target", qual: "r.Store", kind: "recv_field", recv: "d.Store", path: "example.org/dep", call: true},
		{name: "local value", body: `x := T{}; x.Target()`, callee: "Target", qual: "x", kind: "local", recv: "T", call: true},
		{name: "multiple locals", body: `x, y := T{}, T{}; _ = x; y.Target()`, callee: "Target", qual: "y", kind: "local", recv: "T", call: true},
		{name: "local pointer", body: `x := &T{}; x.Target()`, callee: "Target", qual: "x", kind: "local", recv: "*T", call: true},
		{name: "new", body: `x := new(T); x.Target()`, callee: "Target", qual: "x", kind: "local", recv: "*T", call: true},
		{name: "var", body: `var x *T; x.Target()`, callee: "Target", qual: "x", kind: "local", recv: "*T", call: true},
		{name: "constructor", imports: `d "example.org/dep"`, body: `x := d.NewT(); x.Target()`, callee: "Target", qual: "x", kind: "local", recv: "ret:d.NewT", path: "example.org/dep", call: true},
		{name: "parameter", body: `p.Target()`, callee: "Target", qual: "p", kind: "param", recv: "*T", call: true},
		{name: "named result", body: `result.Target()`, callee: "Target", qual: "result", kind: "param", recv: "*T", call: true},
		{name: "assertion", body: `x, ok := anyValue.(I); _ = ok; x.Target()`, callee: "Target", qual: "x", kind: "assert", recv: "I", call: true},
		{name: "anonymous interface", body: `x := anyValue.(interface{ Target() }); x.Target()`, callee: "Target", qual: "x", kind: "anon_iface", recv: "interface{ Target() }", call: true},
		{name: "interface parameter", body: `i.Target()`, callee: "Target", qual: "i", kind: "param", recv: "I", call: true},
		{name: "generic", imports: `d "example.org/dep"`, body: `d.Target[T]()`, callee: "Target", qual: "d", kind: "import", path: "example.org/dep", call: true},
		{name: "generic multiple", imports: `d "example.org/dep"`, body: `d.Target[T, I]()`, callee: "Target", qual: "d", kind: "import", path: "example.org/dep", call: true},
		{name: "method value", body: `f := p.Target; _ = f`, callee: "Target", qual: "p", kind: "param", recv: "*T", call: false},
		{name: "function value", imports: `d "example.org/dep"`, body: `f := d.Target; _ = f`, callee: "Target", qual: "d", kind: "import", path: "example.org/dep", call: false},
		{name: "go", body: `go Target()`, callee: "Target", kind: "bare", call: true},
		{name: "defer", body: `defer Target()`, callee: "Target", kind: "bare", call: true},
		{name: "closure", body: `f := func(p *T){ p.Target() }; _ = f`, callee: "Target", qual: "p", kind: "param", recv: "*T", call: true},
		{name: "unknown", body: `mystery.Target()`, callee: "Target", qual: "mystery", kind: "unknown", call: true},
		{name: "shadowed import", imports: `d "example.org/dep"`, body: `d := mystery; d.Target()`, callee: "Target", qual: "d", kind: "unknown", call: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			imports := ""
			if tt.imports != "" {
				imports = "import " + tt.imports + "\n"
			}
			source := "package p\n" + imports + "type T struct{}; type I interface{Target()}\n" + tt.decl + "\nfunc (r *Outer) Caller(p *T, i I, anyValue any) (result *T) {\n " + tt.body + "\n return\n}\n"
			result, err := NewParser().ParseFile("p/file.go", []byte(source))
			if err != nil {
				t.Fatal(err)
			}
			var found []parser.CallSite
			for _, site := range result.CallSites {
				if site.Name == tt.callee {
					found = append(found, site)
				}
			}
			if len(found) != 1 {
				t.Fatalf("wanted one %s site, got %+v", tt.callee, found)
			}
			s := found[0]
			if s.Qual != tt.qual || s.QualKind != tt.kind || s.RecvType != tt.recv || s.ImportPath != tt.path || s.IsCall != tt.call {
				t.Fatalf("site %+v, expected %+v", s, tt)
			}
			lines := strings.Split(source, "\n")
			if s.Line < 1 || s.Line > len(lines) || s.Col < 1 || !strings.HasPrefix(lines[s.Line-1][s.Col-1:], tt.callee) {
				t.Fatalf("position does not cite callee: %+v", s)
			}
			matched := false
			for _, n := range result.Nodes {
				if _, ok := n.Properties["call_sites"]; ok {
					t.Fatalf("call-site evidence leaked into node %s", n.ID)
				}
				if n.ID != s.CallerID {
					continue
				}
				matched = true
			}
			if !matched {
				t.Fatal("site has no enclosing graph node")
			}
		})
	}
}

func TestCallSiteLexicalScopeAndPositions(t *testing.T) {
	source := `package p
import d "example.org/dep"
func Caller(p *T) {
 p.M(); p.M()
 { p := unknown; p.M() }
 p.M()
 f := func(p *U) { p.M() }; _ = f
 p.M()
 d.Target(); d.Target()
}
`
	result, err := NewParser().ParseFile("p/file.go", []byte(source))
	if err != nil {
		t.Fatal(err)
	}
	var kinds, types []string
	cols := map[int][]int{}
	for _, s := range result.CallSites {
		if s.Name == "M" {
			kinds = append(kinds, s.QualKind)
			types = append(types, s.RecvType)
		}
		if s.IsCall {
			cols[s.Line] = append(cols[s.Line], s.Col)
		}
	}
	if strings.Join(kinds, ",") != "param,param,unknown,param,param,param" || strings.Join(types, ",") != "*T,*T,,*T,*U,*T" {
		t.Fatalf("lexical inference %v %v", kinds, types)
	}
	if len(cols[4]) != 2 || cols[4][0] == cols[4][1] || len(cols[9]) != 2 {
		t.Fatalf("repeated calls collapsed: %+v", cols)
	}
}

func TestGenericExternalDependencyAndBuiltinShadow(t *testing.T) {
	src := `package p
import d "example.org/dep"
func len(){}
func Caller(){ d.Target[int](); len(); _ = T{} }
`
	result, err := NewParser().ParseFile("p/a.go", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	dependency := false
	for _, edge := range result.Edges {
		if edge.Properties["callee"] == "Target" {
			dependency = true
		}
	}
	if !dependency {
		t.Fatal("generic external call lost its Dependency edge")
	}
	builtinShadow, composite := false, false
	for _, site := range result.CallSites {
		if site.Name == "len" && site.IsCall {
			builtinShadow = true
		}
		if site.Name == "T" && !site.IsCall {
			composite = true
		}
	}
	if !builtinShadow || !composite {
		t.Fatalf("missing reference/call evidence: %+v", result.CallSites)
	}
}

func TestCallSiteScopesWithoutObjectLinks(t *testing.T) {
	source := `package p
import other "example.org/other"
type T struct{}
func Caller(x *T, value any, items []other.T, ch chan other.T) {
 x.M()
 { x := other.T{}; x.M() }
 x.M()
 if x := (other.T{}); cond { x.M() } else { x.M() }
 x.M()
 for x := (other.T{}); cond; { x.M() }
 x.M()
 for _, x := range items { x.M() }
 x.M()
 switch x := (other.T{}); tag { case 1: x.M(); case 2: x.M() }
 x.M()
 switch x := value.(type) { case other.T: x.M(); case *T: x.M(); default: x.M() }
 x.M()
 select { case x := <-ch: x.M(); default: x.M() }
 x.M()
 f := func(x other.T) { x.M() }; _ = f
 x.M()
}
func Next(x *T) { x.M() }
`
	fset := token.NewFileSet()
	file, err := goparser.ParseFile(fset, "p/scopes.go", source, goparser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	e := &extractor{fset: fset, file: file, filePath: "p/scopes.go", content: []byte(source)}
	e.extract()
	var types []string
	for _, site := range e.callSites {
		if site.Name == "M" {
			types = append(types, site.RecvType)
		}
	}
	want := []string{"*T", "other.T", "*T", "other.T", "other.T", "*T", "other.T", "*T", "", "*T", "other.T", "other.T", "*T", "other.T", "*T", "any", "*T", "", "*T", "*T", "other.T", "*T", "*T"}
	if strings.Join(types, ",") != strings.Join(want, ",") {
		t.Fatalf("scoped types\n got: %q\nwant: %q", types, want)
	}
}

func TestShortDeclarationTimingAndParameterReuse(t *testing.T) {
	result, err := NewParser().ParseFile("p/short.go", []byte(`package p
import other "example.org/other"
type T struct{}
func Caller(x *T) {
 x, y := unknown, other.T{}
 x.M(); y.M()
 { x, y := y, x; x.M(); y.M() }
 x.M()
 var z = x
 z.M()
}
`))
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, site := range result.CallSites {
		if site.Name == "M" {
			types = append(types, site.RecvType)
		}
	}
	if strings.Join(types, ",") != "*T,other.T,other.T,*T,*T,*T" {
		t.Fatalf("short declaration scopes: %v", types)
	}
}
