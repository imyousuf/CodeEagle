package typescript

import (
	"strconv"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Extract returns TypeScript and JavaScript env reads. process.env.X,
// process.env["X"], and import.meta.env.X are reads. A literal after ?? or
// || is the default. Quoted strings are not reads; comments are not reads.
func Extract(filePath string, content []byte) []*graph.Node {
	src := string(content)
	if strings.TrimSpace(src) == "" {
		return nil
	}
	var nodes []*graph.Node
	for i := 0; i < len(src); {
		if strings.HasPrefix(src[i:], "//") {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if strings.HasPrefix(src[i:], "/*") {
			if j := strings.Index(src[i+2:], "*/"); j >= 0 {
				i = i + 4 + j
			} else {
				break
			}
			continue
		}
		if src[i] == '"' || src[i] == '\'' {
			_, i = readJSString(src, i)
			continue
		}
		via := ""
		switch {
		case hasIdent(src, i, "import.meta.env"):
			via = "import.meta.env"
		case hasIdent(src, i, "process.env"):
			via = "process.env"
		}
		if via != "" {
			name, def, next, ok := readEnvAccess(src, i+len(via))
			if ok {
				nodes = append(nodes, envNode("env_read", name, filePath, lineAt(src, i), via, def, string(parser.LangTypeScript), ""))
				i = next
				continue
			}
		}
		i++
	}
	return dedupeEnv(nodes)
}

func readEnvAccess(src string, i int) (name, def string, next int, ok bool) {
	i = skipSpace(src, i)
	if i >= len(src) {
		return "", "", i, false
	}
	if src[i] == '.' {
		ident, j := readIdent(src, i+1)
		if ident == "" {
			return "", "", i, false
		}
		return ident, trailingDefault(src, j), j, true
	}
	if src[i] == '[' {
		k := skipSpace(src, i+1)
		if k >= len(src) || (src[k] != '"' && src[k] != '\'' && src[k] != '`') {
			return "", "", i, false
		}
		lit, n := readJSString(src, k)
		if !ident(lit) {
			return "", "", i, false
		}
		n = skipSpace(src, n)
		if n < len(src) && src[n] == ']' {
			n++
		}
		return lit, trailingDefault(src, n), n, true
	}
	return "", "", i, false
}

func trailingDefault(src string, i int) string {
	j := skipSpace(src, i)
	switch {
	case strings.HasPrefix(src[j:], "??"):
		j += 2
	case strings.HasPrefix(src[j:], "||"):
		j += 2
	default:
		return ""
	}
	j = skipSpace(src, j)
	if j >= len(src) || (src[j] != '"' && src[j] != '\'' && src[j] != '`') {
		return ""
	}
	lit, n := readJSString(src, j)
	if strings.Contains(src[j:n], "${") {
		return ""
	}
	return lit
}

func readIdent(src string, i int) (string, int) {
	if i >= len(src) || !identStart(src[i]) {
		return "", i
	}
	j := i + 1
	for j < len(src) && identByte(src[j]) {
		j++
	}
	return src[i:j], j
}

func readJSString(src string, i int) (string, int) {
	if i >= len(src) {
		return "", i
	}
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
		if src[j] == '\n' && q != '`' {
			return b.String(), j
		}
		b.WriteByte(src[j])
		j++
	}
	return b.String(), j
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
