package typescript

import (
	"github.com/imyousuf/CodeEagle/internal/parser"
	sitter "github.com/smacker/go-tree-sitter"
	"strings"
)

type tsBinding struct{ module, name, typ, kind string }
type tsEvidence struct {
	e              *extractor
	scopes         []map[string]tsBinding
	sites          []parser.CallSite
	functionScopes []int
}

func (e *extractor) callEvidence() []parser.CallSite {
	p := &tsEvidence{e: e, scopes: []map[string]tsBinding{{}}, functionScopes: []int{0}}
	p.walk(e.root, e.moduleNodeID, "")
	return p.sites
}
func (p *tsEvidence) text(n *sitter.Node) string {
	if n == nil {
		return ""
	}
	return p.e.nodeText(n)
}
func (p *tsEvidence) lookup(s string) (tsBinding, bool) {
	for i := len(p.scopes) - 1; i >= 0; i-- {
		if b, ok := p.scopes[i][s]; ok {
			return b, true
		}
	}
	return tsBinding{}, false
}
func (p *tsEvidence) put(s string, b tsBinding) {
	if s != "" {
		p.scopes[len(p.scopes)-1][s] = b
	}
}

// Assignment changes the nearest binding, including a var in an enclosing
// function scope. Unknown values invalidate earlier constructor evidence.
func (p *tsEvidence) assign(s string, b tsBinding) {
	for i := len(p.scopes) - 1; i >= 0; i-- {
		if _, ok := p.scopes[i][s]; ok {
			p.scopes[i][s] = b
			return
		}
	}
	p.put(s, b)
}
func (p *tsEvidence) typed(s, kind string) tsBinding {
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), ":"))
	if i := strings.Index(s, "<"); i >= 0 {
		s = s[:i]
	}
	if s == "" || strings.ContainsAny(s, "[]|&{}() ") {
		return tsBinding{}
	}
	parts := strings.Split(s, ".")
	if b, ok := p.lookup(parts[0]); ok && b.kind == "import" {
		if len(parts) > 1 {
			return tsBinding{module: b.module, typ: parts[len(parts)-1], kind: kind}
		}
		return tsBinding{module: b.module, typ: b.name, kind: kind}
	}
	return tsBinding{typ: s, kind: kind}
}
func (p *tsEvidence) imports(n *sitter.Node, caller string) {
	module := stripQuotes(p.text(n.ChildByFieldName("source")))
	if module == "" {
		return
	}
	var scan func(*sitter.Node)
	add := func(local, name string, c *sitter.Node) {
		b := tsBinding{module: module, name: name, kind: "import"}
		p.put(local, b)
		p.sites = append(p.sites, parser.CallSite{Kind: "import_binding", CallerID: caller, Name: name, Qual: local, ImportPath: module, QualKind: "import", Line: int(c.StartPoint().Row) + 1, Col: int(c.StartPoint().Column) + 1})
	}
	scan = func(c *sitter.Node) {
		if c.Type() == "import_specifier" {
			name := p.text(c.ChildByFieldName("name"))
			alias := p.text(c.ChildByFieldName("alias"))
			if alias == "" {
				alias = name
			}
			add(alias, name, c)
			return
		}
		if c.Type() == "namespace_import" {
			for i := 0; i < int(c.NamedChildCount()); i++ {
				if c.NamedChild(i).Type() == "identifier" {
					add(p.text(c.NamedChild(i)), "*", c)
				}
			}
			return
		}
		if c.Type() == "identifier" && c.Parent() != nil && c.Parent().Type() == "import_clause" {
			add(p.text(c), "default", c)
			return
		}
		for i := 0; i < int(c.NamedChildCount()); i++ {
			scan(c.NamedChild(i))
		}
	}
	scan(n)
}
func (p *tsEvidence) site(fn *sitter.Node, caller, class, kind string, isCall bool) {
	if fn == nil {
		return
	}
	s := parser.CallSite{Kind: kind, CallerID: caller, Name: p.text(fn), QualKind: "unknown", IsCall: isCall}
	pos := fn
	switch fn.Type() {
	case "identifier", "type_identifier":
		s.QualKind = "bare"
		if b, ok := p.lookup(s.Name); ok {
			if b.kind == "import" {
				s.Qual = s.Name
				s.Name = b.name
				s.ImportPath = b.module
				s.QualKind = "import"
			} else if b.kind != "function" {
				s.QualKind = "unknown"
			}
		}
	case "member_expression":
		prop := fn.ChildByFieldName("property")
		if prop != nil {
			pos = prop
		}
		s.Name = p.text(prop)
		s.Qual = p.text(fn.ChildByFieldName("object"))
		if s.Qual == "this" {
			s.QualKind = "recv_field"
			s.RecvType = class
		} else if b, ok := p.lookup(s.Qual); ok {
			if b.kind == "import" {
				s.QualKind = "import"
				s.ImportPath = b.module
				if b.name != "*" {
					s.RecvType = b.name
				}
			} else if b.typ != "" {
				s.QualKind = b.kind
				s.RecvType = b.typ
				s.ImportPath = b.module
			}
		}
	}
	s.Line = int(pos.StartPoint().Row) + 1
	s.Col = int(pos.StartPoint().Column) + 1
	if s.Name != "" {
		p.sites = append(p.sites, s)
	}
}
func (p *tsEvidence) walk(n *sitter.Node, caller, class string) {
	if n == nil {
		return
	}
	switch n.Type() {
	case "import_statement":
		p.imports(n, caller)
		return
	case "class_declaration", "abstract_class_declaration":
		class = p.text(n.ChildByFieldName("name"))
	case "statement_block", "function_declaration", "method_definition", "arrow_function", "function_expression":
		p.scopes = append(p.scopes, map[string]tsBinding{})
		defer func() { p.scopes = p.scopes[:len(p.scopes)-1] }()
		if n.Type() != "statement_block" {
			p.functionScopes = append(p.functionScopes, len(p.scopes)-1)
			defer func() { p.functionScopes = p.functionScopes[:len(p.functionScopes)-1] }()
			var vars func(*sitter.Node)
			vars = func(c *sitter.Node) {
				if c == nil {
					return
				}
				if c.Type() == "function_declaration" || c.Type() == "arrow_function" || c.Type() == "function_expression" || c.Type() == "class_declaration" {
					return
				}
				if c.Type() == "variable_declaration" {
					for i := 0; i < int(c.NamedChildCount()); i++ {
						d := c.NamedChild(i)
						if d.Type() == "variable_declarator" {
							p.put(p.text(d.ChildByFieldName("name")), tsBinding{})
						}
					}
				}
				for i := 0; i < int(c.NamedChildCount()); i++ {
					vars(c.NamedChild(i))
				}
			}
			vars(n.ChildByFieldName("body"))
			if body := n.ChildByFieldName("body"); body != nil {
				if id := p.e.findContainingFunctionID(body); id != "" {
					for _, node := range p.e.nodes {
						if node.ID == id {
							caller = id
							break
						}
					}
				}
			}
			params := n.ChildByFieldName("parameters")
			if single := n.ChildByFieldName("parameter"); single != nil {
				p.put(p.text(single), tsBinding{})
			}
			if params != nil {
				for i := 0; i < int(params.NamedChildCount()); i++ {
					c := params.NamedChild(i)
					name := p.text(c.ChildByFieldName("pattern"))
					if name == "" {
						name = p.text(c.ChildByFieldName("name"))
					}
					if name == "" && c.Type() == "identifier" {
						name = p.text(c)
					}
					p.put(name, p.typed(p.text(c.ChildByFieldName("type")), "param"))
				}
			}
		} else {
			// let/const bindings shadow imports throughout their block,
			// including the temporal dead zone before initialization.
			for i := 0; i < int(n.NamedChildCount()); i++ {
				c := n.NamedChild(i)
				if c.Type() == "lexical_declaration" {
					for j := 0; j < int(c.NamedChildCount()); j++ {
						d := c.NamedChild(j)
						if d.Type() == "variable_declarator" {
							p.put(p.text(d.ChildByFieldName("name")), tsBinding{})
						}
					}
				}
			}
		}
	case "variable_declarator":
		name := p.text(n.ChildByFieldName("name"))
		b := p.typed(p.text(n.ChildByFieldName("type")), "local")
		value := n.ChildByFieldName("value")
		if value != nil && value.Type() == "new_expression" {
			b = p.typed(p.text(value.ChildByFieldName("constructor")), "local")
		}
		if value != nil && (value.Type() == "arrow_function" || value.Type() == "function_expression") {
			for _, node := range p.e.nodes {
				if node.Name == name && node.Type == "Function" {
					b.kind = "function"
					break
				}
			}
		}
		if parent := n.Parent(); parent != nil && parent.Type() == "variable_declaration" {
			p.scopes[p.functionScopes[len(p.functionScopes)-1]][name] = b
		} else {
			p.put(name, b)
		}
	case "call_expression":
		p.site(n.ChildByFieldName("function"), caller, class, "", true)
	case "assignment_expression", "augmented_assignment_expression":
		left := n.ChildByFieldName("left")
		if left != nil && left.Type() == "identifier" {
			b := tsBinding{}
			value := n.ChildByFieldName("right")
			if n.Type() == "assignment_expression" && value != nil && value.Type() == "new_expression" {
				b = p.typed(p.text(value.ChildByFieldName("constructor")), "local")
			}
			p.assign(p.text(left), b)
		}
	case "new_expression":
		p.site(n.ChildByFieldName("constructor"), caller, class, "", true)
	case "jsx_self_closing_element", "jsx_opening_element":
		p.site(n.ChildByFieldName("name"), caller, class, "jsx", false)
	case "export_statement":
		module := stripQuotes(p.text(n.ChildByFieldName("source")))
		var exports func(*sitter.Node)
		exports = func(c *sitter.Node) {
			if c.Type() == "export_specifier" {
				name := p.text(c.ChildByFieldName("name"))
				alias := p.text(c.ChildByFieldName("alias"))
				if alias == "" {
					alias = name
				}
				p.sites = append(p.sites, parser.CallSite{Kind: "export_binding", CallerID: caller, Name: name, Qual: alias, ImportPath: module, Line: int(c.StartPoint().Row) + 1, Col: int(c.StartPoint().Column) + 1})
				return
			}
			if c.Type() == "export_clause" {
				for i := 0; i < int(c.NamedChildCount()); i++ {
					exports(c.NamedChild(i))
				}
			}
		}
		for i := 0; i < int(n.NamedChildCount()); i++ {
			exports(n.NamedChild(i))
		}
		isDefault := false
		for i := 0; i < int(n.ChildCount()); i++ {
			isDefault = isDefault || n.Child(i).Type() == "default"
		}
		if isDefault {
			for i := 0; i < int(n.NamedChildCount()); i++ {
				c := n.NamedChild(i)
				name := p.text(c.ChildByFieldName("name"))
				if c.Type() == "identifier" {
					name = p.text(c)
				}
				if name != "" {
					p.sites = append(p.sites, parser.CallSite{Kind: "export_binding", CallerID: caller, Name: name, Qual: "default", Line: int(c.StartPoint().Row) + 1, Col: int(c.StartPoint().Column) + 1})
					break
				}
			}
		}
	}
	for i := 0; i < int(n.NamedChildCount()); i++ {
		p.walk(n.NamedChild(i), caller, class)
	}
}
