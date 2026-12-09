// Package oracle derives Go relations from compiler object identity. CHA edges
// are conservative possible dispatches, not proof that a runtime call occurs.
package oracle

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/callgraph/cha"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa/ssautil"
)

type Site struct {
	CallerLine int    `json:"caller_line,omitempty"`
	File       string `json:"file"`
	Line       int    `json:"line"`
	Column     int    `json:"column"`
	Symbol     string `json:"symbol"`
	Kind       string `json:"kind"`
}
type Oracle struct {
	root  string
	pkgs  []*packages.Package
	defs  map[types.Object]Site
	Calls []Site
	Refs  []Site
}

func name(o types.Object) string {
	if f, ok := o.(*types.Func); ok {
		return f.FullName()
	}
	if o.Pkg() != nil {
		return o.Pkg().Path() + "." + o.Name()
	}
	return o.Name()
}
func (o *Oracle) site(pos token.Pos, obj types.Object, kind string) Site {
	p := o.pkgs[0].Fset.Position(pos)
	rel, e := filepath.Rel(o.root, p.Filename)
	if e != nil {
		rel = p.Filename
	}
	return Site{File: filepath.ToSlash(rel), Line: p.Line, Column: p.Column, Symbol: name(obj), Kind: kind}
}
func Load(root string, patterns ...string) (*Oracle, error) {
	root, e := filepath.Abs(root)
	if e != nil {
		return nil, e
	}
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	ps, e := packages.Load(&packages.Config{Dir: root, Mode: packages.LoadAllSyntax, Tests: true}, patterns...)
	if e != nil {
		return nil, e
	}
	if len(ps) == 0 {
		return nil, fmt.Errorf("no Go packages in %s", root)
	}
	var errs []string
	packages.Visit(ps, nil, func(p *packages.Package) {
		for _, e := range p.Errors {
			errs = append(errs, e.Error())
		}
	})
	if len(errs) > 0 {
		return nil, fmt.Errorf("oracle requires type-correct packages: %s", strings.Join(errs, "\n"))
	}
	o := &Oracle{root: root, pkgs: ps, defs: map[types.Object]Site{}}
	var local []*packages.Package
	packages.Visit(ps, func(p *packages.Package) bool {
		for _, file := range p.GoFiles {
			rel, err := filepath.Rel(root, file)
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				local = append(local, p)
				break
			}
		}
		return true
	}, nil)
	for _, p := range local {
		for id, obj := range p.TypesInfo.Defs {
			if obj != nil && (obj.Parent() == p.Types.Scope() || isMethod(obj)) {
				o.defs[obj] = o.site(id.Pos(), obj, "definition")
			}
		}
		for id, obj := range p.TypesInfo.Uses {
			o.Refs = append(o.Refs, o.site(id.Pos(), obj, "reference"))
		}
		for _, f := range p.Syntax {
			callerLine := 0
			var stack []int
			ast.Inspect(f, func(n ast.Node) bool {
				if n == nil {
					callerLine = stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					return true
				}
				stack = append(stack, callerLine)
				if decl, ok := n.(*ast.FuncDecl); ok {
					callerLine = p.Fset.Position(decl.Pos()).Line
				}
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				fun := c.Fun
				for {
					switch x := fun.(type) {
					case *ast.IndexExpr:
						fun = x.X
					case *ast.IndexListExpr:
						fun = x.X
					case *ast.ParenExpr:
						fun = x.X
					default:
						goto unwrapped
					}
				}
			unwrapped:
				var id *ast.Ident
				switch x := fun.(type) {
				case *ast.Ident:
					id = x
				case *ast.SelectorExpr:
					id = x.Sel
					if sel := p.TypesInfo.Selections[x]; sel != nil {
						t := sel.Recv()
						if ptr, ok := t.(*types.Pointer); ok {
							t = ptr.Elem()
						}
						if _, ok := t.Underlying().(*types.Interface); ok {
							// Keep descending into nested argument calls.
							id = nil
						}
					}
				}
				if id != nil {
					if obj, ok := p.TypesInfo.Uses[id].(*types.Func); ok {
						s := o.site(c.Lparen, obj, "static")
						s.CallerLine = callerLine
						o.Calls = append(o.Calls, s)
					}
				}
				return true
			})
		}
	}
	o.Calls = unique(o.Calls)
	o.Refs = unique(o.Refs)
	return o, nil
}

// Dispatch computes possible interface targets with class hierarchy analysis.
func (o *Oracle) Dispatch() {
	prog, _ := ssautil.AllPackages(o.pkgs, 0)
	prog.Build()
	g := cha.CallGraph(prog)
	for _, n := range g.Nodes {
		for _, edge := range n.Out {
			if edge.Site == nil || !edge.Site.Common().IsInvoke() {
				continue
			}
			obj := edge.Callee.Func.Object()
			if obj == nil {
				continue
			}
			s := o.site(edge.Site.Pos(), obj, "interface")
			if !strings.HasPrefix(s.File, "../") {
				o.Calls = append(o.Calls, s)
			}
		}
	}
	o.Calls = unique(o.Calls)
}
func isMethod(obj types.Object) bool {
	f, ok := obj.(*types.Func)
	return ok && f.Type().(*types.Signature).Recv() != nil
}
func matches(full, q string) bool {
	normalize := func(s string) string { return strings.NewReplacer("(", "", ")", "", "*", "").Replace(s) }
	full, q = normalize(full), normalize(q)
	return full == q || strings.HasSuffix(full, "."+q) || strings.HasSuffix(full, "/"+q)
}
func Filter(sites []Site, q string) []Site {
	var out []Site
	for _, s := range sites {
		if matches(s.Symbol, q) {
			out = append(out, s)
		}
	}
	return unique(out)
}
func (o *Oracle) Definitions(q string) []Site {
	var out []Site
	for _, s := range o.defs {
		if matches(s.Symbol, q) {
			out = append(out, s)
		}
	}
	return unique(out)
}
func (o *Oracle) Implementors(q string) []Site {
	var out []Site
	for obj := range o.defs {
		tn, ok := obj.(*types.TypeName)
		if !ok || !matches(name(obj), q) {
			continue
		}
		iface, ok := tn.Type().Underlying().(*types.Interface)
		if !ok {
			continue
		}
		iface.Complete()
		for candidate, s := range o.defs {
			ct, ok := candidate.(*types.TypeName)
			if !ok {
				continue
			}
			t := ct.Type()
			if _, ok := t.Underlying().(*types.Interface); ok {
				continue
			}
			if types.Implements(t, iface) || types.Implements(types.NewPointer(t), iface) {
				s.Kind = "implementor"
				out = append(out, s)
			}
		}
	}
	return unique(out)
}
func unique(in []Site) []Site {
	sort.Slice(in, func(i, j int) bool {
		a, b := in[i], in[j]
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Column != b.Column {
			return a.Column < b.Column
		}
		if a.Symbol != b.Symbol {
			return a.Symbol < b.Symbol
		}
		return a.Kind < b.Kind
	})
	out := make([]Site, 0, len(in))
	for _, s := range in {
		if len(out) == 0 || out[len(out)-1] != s {
			out = append(out, s)
		}
	}
	return out
}
