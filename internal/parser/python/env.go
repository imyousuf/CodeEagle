package python

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Extract returns Python env reads. os.getenv, os.environ[...], and
// os.environ.get capture a literal default when one is present. A pydantic
// BaseSettings field (or a class that sets env_prefix) becomes an env read
// whose name is the field in upper snake, plus any env_prefix, unless alias
// names it explicitly.
func Extract(filePath string, content []byte) []*graph.Node {
	src := string(content)
	if strings.TrimSpace(src) == "" {
		return nil
	}
	alias, bareGetenv, bareEnviron := pythonOSImports(src)
	var nodes []*graph.Node
	for i := 0; i < len(src); {
		if src[i] == '#' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if src[i] == '"' || src[i] == '\'' {
			_, i = readPyString(src, i)
			continue
		}
		if name, via, def, next, ok := pythonCallAt(src, i, alias, bareGetenv, bareEnviron); ok {
			nodes = append(nodes, envNode("env_read", name, filePath, lineAt(src, i), via, def, string(parser.LangPython), ""))
			i = next
			continue
		}
		i++
	}
	nodes = append(nodes, pythonSettings(filePath, src)...)
	return dedupeEnv(nodes)
}

func pythonOSImports(src string) (alias string, bareGetenv, bareEnviron bool) {
	lines := strings.Split(src, "\n")
	var pending string
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if pending != "" {
			pending += " " + trim
			if strings.Contains(pending, ")") {
				trim = pending
				pending = ""
			} else {
				continue
			}
		} else if strings.HasPrefix(trim, "from ") && strings.Contains(trim, "(") && !strings.Contains(trim, ")") {
			pending = trim
			continue
		}
		if strings.HasPrefix(trim, "import os as ") {
			name := strings.TrimSpace(strings.TrimPrefix(trim, "import os as "))
			fields := strings.Fields(name)
			if len(fields) > 0 && ident(fields[0]) {
				alias = fields[0]
			}
			continue
		}
		if trim == "import os" || strings.HasPrefix(trim, "import os ") || strings.HasPrefix(trim, "import os,") {
			if alias == "" {
				alias = "os"
			}
			continue
		}
		if !strings.HasPrefix(trim, "from os import ") {
			continue
		}
		rest := strings.Trim(strings.TrimPrefix(trim, "from os import "), "()")
		for _, part := range strings.Split(rest, ",") {
			part = strings.TrimSpace(part)
			orig, as, _ := strings.Cut(part, " as ")
			orig = strings.TrimSpace(orig)
			as = strings.TrimSpace(as)
			shown := orig
			if as != "" {
				shown = as
			}
			switch orig {
			case "getenv":
				bareGetenv = shown == "getenv"
			case "environ":
				bareEnviron = shown == "environ"
			}
		}
	}
	if alias == "" {
		alias = "os"
	}
	return alias, bareGetenv, bareEnviron
}

func pythonCallAt(src string, i int, alias string, bareGetenv, bareEnviron bool) (name, via, def string, next int, ok bool) {
	type needle struct {
		text string
		via  string
		brk  bool
	}
	needles := []needle{
		{alias + ".getenv", "os.getenv", false},
		{alias + ".environ.get", "os.environ.get", false},
		{alias + ".environ", "os.environ", true},
	}
	if bareGetenv {
		needles = append(needles, needle{"getenv", "os.getenv", false})
	}
	if bareEnviron {
		needles = append(needles, needle{"environ.get", "os.environ.get", false}, needle{"environ", "os.environ", true})
	}
	for _, n := range needles {
		if !hasIdent(src, i, n.text) {
			continue
		}
		j := skipSpace(src, i+len(n.text))
		if n.brk {
			if j >= len(src) || src[j] != '[' {
				continue
			}
			args := readBracketString(src, j)
			if len(args) == 0 {
				continue
			}
			return args[0], n.via, "", j + 1, true
		}
		if j >= len(src) || src[j] != '(' {
			continue
		}
		args, end := readCallStrings(src, j)
		if len(args) == 0 || !ident(args[0]) {
			continue
		}
		d := ""
		if len(args) > 1 {
			d = args[1]
		}
		return args[0], n.via, d, end, true
	}
	return "", "", "", i, false
}

