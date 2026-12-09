package yaml

import (
	"regexp"
	"strconv"
	"strings"

	yamlv3 "go.yaml.in/yaml/v3"

	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Extract returns env definitions from compose environment blocks, Kubernetes
// and Helm env lists, and GitHub workflow env maps. Helm templates that are
// not valid YAML fall back to a line scan. A literal value is the default;
// a Helm default filter is the default when the value is a template.
func Extract(filePath string, content []byte) []*graph.Node {
	if len(strings.TrimSpace(string(content))) == 0 {
		return nil
	}
	var root yamlv3.Node
	if err := yamlv3.Unmarshal(content, &root); err != nil {
		return dedupeEnv(extractYAMLLines(filePath, content))
	}
	nodes := extractYAMLTree(filePath, &root)
	// A Helm value like `{{ .Values.x | default "anon" }}` is often not a
	// scalar, so the tree keeps the name and drops the literal default.
	if strings.Contains(string(content), "{{") {
		nodes = fillEnvDefaults(nodes, extractYAMLLines(filePath, content))
	}
	return dedupeEnv(nodes)
}

// ExtractDotEnv returns env definitions from a dotenv file. export and
// surrounding quotes are stripped. Comments are not definitions.
func ExtractDotEnv(filePath string, content []byte) []*graph.Node {
	var nodes []*graph.Node
	for i, line := range strings.Split(string(content), "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		trim = strings.TrimPrefix(trim, "export ")
		key, val, ok := strings.Cut(trim, "=")
		key = strings.TrimSpace(key)
		if !ok || !envIdent(key) {
			continue
		}
		nodes = append(nodes, envNode("env_def", key, filePath, i+1, "dotenv", trimQuotes(strings.TrimSpace(val)), "dotenv", ""))
	}
	return nodes
}

func extractYAMLTree(filePath string, root *yamlv3.Node) []*graph.Node {
	via := classifyYAML(filePath)
	if docHas(root, "jobs") && docHas(root, "on") {
		via = "workflow"
	}
	if via != "workflow" && via != "helm" && docHas(root, "services") {
		via = "compose"
	}
	var nodes []*graph.Node
	walkEnv(root, via, filePath, &nodes)
	return nodes
}

func walkEnv(node *yamlv3.Node, via, filePath string, nodes *[]*graph.Node) {
	if node == nil {
		return
	}
	switch node.Kind {
	case yamlv3.DocumentNode, yamlv3.SequenceNode:
		for _, c := range node.Content {
			walkEnv(c, via, filePath, nodes)
		}
	case yamlv3.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			val := node.Content[i+1]
			if key.Value == "env" || key.Value == "environment" {
				*nodes = append(*nodes, emitEnv(val, via, filePath)...)
				continue
			}
			walkEnv(val, via, filePath, nodes)
		}
	}
}

func emitEnv(node *yamlv3.Node, via, filePath string) []*graph.Node {
	if node == nil {
		return nil
	}
	var nodes []*graph.Node
	switch node.Kind {
	case yamlv3.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			val := node.Content[i+1]
			if !envIdent(key.Value) {
				continue
			}
			def := ""
			if val.Kind == yamlv3.ScalarNode {
				def = literalDefault(val.Value)
			}
			nodes = append(nodes, envNode("env_def", key.Value, filePath, key.Line, via, def, string(parser.LangYAML), ""))
		}
	case yamlv3.SequenceNode:
		for _, item := range node.Content {
			switch item.Kind {
			case yamlv3.ScalarNode:
				name, def, ok := splitEnvAssign(item.Value)
				if ok {
					nodes = append(nodes, envNode("env_def", name, filePath, item.Line, via, def, string(parser.LangYAML), ""))
				}
			case yamlv3.MappingNode:
				name, nameLine, def, ok := k8sEnv(item)
				if ok {
					nodes = append(nodes, envNode("env_def", name, filePath, nameLine, via, def, string(parser.LangYAML), ""))
				}
			}
		}
	case yamlv3.ScalarNode:
		name, def, ok := splitEnvAssign(node.Value)
		if ok {
			nodes = append(nodes, envNode("env_def", name, filePath, node.Line, via, def, string(parser.LangYAML), ""))
		}
	}
	return nodes
}

func k8sEnv(item *yamlv3.Node) (name string, line int, def string, ok bool) {
	var value string
	hasValue := false
	for i := 0; i+1 < len(item.Content); i += 2 {
		key := item.Content[i]
		val := item.Content[i+1]
		switch key.Value {
		case "name":
			if val.Kind == yamlv3.ScalarNode && envIdent(val.Value) {
				name = val.Value
				line = key.Line
			}
		case "value":
			if val.Kind == yamlv3.ScalarNode {
				value = val.Value
				hasValue = true
			}
		}
	}
	if name == "" {
		return "", 0, "", false
	}
	if hasValue {
		def = literalDefault(value)
	}
	if line < 1 {
		line = item.Line
	}
	return name, line, def, true
}

