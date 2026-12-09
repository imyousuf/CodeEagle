// Package oracle derives Go relations from compiler object identity. CHA edges
// are conservative possible dispatches, not proof that a runtime call occurs.
package oracle

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

type Site struct {
	CallerLine int    `json:"caller_line,omitempty"`
	File       string `json:"file"`
	Line       int    `json:"line"`
	Column     int    `json:"column"`
	Symbol     string `json:"symbol"`
	Kind       string `json:"kind"`
}

type fieldAlias struct {
	alias string
	site  Site
}

type Oracle struct {
	root         string
	pkgs         []*packages.Package
	local        []*packages.Package
	defs         map[types.Object]Site
	fields       map[types.Object]Site
	fieldAliases []fieldAlias
	aliases      map[string]map[string]bool
	Calls        []Site
	Refs         []Site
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

func (o *Oracle) addAlias(alias, pkgPath string) {
	if alias == "" || alias == "_" || alias == "." || pkgPath == "" {
		return
	}
	if o.aliases[alias] == nil {
		o.aliases[alias] = map[string]bool{}
	}
	o.aliases[alias][pkgPath] = true
}

func (o *Oracle) site(pos token.Pos, obj types.Object, kind string) Site {
	p := o.pkgs[0].Fset.Position(pos)
	rel, e := filepath.Rel(o.root, p.Filename)
	if e != nil {
		rel = p.Filename
	}
	return Site{File: filepath.ToSlash(rel), Line: p.Line, Column: p.Column, Symbol: name(obj), Kind: kind}
}

func overrideEnv(base []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return append(out, prefix+val)
}

func parseGoWorkUses(data []byte) []string {
	var uses []string
	inBlock := false
	s := bufio.NewScanner(bytes.NewReader(data))
	for s.Scan() {
		line := s.Text()
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if inBlock {
			if line == ")" {
				inBlock = false
				continue
			}
			uses = append(uses, unquoteToken(line))
			continue
		}
		if strings.HasPrefix(line, "use") {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "use"))
			if rest == "(" {
				inBlock = true
				continue
			}
			if rest != "" {
				uses = append(uses, unquoteToken(rest))
			}
		}
	}
	return uses
}

func unquoteToken(s string) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	tok := fields[0]
	if u, err := strconv.Unquote(tok); err == nil {
		return u
	}
	return tok
}