func pythonSettings(filePath, src string) []*graph.Node {
	lines := strings.Split(src, "\n")
	inTriple := false
	var nodes []*graph.Node
	for i := 0; i < len(lines); i++ {
		if inTriple {
			if strings.Count(lines[i], `"""`)%2 == 1 || strings.Count(lines[i], "'''")%2 == 1 {
				inTriple = false
			}
			continue
		}
		trim := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trim, "#") {
			continue
		}
		if (strings.Contains(trim, `"""`) && strings.Count(trim, `"""`)%2 == 1) || (strings.Contains(trim, "'''") && strings.Count(trim, "'''")%2 == 1) {
			inTriple = true
		}
		indent, header, ok := classHeader(lines[i])
		if !ok {
			continue
		}
		bodyStart := i + 1
		bodyEnd := bodyStart
		for bodyEnd < len(lines) {
			ln := lines[bodyEnd]
			if strings.TrimSpace(ln) == "" || strings.HasPrefix(strings.TrimSpace(ln), "#") {
				bodyEnd++
				continue
			}
			if indentOf(ln) <= indent {
				break
			}
			bodyEnd++
		}
		body := lines[bodyStart:bodyEnd]
		if settingsClass(header, body) {
			nodes = append(nodes, settingsFields(filePath, bodyStart, body)...)
		}
		i = bodyEnd - 1
	}
	return nodes
}

func classHeader(line string) (indent int, header string, ok bool) {
	trim := strings.TrimSpace(line)
	if !strings.HasPrefix(trim, "class ") {
		return 0, "", false
	}
	return indentOf(line), trim, true
}

func settingsClass(header string, body []string) bool {
	bases := false
	if i := strings.Index(header, "("); i >= 0 {
		for _, part := range strings.Split(header[i:], ",") {
			part = strings.Trim(part, " \t():")
			if part == "BaseSettings" || strings.HasSuffix(part, ".BaseSettings") {
				bases = true
			}
		}
	}
	if bases {
		return true
	}
	// A nested Config class can mention env_prefix without being a settings
	// model. Only the settings class itself should emit fields.
	name := strings.TrimPrefix(strings.TrimSpace(header), "class ")
	name, _, _ = strings.Cut(name, "(")
	name, _, _ = strings.Cut(name, ":")
	if !strings.Contains(name, "Settings") {
		return false
	}
	text := strings.Join(body, "\n")
	return strings.Contains(text, "env_prefix") || strings.Contains(text, "SettingsConfigDict")
}

func settingsFields(filePath string, bodyStart int, body []string) []*graph.Node {
	prefix := ""
	if m := envPrefixRe.FindStringSubmatch(strings.Join(body, "\n")); len(m) == 2 {
		prefix = m[1]
	}
	var nodes []*graph.Node
	suite := -1
	for _, ln := range body {
		if strings.TrimSpace(ln) == "" || strings.HasPrefix(strings.TrimSpace(ln), "#") {
			continue
		}
		suite = indentOf(ln)
		break
	}
	if suite < 0 {
		return nil
	}
	for i := 0; i < len(body); i++ {
		if strings.TrimSpace(body[i]) == "" || strings.HasPrefix(strings.TrimSpace(body[i]), "#") {
			continue
		}
		if indentOf(body[i]) != suite {
			continue
		}
		stmt := strings.TrimSpace(body[i])
		line := bodyStart + i + 1
		for i+1 < len(body) && strings.Count(stmt, "(") > strings.Count(stmt, ")") {
			i++
			stmt += " " + strings.TrimSpace(body[i])
		}
		field, rhs, ok := fieldStmt(stmt)
		if !ok {
			continue
		}
		alias := ""
		if m := aliasRe.FindStringSubmatch(stmt); len(m) == 2 {
			alias = m[1]
		}
		name := alias
		if name == "" {
			name = strings.ToUpper(prefix + field)
		}
		nodes = append(nodes, envNode("env_read", name, filePath, line, "pydantic", pyDefault(rhs), string(parser.LangPython), field))
	}
	return nodes
}

func fieldStmt(stmt string) (field, rhs string, ok bool) {
	trim := strings.TrimSpace(stmt)
	switch {
	case strings.HasPrefix(trim, "def "), strings.HasPrefix(trim, "async def "), strings.HasPrefix(trim, "class "), strings.HasPrefix(trim, "@"):
		return "", "", false
	}
	if m := annRe.FindStringSubmatch(trim); m != nil {
		if skipField(m[1]) {
			return "", "", false
		}
		return m[1], strings.TrimSpace(m[3]), true
	}
	if m := assignRe.FindStringSubmatch(trim); m != nil {
		if skipField(m[1]) {
			return "", "", false
		}
		return m[1], strings.TrimSpace(m[2]), true
	}
	return "", "", false
}

