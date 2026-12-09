package golang

import (
	"go/ast"
	goparser "go/parser"
	"go/token"
	"strconv"
	"strings"
	"unicode"

	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Extract returns env reads in a Go file. os.Getenv and os.LookupEnv are
// reads. viper Get* and BindEnv are reads of the viper key's env form
// (dots become underscores). viper.SetDefault is a read that records the
// literal default. ParseFile is unchanged: indexing keeps today's nodes,
// and config asks Extract directly.
func Extract(filePath string, content []byte) []*graph.Node {
	if len(strings.TrimSpace(string(content))) == 0 {
		return nil
	}
	fset := token.NewFileSet()
	file, err := goparser.ParseFile(fset, filePath, content, goparser.SkipObjectResolution)
	if err != nil || file == nil {
		return nil
	}
	osAlias := map[string]bool{}
	viperAlias := map[string]bool{}
	osDot, viperDot := false, false
	for _, imp := range file.Imports {
		if imp.Path == nil {
			continue
		}
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		local := ""
		if imp.Name != nil {
			local = imp.Name.Name
		}
		switch {
		case path == "os":
			switch local {
			case ".":
				osDot = true
			case "_":
			case "":
				osAlias["os"] = true
			default:
				osAlias[local] = true
			}
		case path == "github.com/spf13/viper" || strings.HasSuffix(path, "/viper"):
			switch local {
			case ".":
				viperDot = true
			case "_":
			case "":
				viperAlias["viper"] = true
			default:
				viperAlias[local] = true
			}
		}
	}
	var nodes []*graph.Node
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		recv, method, bare := callSelector(call)
		line := fset.Position(call.Pos()).Line
		if line < 1 {
			return true
		}
		if (!bare && osAlias[recv]) || (bare && osDot) {
			if method == "Getenv" || method == "LookupEnv" {
				key, ok := stringArg(call, 0)
				if ok {
					nodes = append(nodes, envNode("env_read", key, filePath, line, "os."+method, "", string(parser.LangGo), ""))
				}
			}
			return true
		}
		if (!bare && viperAlias[recv]) || (bare && viperDot) {
			nodes = append(nodes, viperCall(filePath, line, method, call)...)
		}
		return true
	})
	return dedupeEnv(nodes)
}

func callSelector(call *ast.CallExpr) (recv, method string, bare bool) {
	switch fun := call.Fun.(type) {
	case *ast.SelectorExpr:
		id, ok := fun.X.(*ast.Ident)
		if !ok {
			return "", "", false
		}
		return id.Name, fun.Sel.Name, false
	case *ast.Ident:
		return "", fun.Name, true
	default:
		return "", "", false
	}
}

func viperCall(filePath string, line int, method string, call *ast.CallExpr) []*graph.Node {
	switch method {
	case "SetDefault":
		key, ok := stringArg(call, 0)
		if !ok {
			return nil
		}
		def, _ := literalArg(call, 1)
		return []*graph.Node{envNode("env_read", viperEnv(key), filePath, line, "viper.SetDefault", def, string(parser.LangGo), key)}
	case "BindEnv":
		key, ok := stringArg(call, 0)
		if !ok {
			return nil
		}
		name := viperEnv(key)
		if env, ok := stringArg(call, 1); ok && env != "" {
			name = env
		}
		return []*graph.Node{envNode("env_read", name, filePath, line, "viper.BindEnv", "", string(parser.LangGo), key)}
	default:
		if !viperReads[method] {
			return nil
		}
		key, ok := stringArg(call, 0)
		if !ok {
			return nil
		}
		return []*graph.Node{envNode("env_read", viperEnv(key), filePath, line, "viper."+method, "", string(parser.LangGo), key)}
	}
}

var viperReads = map[string]bool{
	"Get": true, "GetString": true, "GetInt": true, "GetInt32": true, "GetInt64": true,
	"GetUint": true, "GetUint16": true, "GetUint32": true, "GetUint64": true,
	"GetFloat64": true, "GetBool": true, "GetDuration": true, "GetTime": true,
	"GetSizeInBytes": true, "GetStringSlice": true, "GetStringMap": true,
	"GetStringMapString": true, "GetStringMapStringSlice": true,
}

func viperEnv(key string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(key) {
		switch r {
		case '.', '-', ' ':
			b.WriteByte('_')
		default:
			b.WriteRune(unicode.ToUpper(r))
		}
	}
	return b.String()
}

func stringArg(call *ast.CallExpr, n int) (string, bool) {
	if n >= len(call.Args) {
		return "", false
	}
	lit, ok := call.Args[n].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	v, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	return v, true
}

func literalArg(call *ast.CallExpr, n int) (string, bool) {
	if s, ok := stringArg(call, n); ok {
		return s, true
	}
	if n >= len(call.Args) {
		return "", false
	}
	lit, ok := call.Args[n].(*ast.BasicLit)
	if !ok {
		return "", false
	}
	return lit.Value, true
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
