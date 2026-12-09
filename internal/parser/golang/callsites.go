package golang

import (
	"go/ast"
	"go/token"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/parser"
)

type receiverInfo struct{ typ, kind, path string }
type siteExtractor struct {
	e       *extractor
	imports map[string]string
	dots    []string
	scopes  []map[string]receiverInfo
	skip    map[ast.Node]bool
	caller  string
}

func (e *extractor) extractCallSites() {
	s := &siteExtractor{e: e, imports: map[string]string{}}
	s.push()
	for _, imp := range e.file.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		alias := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		switch alias {
		case ".":
			s.dots = append(s.dots, path)
		case "_":
		default:
			s.imports[alias] = path
		}
	}
	// Package declarations are visible throughout the file. Imports remain
	// separate so any lexical binding can mask their aliases.
	for _, decl := range e.file.Decls {
		switch x := decl.(type) {
		case *ast.FuncDecl:
			if x.Recv == nil {
				s.declare(x.Name.Name, receiverInfo{kind: "function"})
			}
		case *ast.GenDecl:
			for _, spec := range x.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok {
					s.declare(ts.Name.Name, receiverInfo{typ: ts.Name.Name, kind: "type"})
				}
			}
		}
	}
	for _, decl := range e.file.Decls {
		if g, ok := decl.(*ast.GenDecl); ok {
			for _, spec := range g.Specs {
				if v, ok := spec.(*ast.ValueSpec); ok {
					s.declareValues(v)
				}
			}
		}
	}
	for _, decl := range e.file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		s.caller = e.enclosingFuncNodeID(fn)
		s.skip = map[ast.Node]bool{}
		s.function(fn.Type, fn.Recv, fn.Body)
	}
}

func (s *siteExtractor) push() { s.scopes = append(s.scopes, map[string]receiverInfo{}) }
func (s *siteExtractor) pop()  { s.scopes = s.scopes[:len(s.scopes)-1] }
func (s *siteExtractor) declare(name string, info receiverInfo) {
	if name != "_" {
		s.scopes[len(s.scopes)-1][name] = info
	}
}
func (s *siteExtractor) lookup(name string) (receiverInfo, bool) {
	for i := len(s.scopes) - 1; i >= 0; i-- {
		if info, ok := s.scopes[i][name]; ok {
			return info, true
		}
	}
	return receiverInfo{}, false
}
func (s *siteExtractor) unbound(name string) bool { _, ok := s.lookup(name); return !ok }

// Function parameters and the outermost body share a scope, so := can reuse a
// parameter while declaring other names. Closures receive independent scopes.
func (s *siteExtractor) function(typ *ast.FuncType, recv *ast.FieldList, body *ast.BlockStmt) {
	s.push()
	defer s.pop()
	if typ.TypeParams != nil {
		for _, f := range typ.TypeParams.List {
			for _, id := range f.Names {
				s.declare(id.Name, receiverInfo{typ: id.Name, kind: "type"})
			}
		}
	}
	s.fields(recv, "param")
	s.fields(typ.Params, "param")
	s.fields(typ.Results, "param")
	for _, stmt := range body.List {
		s.walk(stmt)
	}
}