func skipField(name string) bool {
	switch name {
	case "model_config", "Config", "model_fields":
		return true
	default:
		return false
	}
}

func pyDefault(rhs string) string {
	rhs = strings.TrimSpace(rhs)
	if rhs == "" {
		return ""
	}
	if m := dqDefaultRe.FindStringSubmatch(rhs); len(m) == 2 {
		return m[1]
	}
	if m := sqDefaultRe.FindStringSubmatch(rhs); len(m) == 2 {
		return m[1]
	}
	if len(rhs) >= 2 && (rhs[0] == '"' || rhs[0] == '\'') {
		if v, n := readPyString(rhs, 0); n > 1 {
			return v
		}
	}
	if rhs == "True" || rhs == "False" {
		return rhs
	}
	if numRe.MatchString(rhs) {
		return rhs
	}
	return ""
}

var (
	envPrefixRe = regexp.MustCompile(`env_prefix\s*=\s*['"]([^'"]*)['"]`)
	aliasRe     = regexp.MustCompile(`(?:validation_alias|alias)\s*=\s*['"]([^'"]+)['"]`)
	annRe       = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*:\s*(.*?)\s*(?:=\s*(.*))?$`)
	assignRe    = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$`)
	dqDefaultRe = regexp.MustCompile(`(?i)default\s*=\s*"([^"]*)"`)
	sqDefaultRe = regexp.MustCompile(`(?i)default\s*=\s*'([^']*)'`)
	numRe       = regexp.MustCompile(`^-?\d+(\.\d+)?$`)
)

func readCallStrings(src string, i int) ([]string, int) {
	if i >= len(src) || src[i] != '(' {
		return nil, i
	}
	depth := 0
	var args []string
	for i < len(src) {
		switch src[i] {
		case '(':
			depth++
			i++
		case ')':
			depth--
			i++
			if depth == 0 {
				return args, i
			}
		case '#':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case '"', '\'':
			lit, n := readPyString(src, i)
			args = append(args, lit)
			i = n
		default:
			i++
		}
	}
	return args, i
}

func readBracketString(src string, i int) []string {
	if i >= len(src) || src[i] != '[' {
		return nil
	}
	i = skipSpace(src, i+1)
	if i >= len(src) || (src[i] != '"' && src[i] != '\'') {
		return nil
	}
	lit, _ := readPyString(src, i)
	if !ident(lit) {
		return nil
	}
	return []string{lit}
}

func readPyString(src string, i int) (string, int) {
	if i >= len(src) {
		return "", i
	}
	if strings.HasPrefix(src[i:], `"""`) || strings.HasPrefix(src[i:], "'''") {
		q := src[i : i+3]
		j := strings.Index(src[i+3:], q)
		if j < 0 {
			return src[i+3:], len(src)
		}
		return src[i+3 : i+3+j], i + 3 + j + 3
	}
	q := src[i]
	j := i + 1
	for j < len(src) {
		if src[j] == '\\' && j+1 < len(src) {
			j += 2
			continue
		}
		if src[j] == q {
			raw := src[i : j+1]
			if v, err := strconv.Unquote(raw); err == nil {
				return v, j + 1
			}
			return src[i+1 : j], j + 1
		}
		if src[j] == '\n' {
			return "", j
		}
		j++
	}
	return "", len(src)
}

func hasIdent(src string, i int, needle string) bool {
	if i < 0 || i+len(needle) > len(src) || !strings.HasPrefix(src[i:], needle) {
		return false
	}
	if i > 0 && identByte(src[i-1]) {
		return false
	}
	end := i + len(needle)
	if end < len(src) && identByte(src[end]) {
		return false
	}
	return true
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

func skipSpace(src string, i int) int {
	for i < len(src) && (src[i] == ' ' || src[i] == '\t' || src[i] == '\n' || src[i] == '\r') {
		i++
	}
	return i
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

func indentOf(line string) int {
	n := 0
	for _, r := range line {
		switch r {
		case ' ':
			n++
		case '\t':
			n += 4
		default:
			return n
		}
	}
	return n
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