func splitEnvAssign(v string) (name, def string, ok bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", "", false
	}
	key, val, found := strings.Cut(v, "=")
	key = strings.TrimSpace(key)
	if !envIdent(key) {
		return "", "", false
	}
	if !found {
		return key, "", true
	}
	return key, literalDefault(strings.TrimSpace(val)), true
}

var helmDefault = regexp.MustCompile(`default\s+["']([^"']*)["']`)

func literalDefault(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || v == "~" || v == "null" || v == "Null" || v == "NULL" {
		return ""
	}
	if strings.Contains(v, "{{") {
		if m := helmDefault.FindStringSubmatch(v); len(m) == 2 {
			return m[1]
		}
		return ""
	}
	return trimQuotes(v)
}

func trimQuotes(v string) string {
	if len(v) >= 2 {
		if (v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'') {
			return v[1 : len(v)-1]
		}
	}
	return v
}

func classifyYAML(filePath string) string {
	p := strings.ToLower(strings.ReplaceAll(filePath, "\\", "/"))
	switch {
	case strings.Contains(p, ".github/workflows/"):
		return "workflow"
	case strings.Contains(p, "compose"):
		return "compose"
	case strings.Contains(p, "/templates/") || strings.Contains(p, "/charts/") || strings.Contains(p, "helm"):
		return "helm"
	default:
		return "k8s"
	}
}

func docHas(root *yamlv3.Node, key string) bool {
	if root == nil {
		return false
	}
	docs := []*yamlv3.Node{root}
	if root.Kind == yamlv3.DocumentNode {
		docs = root.Content
	}
	for _, doc := range docs {
		if doc == nil || doc.Kind != yamlv3.MappingNode {
			continue
		}
		for i := 0; i+1 < len(doc.Content); i += 2 {
			if doc.Content[i].Value == key {
				return true
			}
		}
	}
	return false
}

func extractYAMLLines(filePath string, content []byte) []*graph.Node {
	via := classifyYAML(filePath)
	lines := strings.Split(string(content), "\n")
	var nodes []*graph.Node
	inEnv := false
	envIndent := 0
	pending := ""
	pendingLine := 0
	for i, raw := range lines {
		line := strings.TrimRight(raw, "\r")
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		indent := indentOf(line)
		if inEnv && indent <= envIndent {
			inEnv = false
			pending = ""
		}
		if !inEnv {
			if trim == "env:" || trim == "environment:" || strings.HasPrefix(trim, "env:") || strings.HasPrefix(trim, "environment:") {
				if trim == "env:" || trim == "environment:" {
					inEnv = true
					envIndent = indent
				}
			}
			continue
		}
		if m := nameLineRe.FindStringSubmatch(trim); m != nil {
			pending = m[1]
			pendingLine = i + 1
			continue
		}
		if pending != "" && (strings.HasPrefix(trim, "value:") || strings.HasPrefix(trim, "value :")) {
			val := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(trim, "value:"), "value :"))
			nodes = append(nodes, envNode("env_def", pending, filePath, pendingLine, via, literalDefault(val), string(parser.LangYAML), ""))
			pending = ""
			continue
		}
		item := strings.TrimSpace(strings.TrimPrefix(trim, "-"))
		if strings.HasPrefix(trim, "-") {
			if name, def, ok := splitEnvAssign(item); ok {
				nodes = append(nodes, envNode("env_def", name, filePath, i+1, via, def, string(parser.LangYAML), ""))
				pending = ""
				continue
			}
		}
		if m := mapLineRe.FindStringSubmatch(trim); m != nil && !strings.HasPrefix(trim, "-") {
			nodes = append(nodes, envNode("env_def", m[1], filePath, i+1, via, literalDefault(m[2]), string(parser.LangYAML), ""))
		}
	}
	return nodes
}

var (
	nameLineRe = regexp.MustCompile(`^-+\s*name:\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?\s*$`)
	mapLineRe  = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*):\s*(.*)$`)
)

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

func envIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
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

func fillEnvDefaults(primary, extra []*graph.Node) []*graph.Node {
	type key struct {
		kind, name, file, via string
		line                  int
	}
	index := map[key]*graph.Node{}
	var out []*graph.Node
	for _, n := range primary {
		if n == nil {
			continue
		}
		k := key{n.Properties["kind"], n.Name, n.FilePath, n.Properties["via"], n.Line}
		if _, ok := index[k]; ok {
			continue
		}
		index[k] = n
		out = append(out, n)
	}
	for _, n := range extra {
		if n == nil {
			continue
		}
		k := key{n.Properties["kind"], n.Name, n.FilePath, n.Properties["via"], n.Line}
		if cur, ok := index[k]; ok {
			if cur.Properties["default"] == "" && n.Properties["default"] != "" {
				cur.Properties["default"] = n.Properties["default"]
			}
			continue
		}
		index[k] = n
		out = append(out, n)
	}
	return out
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