func Load(root string, patterns ...string) (*Oracle, error) {
	root, e := filepath.Abs(root)
	if e != nil {
		return nil, e
	}
	goworkPath := filepath.Join(root, "go.work")
	goworkData, goworkErr := os.ReadFile(goworkPath)
	env := overrideEnv(os.Environ(), "GOWORK", "off")
	if goworkErr == nil {
		env = overrideEnv(os.Environ(), "GOWORK", goworkPath)
	}
	if len(patterns) == 0 {
		patterns = []string{"./..."}
		if goworkErr == nil {
			seenPat := map[string]bool{"./...": true}
			for _, u := range parseGoWorkUses(goworkData) {
				if u == "" {
					continue
				}
				clean := filepath.Clean(u)
				if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
					continue
				}
				if _, err := os.Stat(filepath.Join(root, clean, "go.mod")); err != nil {
					continue
				}
				pat := "./" + filepath.ToSlash(clean) + "/..."
				if !seenPat[pat] {
					seenPat[pat] = true
					patterns = append(patterns, pat)
				}
			}
		}
	}
	ps, e := packages.Load(&packages.Config{Dir: root, Env: env, Mode: packages.LoadAllSyntax, Tests: true}, patterns...)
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
	o := &Oracle{
		root:    root,
		pkgs:    ps,
		defs:    map[types.Object]Site{},
		fields:  map[types.Object]Site{},
		aliases: map[string]map[string]bool{},
	}
	var local []*packages.Package
	packages.Visit(ps, func(p *packages.Package) bool {
		if p.Types != nil {
			o.addAlias(p.Types.Name(), p.Types.Path())
		}
		for _, file := range p.GoFiles {
			rel, err := filepath.Rel(root, file)
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				local = append(local, p)
				break
			}
		}
		return true
	}, nil)
	o.local = local
	for _, p := range local {
		if p.TypesInfo == nil || p.Types == nil {
			continue
		}
		for id, obj := range p.TypesInfo.Defs {
			if obj == nil {
				continue
			}
			if pn, ok := obj.(*types.PkgName); ok {
				o.addAlias(pn.Name(), pn.Imported().Path())
				continue
			}
			if obj.Parent() == p.Types.Scope() || isMethod(obj) {
				o.defs[obj] = o.site(id.Pos(), obj, "definition")
			}
		}
		for _, scopeName := range p.Types.Scope().Names() {
			obj := p.Types.Scope().Lookup(scopeName)
			if obj == nil {
				continue
			}
			if _, exists := o.defs[obj]; !exists && obj.Pos().IsValid() {
				o.defs[obj] = o.site(obj.Pos(), obj, "definition")
			}
			if tn, ok := obj.(*types.TypeName); ok {
				o.collectDirectTypeMembers(tn)
			}
		}
		for id, obj := range p.TypesInfo.Uses {
			if pn, ok := obj.(*types.PkgName); ok {
				o.addAlias(pn.Name(), pn.Imported().Path())
			}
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
				fun := unwrapCallFun(c.Fun)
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
	for _, p := range local {
		if p.Types == nil {
			continue
		}
		for _, scopeName := range p.Types.Scope().Names() {
			if tn, ok := p.Types.Scope().Lookup(scopeName).(*types.TypeName); ok {
				o.collectNestedTypeFields(tn)
			}
		}
	}
	o.Calls = unique(o.Calls)
	o.Refs = unique(o.Refs)
	return o, nil
}

func unwrapCallFun(fun ast.Expr) ast.Expr {
	for {
		switch x := fun.(type) {
		case *ast.IndexExpr:
			fun = x.X
		case *ast.IndexListExpr:
			fun = x.X
		case *ast.ParenExpr:
			fun = x.X
		default:
			return fun
		}
	}
}

func (o *Oracle) collectDirectTypeMembers(tn *types.TypeName) {
	pkgPrefix := ""
	if tn.Pkg() != nil {
		pkgPrefix = tn.Pkg().Path() + "."
	}
	if named, ok := tn.Type().(*types.Named); ok && !tn.IsAlias() {
		for i := 0; i < named.NumMethods(); i++ {
			m := named.Method(i)
			if _, exists := o.defs[m]; !exists && m.Pos().IsValid() {
				o.defs[m] = o.site(m.Pos(), m, "definition")
			}
		}
	}
	if iface, ok := tn.Type().Underlying().(*types.Interface); ok {
		for i := 0; i < iface.NumExplicitMethods(); i++ {
			m := iface.ExplicitMethod(i)
			if !m.Pos().IsValid() {
				continue
			}
			s := o.site(m.Pos(), m, "definition")
			s.Symbol = pkgPrefix + tn.Name() + "." + m.Name()
			if _, exists := o.defs[m]; !exists {
				o.defs[m] = s
			} else {
				o.fieldAliases = append(o.fieldAliases, fieldAlias{alias: s.Symbol, site: s})
			}
		}
	}
	if st, ok := tn.Type().Underlying().(*types.Struct); ok && !tn.IsAlias() {
		for i := 0; i < st.NumFields(); i++ {
			f := st.Field(i)
			if !f.Pos().IsValid() {
				continue
			}
			s := o.site(f.Pos(), f, "field")
			s.Symbol = pkgPrefix + tn.Name() + "." + f.Name()
			o.fields[f] = s
		}
	}
}

func (o *Oracle) collectNestedTypeFields(tn *types.TypeName) {
	st, ok := tn.Type().Underlying().(*types.Struct)
	if !ok {
		return
	}
	pkgPrefix := ""
	if tn.Pkg() != nil {
		pkgPrefix = tn.Pkg().Path() + "."
	}
	o.collectStructFields(st, pkgPrefix+tn.Name(), !tn.IsAlias(), 0, map[*types.Struct]bool{st: true})
}

func (o *Oracle) collectStructFields(st *types.Struct, prefix string, isCanonical bool, depth int, seen map[*types.Struct]bool) {
	if depth > 3 {
		return
	}
	for i := 0; i < st.NumFields(); i++ {
		f := st.Field(i)
		if !f.Pos().IsValid() {
			continue
		}
		sym := prefix + "." + f.Name()
		if !(isCanonical && depth == 0) {
			target, ok := o.fields[f]
			if !ok {
				target = o.site(f.Pos(), f, "field")
				target.Symbol = sym
			}
			o.fieldAliases = append(o.fieldAliases, fieldAlias{alias: sym, site: target})
		}
		ft := f.Type()
		if ptr, ok := ft.(*types.Pointer); ok {
			ft = ptr.Elem()
		}
		sub, ok := ft.Underlying().(*types.Struct)
		if !ok || seen[sub] {
			continue
		}
		seen[sub] = true
		o.collectStructFields(sub, sym, false, depth+1, seen)
		if f.Embedded() {
			o.collectStructFields(sub, prefix, false, depth+1, seen)
		}
		delete(seen, sub)
	}
}

// Dispatch computes possible interface targets with class hierarchy analysis
// directly over go/types without building SSA, so newer Go syntax cannot panic.
func (o *Oracle) Dispatch() {
	concrete := o.concreteTypes()
	implCache := map[*types.Interface][]types.Type{}
	implementorsOf := func(iface *types.Interface) []types.Type {
		if cached, ok := implCache[iface]; ok {
			return cached
		}
		iface.Complete()
		var out []types.Type
		for _, t := range concrete {
			if satisfiesInterface(t, iface) {
				out = append(out, t)
				continue
			}
			if _, isPtr := t.Underlying().(*types.Pointer); !isPtr {
				ptr := types.NewPointer(t)
				if satisfiesInterface(ptr, iface) {
					out = append(out, ptr)
				}
			}
		}
		implCache[iface] = out
		return out
	}

	for _, p := range o.local {
		if p.TypesInfo == nil {
			continue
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
				selExpr, ok := unwrapCallFun(c.Fun).(*ast.SelectorExpr)
				if !ok {
					return true
				}
				sel := p.TypesInfo.Selections[selExpr]
				if sel == nil || (sel.Kind() != types.MethodVal && sel.Kind() != types.MethodExpr) {
					return true
				}
				methodObj, ok := sel.Obj().(*types.Func)
				if !ok {
					return true
				}
				recv := sel.Recv()
				if ptr, ok := recv.(*types.Pointer); ok {
					recv = ptr.Elem()
				}
				iface, ok := recv.Underlying().(*types.Interface)
				if !ok {
					return true
				}
				for _, implType := range implementorsOf(iface) {
					obj, _, _ := types.LookupFieldOrMethod(implType, false, methodObj.Pkg(), methodObj.Name())
					fn, ok := obj.(*types.Func)
					if !ok {
						continue
					}
					s := o.site(c.Lparen, fn, "interface")
					s.CallerLine = callerLine
					if !strings.HasPrefix(s.File, "../") {
						o.Calls = append(o.Calls, s)
					}
				}
				return true
			})
		}
	}
	o.Calls = unique(o.Calls)
}