// walk handles declaration timing and Go's implicit statement scopes directly.
// The fallback only visits immediate children, routing each through this walker.
func (s *siteExtractor) walk(n ast.Node) {
	if n == nil {
		return
	}
	switch x := n.(type) {
	case *ast.FuncLit:
		s.function(x.Type, nil, x.Body)
		return
	case *ast.BlockStmt:
		if x == nil {
			return
		}
		s.push()
		for _, stmt := range x.List {
			s.walk(stmt)
		}
		s.pop()
		return
	case *ast.IfStmt:
		s.push()
		s.walk(x.Init)
		s.walk(x.Cond)
		s.walk(x.Body)
		s.walk(x.Else)
		s.pop()
		return
	case *ast.ForStmt:
		s.push()
		s.walk(x.Init)
		s.walk(x.Cond)
		s.walk(x.Post)
		s.walk(x.Body)
		s.pop()
		return
	case *ast.RangeStmt:
		s.push()
		s.walk(x.X)
		for _, expr := range []ast.Expr{x.Key, x.Value} {
			if id, ok := expr.(*ast.Ident); ok && x.Tok == token.DEFINE {
				s.declare(id.Name, receiverInfo{kind: "local"})
			} else {
				s.walk(expr)
			}
		}
		s.walk(x.Body)
		s.pop()
		return
	case *ast.SwitchStmt:
		s.push()
		s.walk(x.Init)
		s.walk(x.Tag)
		s.walk(x.Body)
		s.pop()
		return
	case *ast.TypeSwitchStmt:
		s.typeSwitch(x)
		return
	case *ast.SelectStmt:
		s.push()
		s.walk(x.Body)
		s.pop()
		return
	case *ast.CaseClause:
		s.push()
		for _, expr := range x.List {
			s.walk(expr)
		}
		for _, stmt := range x.Body {
			s.walk(stmt)
		}
		s.pop()
		return
	case *ast.CommClause:
		s.push()
		s.walk(x.Comm)
		for _, stmt := range x.Body {
			s.walk(stmt)
		}
		s.pop()
		return
	case *ast.AssignStmt:
		// Evaluate every RHS in the old environment. New names only enter scope
		// after the short declaration; existing names keep their declared types.
		infos := make([]receiverInfo, len(x.Lhs))
		for i, expr := range x.Rhs {
			if i < len(infos) {
				infos[i] = s.info(expr)
			}
			s.walk(expr)
		}
		for i, expr := range x.Lhs {
			if id, ok := expr.(*ast.Ident); ok {
				if x.Tok == token.DEFINE {
					if _, exists := s.scopes[len(s.scopes)-1][id.Name]; !exists {
						s.declare(id.Name, localInfo(infos[i]))
					}
				}
			} else {
				s.walk(expr)
			}
		}
		return
	case *ast.ValueSpec:
		if x.Type != nil {
			s.walk(x.Type)
		}
		for _, expr := range x.Values {
			s.walk(expr)
		}
		s.declareValues(x)
		return
	case *ast.TypeSpec:
		s.declare(x.Name.Name, receiverInfo{typ: x.Name.Name, kind: "type"})
		s.walk(x.Type)
		return
	case *ast.FieldList:
		if x != nil {
			for _, field := range x.List {
				s.walk(field.Type)
			}
		}
		return
	case *ast.LabeledStmt:
		s.walk(x.Stmt)
		return
	case *ast.BranchStmt:
		return
	case *ast.CallExpr:
		s.record(x.Fun, true)
	case *ast.CompositeLit:
		s.record(x.Type, false)
	case *ast.SelectorExpr:
		if !s.skip[x] {
			s.record(x, false)
		}
	case *ast.Ident:
		if s.skip[x] || x.Name == "_" {
			return
		}
		if info, ok := s.lookup(x.Name); ok && info.kind != "function" && info.kind != "type" {
			return
		}
		s.record(x, false)
	}
	ast.Inspect(n, func(child ast.Node) bool {
		if child == n {
			return true
		}
		if child != nil {
			s.walk(child)
		}
		return false
	})
}

