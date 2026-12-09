package terraform

import (
	"strconv"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Extract returns env definitions and reads from Terraform and Terragrunt.
// variable defaults and .tfvars assignments are TF_VAR_<name> definitions.
// An env { name = value } block and an environment map of SCREAMING_SNAKE
// keys are definitions of that container env var. get_env is a terragrunt
// read and keeps a literal second argument as the default.
func Extract(filePath string, content []byte) []*graph.Node {
	src := string(content)
	if strings.TrimSpace(src) == "" {
		return nil
	}
	toks := tokenizeHCL(src)
	tfvars := strings.HasSuffix(strings.ToLower(filePath), ".tfvars")
	var nodes []*graph.Node
	depth := 0
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if t.kind == "sym" && t.val == "{" {
			depth++
			continue
		}
		if t.kind == "sym" && t.val == "}" {
			if depth > 0 {
				depth--
			}
			continue
		}
		if t.kind != "ident" {
			continue
		}
		switch t.val {
		case "get_env":
			if node, n, ok := parseGetEnv(filePath, src, toks, i); ok {
				nodes = append(nodes, node)
				i = n
				continue
			}
		case "variable":
			if node, n, ok := parseVariable(filePath, src, toks, i); ok {
				nodes = append(nodes, node)
				i = n
				continue
			}
		case "env":
			if list, n, ok := parseEnvBlock(filePath, src, toks, i); ok {
				nodes = append(nodes, list...)
				i = n
				continue
			}
		case "environment":
			if list, n, ok := parseEnvironment(filePath, src, toks, i); ok {
				nodes = append(nodes, list...)
				i = n
				continue
			}
		}
		if tfvars && depth == 0 {
			if node, n, ok := parseTFVarAssign(filePath, src, toks, i); ok {
				nodes = append(nodes, node)
				i = n
			}
		}
	}
	return dedupeEnv(nodes)
}

type hclTok struct {
	kind string
	val  string
	pos  int
}

func tokenizeHCL(src string) []hclTok {
	var toks []hclTok
	i := 0
	for i < len(src) {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		if c == '#' || (c == '/' && i+1 < len(src) && src[i+1] == '/') {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			if j := strings.Index(src[i+2:], "*/"); j >= 0 {
				i = i + 4 + j
			} else {
				break
			}
			continue
		}
		if c == '"' || c == '\'' {
			lit, n := readHCLString(src, i)
			toks = append(toks, hclTok{kind: "str", val: lit, pos: i})
			i = n
			continue
		}
		if identStart(c) {
			j := i + 1
			for j < len(src) && identByte(src[j]) {
				j++
			}
			toks = append(toks, hclTok{kind: "ident", val: src[i:j], pos: i})
			i = j
			continue
		}
		if c == '-' || (c >= '0' && c <= '9') {
			j := i + 1
			for j < len(src) && ((src[j] >= '0' && src[j] <= '9') || src[j] == '.') {
				j++
			}
			toks = append(toks, hclTok{kind: "num", val: src[i:j], pos: i})
			i = j
			continue
		}
		toks = append(toks, hclTok{kind: "sym", val: string(c), pos: i})
		i++
	}
	return toks
}

func parseGetEnv(filePath, src string, toks []hclTok, i int) (*graph.Node, int, bool) {
	if i+1 >= len(toks) || toks[i+1].kind != "sym" || toks[i+1].val != "(" {
		return nil, i, false
	}
	if i+2 >= len(toks) || toks[i+2].kind != "str" || toks[i+2].val == "" {
		return nil, i, false
	}
	name := toks[i+2].val
	def := ""
	end := i + 2
	j := i + 3
	if j < len(toks) && toks[j].kind == "sym" && toks[j].val == "," {
		j++
		if j < len(toks) && toks[j].kind == "str" {
			def = toks[j].val
			end = j
			j++
		}
	}
	if j < len(toks) && toks[j].kind == "sym" && toks[j].val == ")" {
		end = j
	}
	return envNode("env_read", name, filePath, lineAt(src, toks[i].pos), "terragrunt", def, string(parser.LangTerraform), ""), end, true
}

func parseVariable(filePath, src string, toks []hclTok, i int) (*graph.Node, int, bool) {
	if i+2 >= len(toks) || toks[i+1].kind != "str" {
		return nil, i, false
	}
	j := i + 2
	if j < len(toks) && toks[j].kind == "str" {
		j++
	}
	if j >= len(toks) || toks[j].kind != "sym" || toks[j].val != "{" {
		return nil, i, false
	}
	end, ok := blockEnd(toks, j)
	if !ok {
		return nil, i, false
	}
	def := defaultIn(toks[j+1 : end])
	name := toks[i+1].val
	return envNode("env_def", tfVar(name), filePath, lineAt(src, toks[i].pos), "terraform", def, string(parser.LangTerraform), name), end, true
}

func parseEnvBlock(filePath, src string, toks []hclTok, i int) ([]*graph.Node, int, bool) {
	if i+1 >= len(toks) || toks[i+1].kind != "sym" || toks[i+1].val != "{" {
		return nil, i, false
	}
	end, ok := blockEnd(toks, i+1)
	if !ok {
		return nil, i, false
	}
	body := toks[i+2 : end]
	var names []string
	var nameLines []int
	var values []string
	for n := 0; n < len(body); n++ {
		if body[n].kind != "ident" {
			continue
		}
		lit, next, ok := assignLiteral(body, n)
		if !ok {
			continue
		}
		switch body[n].val {
		case "name":
			if lit != "" {
				names = append(names, lit)
				nameLines = append(nameLines, lineAt(src, body[n].pos))
			}
		case "value":
			if len(values) < len(names) {
				values = append(values, lit)
			}
		}
		n = next
	}
	var nodes []*graph.Node
	for idx, name := range names {
		def := ""
		if idx < len(values) {
			def = values[idx]
		}
		nodes = append(nodes, envNode("env_def", name, filePath, nameLines[idx], "terraform", def, string(parser.LangTerraform), ""))
	}
	return nodes, end, true
}