func satisfiesInterface(t types.Type, iface *types.Interface) bool {
	if iface.IsMethodSet() {
		return types.Implements(t, iface)
	}
	return types.Satisfies(t, iface)
}

func (o *Oracle) concreteTypes() []types.Type {
	seen := map[types.Type]bool{}
	var out []types.Type
	add := func(t types.Type) {
		if t == nil {
			return
		}
		if ptr, ok := t.(*types.Pointer); ok {
			t = ptr.Elem()
		}
		if _, isIface := t.Underlying().(*types.Interface); isIface {
			return
		}
		if _, isTP := t.(*types.TypeParam); isTP {
			return
		}
		if named, ok := t.(*types.Named); ok {
			if named.TypeParams().Len() > 0 && named.TypeArgs().Len() == 0 {
				return
			}
		} else if _, isStruct := t.(*types.Struct); !isStruct {
			return
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	packages.Visit(o.pkgs, func(p *packages.Package) bool {
		if p.Types != nil {
			scope := p.Types.Scope()
			for _, n := range scope.Names() {
				if tn, ok := scope.Lookup(n).(*types.TypeName); ok && !tn.IsAlias() {
					add(tn.Type())
				}
			}
		}
		if p.TypesInfo != nil {
			for _, obj := range p.TypesInfo.Defs {
				if tn, ok := obj.(*types.TypeName); ok && !tn.IsAlias() {
					add(tn.Type())
				}
			}
			for _, tv := range p.TypesInfo.Types {
				if tv.Type != nil {
					add(tv.Type)
				}
			}
		}
		return true
	}, nil)
	return out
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

func (o *Oracle) expandQueries(q string) []string {
	queries := []string{q}
	if prefix, rest, ok := strings.Cut(q, "."); ok && rest != "" {
		for pkgPath := range o.aliases[prefix] {
			queries = append(queries, pkgPath+"."+rest)
		}
	}
	return queries
}

func matchesAny(full string, queries []string) bool {
	for _, q := range queries {
		if matches(full, q) {
			return true
		}
	}
	return false
}

func (o *Oracle) Definitions(q string) []Site {
	queries := o.expandQueries(q)
	var out []Site
	for _, s := range o.defs {
		if matchesAny(s.Symbol, queries) {
			out = append(out, s)
		}
	}
	for _, s := range o.fields {
		if matchesAny(s.Symbol, queries) {
			out = append(out, s)
		}
	}
	for _, fa := range o.fieldAliases {
		if matchesAny(fa.alias, queries) {
			out = append(out, fa.site)
		}
	}
	return unique(out)
}

func (o *Oracle) Implementors(q string) []Site {
	queries := o.expandQueries(q)
	var out []Site
	for obj := range o.defs {
		tn, ok := obj.(*types.TypeName)
		if !ok || !matchesAny(name(obj), queries) {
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
			if satisfiesInterface(t, iface) || satisfiesInterface(types.NewPointer(t), iface) {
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