func (s *siteExtractor) typeSwitch(stmt *ast.TypeSwitchStmt) {
	s.push()
	defer s.pop()
	s.walk(stmt.Init)
	var name string
	var original receiverInfo
	if assign, ok := stmt.Assign.(*ast.AssignStmt); ok {
		for _, rhs := range assign.Rhs {
			s.walk(rhs)
			if guard, ok := rhs.(*ast.TypeAssertExpr); ok {
				original = s.info(guard.X)
			}
		}
		if assign.Tok == token.DEFINE && len(assign.Lhs) == 1 {
			if id, ok := assign.Lhs[0].(*ast.Ident); ok {
				name = id.Name
			}
		}
	} else {
		s.walk(stmt.Assign)
	}
	for _, n := range stmt.Body.List {
		clause := n.(*ast.CaseClause)
		s.push()
		for _, expr := range clause.List {
			s.walk(expr)
		}
		if name != "" {
			info := original
			if len(clause.List) == 1 {
				if id, ok := clause.List[0].(*ast.Ident); !ok || id.Name != "nil" {
					info = s.typeInfo(clause.List[0], "assert")
				}
			}
			if info.typ != "" {
				info.kind = "assert"
			}
			s.declare(name, info)
		}
		for _, body := range clause.Body {
			s.walk(body)
		}
		s.pop()
	}
}

func localInfo(info receiverInfo) receiverInfo {
	if info.kind != "assert" && info.kind != "anon_iface" {
		info.kind = "local"
	}
	return info
}

func (s *siteExtractor) text(expr ast.Expr) string {
	a, b := s.e.fset.Position(expr.Pos()).Offset, s.e.fset.Position(expr.End()).Offset
	if a >= 0 && b >= a && b <= len(s.e.content) {
		return string(s.e.content[a:b])
	}
	return typeExprString(expr)
}
func unwrap(expr ast.Expr) ast.Expr {
	for {
		switch x := expr.(type) {
		case *ast.ParenExpr:
			expr = x.X
		case *ast.IndexExpr:
			expr = x.X
		case *ast.IndexListExpr:
			expr = x.X
		default:
			return expr
		}
	}
}
func (s *siteExtractor) importPath(typ string) string {
	typ = strings.TrimPrefix(strings.TrimPrefix(typ, "ret:"), "*")
	if i := strings.IndexByte(typ, '.'); i >= 0 {
		return s.imports[typ[:i]]
	}
	return ""
}
func (s *siteExtractor) typeInfo(expr ast.Expr, kind string) receiverInfo {
	typ := typeExprString(expr)
	if _, ok := expr.(*ast.InterfaceType); ok {
		kind = "anon_iface"
		typ = s.text(expr)
	}
	return receiverInfo{typ, kind, s.importPath(typ)}
}
func (s *siteExtractor) fields(fields *ast.FieldList, kind string) {
	if fields == nil {
		return
	}
	for _, f := range fields.List {
		info := s.typeInfo(f.Type, kind)
		for _, id := range f.Names {
			s.declare(id.Name, info)
		}
	}
}
func (s *siteExtractor) declareValues(v *ast.ValueSpec) {
	infos := make([]receiverInfo, len(v.Names))
	for i := range v.Names {
		var info receiverInfo
		if v.Type != nil {
			info = s.typeInfo(v.Type, "local")
		} else if i < len(v.Values) {
			info = s.info(v.Values[i])
		}
		infos[i] = localInfo(info)
	}
	for i, id := range v.Names {
		s.declare(id.Name, infos[i])
	}
}
func (s *siteExtractor) info(expr ast.Expr) receiverInfo {
	switch x := expr.(type) {
	case *ast.ParenExpr:
		return s.info(x.X)
	case *ast.Ident:
		if b, ok := s.lookup(x.Name); ok {
			if b.kind == "type" {
				return receiverInfo{typ: x.Name, kind: "local"}
			}
			if b.kind != "function" {
				return b
			}
		}
	case *ast.UnaryExpr:
		if x.Op == token.ARROW {
			return receiverInfo{}
		}
		info := s.info(x.X)
		if x.Op.String() == "&" && info.typ != "" {
			info.typ = "*" + info.typ
		}
		return info
	case *ast.StarExpr:
		info := s.info(x.X)
		info.typ = strings.TrimPrefix(info.typ, "*")
		return info
	case *ast.CompositeLit:
		return s.typeInfo(x.Type, "local")
	case *ast.TypeAssertExpr:
		if x.Type != nil {
			return s.typeInfo(x.Type, "assert")
		}
	case *ast.CallExpr:
		fun := unwrap(x.Fun)
		if id, ok := fun.(*ast.Ident); ok {
			if id.Name == "new" && s.unbound(id.Name) && len(x.Args) == 1 {
				info := s.typeInfo(x.Args[0], "local")
				info.typ = "*" + info.typ
				return info
			}
			if info, ok := s.lookup(id.Name); ok && info.kind == "type" {
				return s.typeInfo(fun, "local")
			}
		}
		if sel, ok := fun.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && s.unbound(id.Name) {
				if path := s.imports[id.Name]; path != "" {
					return receiverInfo{"ret:" + s.text(fun), "local", path}
				}
			}
		}
	case *ast.SelectorExpr:
		base := s.info(x.X)
		typ := strings.TrimPrefix(base.typ, "*")
		if i := strings.IndexByte(typ, '['); i >= 0 {
			typ = typ[:i]
		}
		if field, ok := s.e.structFieldTypes[typ][x.Sel.Name]; ok {
			return receiverInfo{field, "recv_field", s.importPath(field)}
		}
	}
	return receiverInfo{}
}