func parseEnvironment(filePath, src string, toks []hclTok, i int) ([]*graph.Node, int, bool) {
	j := i + 1
	if j < len(toks) && toks[j].kind == "sym" && toks[j].val == "=" {
		j++
	}
	if j >= len(toks) || toks[j].kind != "sym" || toks[j].val != "{" {
		return nil, i, false
	}
	end, ok := blockEnd(toks, j)
	if !ok {
		return nil, i, false
	}
	body := toks[j+1 : end]
	var nodes []*graph.Node
	for n := 0; n < len(body); n++ {
		if body[n].kind != "ident" || !screaming(body[n].val) {
			continue
		}
		lit, next, ok := assignLiteral(body, n)
		if !ok {
			continue
		}
		nodes = append(nodes, envNode("env_def", body[n].val, filePath, lineAt(src, body[n].pos), "terraform", lit, string(parser.LangTerraform), ""))
		n = next
	}
	if len(nodes) == 0 {
		return nil, i, false
	}
	return nodes, end, true
}

func parseTFVarAssign(filePath, src string, toks []hclTok, i int) (*graph.Node, int, bool) {
	if !ident(toks[i].val) {
		return nil, i, false
	}
	lit, next, ok := assignLiteral(toks, i)
	if !ok {
		return nil, i, false
	}
	name := toks[i].val
	return envNode("env_def", tfVar(name), filePath, lineAt(src, toks[i].pos), "terraform", lit, string(parser.LangTerraform), name), next, true
}

func assignLiteral(toks []hclTok, i int) (string, int, bool) {
	if i+2 >= len(toks) || toks[i+1].kind != "sym" || toks[i+1].val != "=" {
		return "", i, false
	}
	lit, ok := literalTok(toks[i+2])
	if !ok {
		return "", i, false
	}
	return lit, i + 2, true
}

func literalTok(t hclTok) (string, bool) {
	switch t.kind {
	case "str", "num":
		return t.val, true
	case "ident":
		if t.val == "true" || t.val == "false" {
			return t.val, true
		}
	}
	return "", false
}

func defaultIn(toks []hclTok) string {
	for i := 0; i < len(toks); i++ {
		if toks[i].kind == "ident" && toks[i].val == "default" {
			if lit, _, ok := assignLiteral(toks, i); ok {
				return lit
			}
		}
	}
	return ""
}

func blockEnd(toks []hclTok, open int) (int, bool) {
	depth := 0
	for i := open; i < len(toks); i++ {
		if toks[i].kind == "sym" && toks[i].val == "{" {
			depth++
		}
		if toks[i].kind == "sym" && toks[i].val == "}" {
			depth--
			if depth == 0 {
				return i, true
			}
		}
	}
	return 0, false
}

func tfVar(name string) string {
	if strings.HasPrefix(name, "TF_VAR_") {
		return name
	}
	return "TF_VAR_" + name
}

func screaming(s string) bool {
	if s == "" {
		return false
	}
	letter := false
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			letter = true
			continue
		}
		if r == '_' || (r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return letter
}

func readHCLString(src string, i int) (string, int) {
	q := src[i]
	j := i + 1
	var b strings.Builder
	for j < len(src) {
		if src[j] == '\\' && j+1 < len(src) {
			b.WriteByte(src[j+1])
			j += 2
			continue
		}
		if src[j] == q {
			return b.String(), j + 1
		}
		if src[j] == '\n' {
			break
		}
		b.WriteByte(src[j])
		j++
	}
	return b.String(), j
}

func lineAt(src string, i int) int {
	if i < 0 {
		i = 0
	}
	if i > len(src) {
		i = len(src)
	}
	return strings.Count(src[:i], "\n") + 1
}

func ident(s string) bool {
	if s == "" || !identStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !identByte(s[i]) {
			return false
		}
	}
	return true
}

func identStart(c byte) bool {
	return c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func identByte(c byte) bool {
	return identStart(c) || (c >= '0' && c <= '9')
}

func envNode(kind, name, file string, line int, via, def, lang, key string) *graph.Node {
	name = strings.TrimSpace(name)
	if name == "" || line < 1 {
		return nil
	}
	ntype := graph.NodeDependency
	if kind == "env_def" {
		ntype = graph.NodeVariable
	}
	props := map[string]string{"kind": kind, "via": via}
	if def != "" {
		props["default"] = def
	}
	if key != "" && key != name {
		props["key"] = key
	}
	return &graph.Node{
		ID:            graph.NewNodeID(string(ntype), file, kind+":"+name+":"+strconv.Itoa(line)+":"+via),
		Type:          ntype,
		Name:          name,
		QualifiedName: name,
		FilePath:      file,
		Line:          line,
		Language:      lang,
		Properties:    props,
	}
}

func dedupeEnv(nodes []*graph.Node) []*graph.Node {
	seen := map[string]bool{}
	var out []*graph.Node
	for _, n := range nodes {
		if n == nil {
			continue
		}
		k := n.Properties["kind"] + "\x00" + n.Name + "\x00" + n.FilePath + "\x00" + strconv.Itoa(n.Line) + "\x00" + n.Properties["via"]
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, n)
	}
	return out
}
