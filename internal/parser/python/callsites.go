package python

import (
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	sitter "github.com/smacker/go-tree-sitter"
	"strings"
)

type pyBinding struct{ module, name, typ, kind string }
type pyEvidence struct {
	e           *extractor
	scopes      []map[string]pyBinding
	fields      map[string]map[string]pyBinding
	sites       []parser.CallSite
	classScopes map[int]bool
	functions   int
}

func (e *extractor) callEvidence() []parser.CallSite {
	p := &pyEvidence{e: e, scopes: []map[string]pyBinding{{}}, fields: map[string]map[string]pyBinding{}, classScopes: map[int]bool{}}
	p.walk(e.tree.RootNode(), e.moduleNodeID, "")
	return p.sites
}
func (p *pyEvidence) text(n *sitter.Node) string {
	if n == nil {
		return ""
	}
	return p.e.nodeText(n)
}
func (p *pyEvidence) lookup(s string) (pyBinding, bool) {
	for i := len(p.scopes) - 1; i >= 0; i-- {
		if p.functions > 0 && p.classScopes[i] {
			continue
		}
		if b, ok := p.scopes[i][s]; ok {
			return b, true
		}
	}
	return pyBinding{}, false
}
func (p *pyEvidence) put(s string, b pyBinding) {
	if s != "" {
		p.scopes[len(p.scopes)-1][s] = b
	}
}
func (p *pyEvidence) typed(s, kind string) pyBinding {
	s = strings.Trim(strings.TrimSpace(s), "\"'")
	if strings.ContainsAny(s, "[]|, ") {
		return pyBinding{}
	}
	parts := strings.Split(s, ".")
	if b, ok := p.lookup(parts[0]); ok && b.kind == "import" {
		if len(parts) > 1 {
			return pyBinding{module: strings.TrimSuffix(b.module+"."+strings.Join(parts[1:len(parts)-1], "."), "."), typ: parts[len(parts)-1], kind: kind}
		}
		if b.name != "*" {
			return pyBinding{module: b.module, typ: b.name, kind: kind}
		}
	}
	return pyBinding{typ: s, kind: kind}
}
func (p *pyEvidence) value(n *sitter.Node) pyBinding {
	if n == nil {
		return pyBinding{}
	}
	if n.Type() == "call" {
		return p.typed(p.text(n.ChildByFieldName("function")), "local")
	}
	return pyBinding{}
}
func (p *pyEvidence) imports(n *sitter.Node, caller string) {
	module := ""
	if n.Type() == "import_from_statement" {
		module = p.text(n.ChildByFieldName("module_name"))
	}
	for i := 0; i < int(n.NamedChildCount()); i++ {
		c := n.NamedChild(i)
		if module != "" && c.Equal(n.ChildByFieldName("module_name")) {
			continue
		}
		if c.Type() != "dotted_name" && c.Type() != "aliased_import" {
			continue
		}
		name, alias := p.text(c), ""
		if c.Type() == "aliased_import" {
			name = p.text(c.ChildByFieldName("name"))
			alias = p.text(c.ChildByFieldName("alias"))
		}
		b := pyBinding{module: module, name: name, kind: "import"}
		if module == "" {
			b.module = name
			b.name = "*"
			if alias == "" {
				b.module = strings.Split(name, ".")[0]
			}
		}
		if alias == "" {
			alias = name
			if module == "" {
				alias = strings.Split(name, ".")[0]
			}
		}
		p.put(alias, b)
		p.sites = append(p.sites, parser.CallSite{Kind: "import_binding", CallerID: caller, Name: b.name, Qual: alias, QualKind: "import", ImportPath: b.module, Line: int(c.StartPoint().Row) + 1, Col: int(c.StartPoint().Column) + 1})
	}
}
func (p *pyEvidence) call(n *sitter.Node, caller, class string) {
	fn := n.ChildByFieldName("function")
	if fn == nil {
		return
	}
	site := parser.CallSite{CallerID: caller, Name: p.text(fn), QualKind: "unknown", IsCall: true}
	pos := fn
	if fn.Type() == "identifier" {
		site.QualKind = "bare"
		if b, ok := p.lookup(site.Name); ok {
			if b.kind == "import" && b.name != "*" {
				site.Qual = site.Name
				site.Name = b.name
				site.ImportPath = b.module
				site.QualKind = "import"
			} else if b.kind != "function" {
				site.QualKind = "unknown"
			}
		}
	} else if fn.Type() == "attribute" {
		attr := fn.ChildByFieldName("attribute")
		if attr != nil {
			pos = attr
		}
		site.Name = p.text(attr)
		obj := p.text(fn.ChildByFieldName("object"))
		site.Qual = obj
		if obj == "self" || obj == "cls" {
			site.QualKind = "recv_field"
			site.RecvType = class
		} else if strings.HasPrefix(obj, "self.") {
			b := p.fields[class][strings.TrimPrefix(obj, "self.")]
			if b.typ != "" {
				site.QualKind = "recv_field"
				site.RecvType = b.typ
				site.ImportPath = b.module
			}
		} else {
			parts := strings.Split(obj, ".")
			b, ok := p.lookup(parts[0])
			if ok && b.kind == "import" {
				site.QualKind = "import"
				site.ImportPath = b.module
				if b.name != "*" {
					site.RecvType = b.name
				}
				if len(parts) > 1 {
					site.ImportPath += "." + strings.Join(parts[1:], ".")
				}
			} else if ok && len(parts) == 1 && b.typ != "" {
				site.QualKind = b.kind
				site.RecvType = b.typ
				site.ImportPath = b.module
			}
		}
	}
	site.Line = int(pos.StartPoint().Row) + 1
	site.Col = int(pos.StartPoint().Column) + 1
	if site.Name != "" {
		p.sites = append(p.sites, site)
	}
}
func (p *pyEvidence) assignments(n *sitter.Node, class string, fields bool) {
	if n == nil {
		return
	}
	if n.Type() == "function_definition" && fields && p.text(n.ChildByFieldName("name")) != "__init__" {
		return
	}
	if n.Type() == "assignment" {
		left := p.text(n.ChildByFieldName("left"))
		b := p.value(n.ChildByFieldName("right"))
		if typ := n.ChildByFieldName("type"); typ != nil {
			b = p.typed(p.text(typ), "local")
		}
		if fields {
			if strings.HasPrefix(left, "self.") {
				p.fields[class][strings.TrimPrefix(left, "self.")] = b
			} else if n.ChildByFieldName("type") != nil && !strings.Contains(left, ".") {
				p.fields[class][left] = b
			}
		} else if !strings.ContainsAny(left, ".,[]() ") {
			p.put(left, b)
		}
	}
	if fields {
		for i := 0; i < int(n.NamedChildCount()); i++ {
			p.assignments(n.NamedChild(i), class, true)
		}
	}
}
func (p *pyEvidence) walk(n *sitter.Node, caller, class string) {
	if n == nil {
		return
	}
	switch n.Type() {
	case "import_statement", "import_from_statement":
		p.imports(n, caller)
		return
	case "class_definition":
		class = p.text(n.ChildByFieldName("name"))
		for _, node := range p.e.nodes {
			if node.Name == class && node.EndLine == int(n.EndPoint().Row)+1 {
				caller = node.ID
				break
			}
		}
		p.fields[class] = map[string]pyBinding{}
		p.assignments(n.ChildByFieldName("body"), class, true)
		p.scopes = append(p.scopes, map[string]pyBinding{})
		depth := len(p.scopes) - 1
		p.classScopes[depth] = true
		defer func() { delete(p.classScopes, depth); p.scopes = p.scopes[:depth] }()
	case "function_definition":
		name := p.text(n.ChildByFieldName("name"))
		binding := pyBinding{}
		for _, node := range p.e.nodes {
			if node.Name == name && (node.Type == graph.NodeFunction || node.Type == graph.NodeMethod || node.Type == graph.NodeTestFunction) && node.Line <= int(n.StartPoint().Row)+1 && node.EndLine == int(n.EndPoint().Row)+1 {
				caller = node.ID
				binding.kind = "function"
				break
			}
		}
		p.put(name, binding)
		p.scopes = append(p.scopes, map[string]pyBinding{})
		p.functions++
		defer func() { p.scopes = p.scopes[:len(p.scopes)-1]; p.functions-- }()
		// Python assignments make names local throughout the function, even
		// before the assignment executes. Never resolve a shadowed import.
		var locals func(*sitter.Node)
		locals = func(c *sitter.Node) {
			if c == nil {
				return
			}
			if c.Type() == "function_definition" || c.Type() == "class_definition" {
				p.put(p.text(c.ChildByFieldName("name")), pyBinding{})
				return
			}
			if c.Type() == "assignment" || c.Type() == "for_statement" {
				left := c.ChildByFieldName("left")
				if left != nil && left.Type() == "identifier" {
					p.put(p.text(left), pyBinding{})
				}
			}
			for i := 0; i < int(c.NamedChildCount()); i++ {
				locals(c.NamedChild(i))
			}
		}
		locals(n.ChildByFieldName("body"))
		params := n.ChildByFieldName("parameters")
		if params != nil {
			for i := 0; i < int(params.NamedChildCount()); i++ {
				c := params.NamedChild(i)
				name := p.text(c.ChildByFieldName("name"))
				if name == "" && c.NamedChildCount() > 0 {
					name = p.text(c.NamedChild(0))
				}
				if c.Type() == "identifier" {
					name = p.text(c)
				}
				p.put(name, p.typed(p.text(c.ChildByFieldName("type")), "param"))
			}
		}
	case "assignment":
		p.assignments(n, class, false)
	case "for_statement":
		left := n.ChildByFieldName("left")
		if left != nil && left.Type() == "identifier" {
			p.put(p.text(left), pyBinding{})
		}
	case "call":
		p.call(n, caller, class)
	}
	for i := 0; i < int(n.NamedChildCount()); i++ {
		p.walk(n.NamedChild(i), caller, class)
	}
}