// Suppress qualifier components while leaving calls inside expressions visible.
func (s *siteExtractor) suppress(expr ast.Expr) {
	switch x := expr.(type) {
	case *ast.Ident:
		s.skip[x] = true
	case *ast.SelectorExpr:
		s.skip[x] = true
		s.skip[x.Sel] = true
		s.suppress(x.X)
	case *ast.ParenExpr:
		s.suppress(x.X)
	case *ast.IndexExpr:
		s.suppress(x.X)
	case *ast.IndexListExpr:
		s.suppress(x.X)
	}
}
func (s *siteExtractor) record(expr ast.Expr, isCall bool) {
	expr = unwrap(expr)
	site := parser.CallSite{CallerID: s.caller, IsCall: isCall}
	var id *ast.Ident
	switch x := expr.(type) {
	case *ast.Ident:
		id = x
		binding, bound := s.lookup(id.Name)
		if !bound && (goBuiltins[id.Name] || primitiveTypes[id.Name]) {
			s.suppress(expr)
			return
		}
		site.QualKind = "bare"
		if bound && binding.kind != "function" && binding.kind != "type" {
			site.QualKind = "unknown"
		}
		if bound && binding.kind == "type" {
			site.IsCall = false
		}
		if !bound && len(s.dots) > 0 {
			if len(s.dots) == 1 {
				site.QualKind = "import"
				site.ImportPath = s.dots[0]
			} else {
				site.QualKind = "unknown"
			}
		}
	case *ast.SelectorExpr:
		id = x.Sel
		site.Qual = s.text(x.X)
		site.QualKind = "unknown"
		if root, ok := x.X.(*ast.Ident); ok && s.unbound(root.Name) {
			if path := s.imports[root.Name]; path != "" {
				site.QualKind = "import"
				site.ImportPath = path
			}
		}
		if site.QualKind != "import" {
			info := s.info(x.X)
			if info.typ != "" {
				site.RecvType = info.typ
				site.QualKind = info.kind
				site.ImportPath = info.path
			}
		}
	default:
		return
	}
	pos := s.e.fset.Position(id.Pos())
	site.Name = id.Name
	site.Line = pos.Line
	site.Col = pos.Column
	if s.e.callKinds == nil {
		s.e.callKinds = map[token.Pos]string{}
	}
	s.e.callKinds[id.Pos()] = site.QualKind
	s.e.callSites = append(s.e.callSites, site)
	s.suppress(expr)
}

var primitiveTypes = map[string]bool{"bool": true, "byte": true, "complex64": true, "complex128": true, "error": true, "float32": true, "float64": true, "int": true, "int8": true, "int16": true, "int32": true, "int64": true, "rune": true, "string": true, "uint": true, "uint8": true, "uint16": true, "uint32": true, "uint64": true, "uintptr": true, "any": true, "comparable": true}
