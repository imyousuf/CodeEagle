package gold

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/imyousuf/CodeEagle/tools/agenteval/oracle"
	"github.com/imyousuf/CodeEagle/tools/agenteval/schema"
)

type Issue struct {
	ID      string `json:"id"`
	Message string `json:"message"`
}

// Check restricts file evidence to HEAD's tracked paths, and resolves Go
// definitions with compiler types rather than accepting textual mentions.
func Check(repo string, qs []schema.Question) ([]Issue, error) {
	cmd := exec.Command("git", "ls-tree", "-r", "--name-only", "HEAD")
	cmd.Dir = repo
	b, e := cmd.Output()
	if e != nil {
		return nil, e
	}
	tracked := map[string]bool{}
	for _, p := range strings.Split(string(b), "\n") {
		tracked[p] = true
	}
	return check(repo, qs, tracked)
}
func check(repo string, qs []schema.Question, tracked map[string]bool) ([]Issue, error) {
	var e error
	var issues []Issue
	add := func(id, msg string) { issues = append(issues, Issue{id, msg}) }
	var o *oracle.Oracle
	var definitions []string
	needsGo := false
	requested := map[string]bool{}
	for _, q := range qs {
		for _, f := range append(append(append([]string{}, q.Gold.Files...), q.Gold.RequiredFiles...), q.Gold.ContextFiles...) {
			requested[f] = true
			if !tracked[f] {
				add(q.ID, "missing file at HEAD: "+f)
			}
			if strings.HasSuffix(f, ".go") && len(q.Gold.Symbols) > 0 {
				needsGo = true
			}
		}
	}
	if needsGo {
		o, e = oracle.Load(repo)
		if e != nil {
			return nil, e
		}
	}
	// Python's standard parser provides exact definition names, including async
	// functions and classes. No repository source is executed.
	for f := range requested {
		if !tracked[f] {
			continue
		}
		switch filepath.Ext(f) {
		case ".py":
			cmd := exec.Command("python3", "-c", `import ast,json,sys
t=ast.parse(open(sys.argv[1]).read()); print(json.dumps([n.name for n in ast.walk(t) if isinstance(n,(ast.FunctionDef,ast.AsyncFunctionDef,ast.ClassDef))]))`, filepath.Join(repo, f))
			b, e := cmd.Output()
			if e != nil {
				return nil, fmt.Errorf("parse %s: %w", f, e)
			}
			var names []string
			if e = json.Unmarshal(b, &names); e != nil {
				return nil, e
			}
			definitions = append(definitions, names...)
		case ".ts", ".tsx", ".js", ".jsx":
			// Use TypeScript's compiler parser when a set contains JS/TS gold. The
			// harness deliberately fails if it is unavailable, rather than using regex.
			cmd := exec.Command("node", "-e", `const ts=require('typescript'),fs=require('fs');const f=ts.createSourceFile(process.argv[1],fs.readFileSync(process.argv[1],'utf8'),ts.ScriptTarget.Latest,true);if(f.parseDiagnostics.length)throw Error('syntax errors in '+process.argv[1]);let a=[];function visit(n){if(n.name&&[ts.SyntaxKind.FunctionDeclaration,ts.SyntaxKind.ClassDeclaration,ts.SyntaxKind.InterfaceDeclaration,ts.SyntaxKind.MethodDeclaration,ts.SyntaxKind.VariableDeclaration,ts.SyntaxKind.TypeAliasDeclaration].includes(n.kind))a.push(n.name.getText(f));ts.forEachChild(n,visit)}visit(f);console.log(JSON.stringify(a))`, filepath.Join(repo, f))
			cmd.Dir = repo
			b, e := cmd.Output()
			if e != nil {
				return nil, fmt.Errorf("TypeScript parser required for %s (install typescript in the evaluated copy): %w", f, e)
			}
			var names []string
			if e = json.Unmarshal(b, &names); e != nil {
				return nil, e
			}
			definitions = append(definitions, names...)
		}
	}
	for _, q := range qs {
		for _, s := range q.Gold.Symbols {
			found := o != nil && len(o.Definitions(s)) > 0
			for _, n := range definitions {
				if n == s {
					found = true
				}
			}
			if !found {
				add(q.ID, "undefined symbol: "+s)
			}
		}
		for _, r := range q.Gold.Rubric {
			file, line, ok := strings.Cut(r.Evidence, ":")
			n, e := strconv.Atoi(line)
			if !ok || e != nil || n < 1 || !tracked[file] {
				add(q.ID, "invalid evidence: "+r.Evidence)
				continue
			}
			b, e := os.ReadFile(filepath.Join(repo, file))
			if e != nil {
				return nil, e
			}
			lines := strings.Split(string(b), "\n")
			if n > len(lines) || (r.Identifier != "" && !regexp.MustCompile(`\b`+regexp.QuoteMeta(r.Identifier)+`\b`).MatchString(lines[n-1])) {
				add(q.ID, "evidence line does not contain identifier: "+r.Evidence)
			}
		}
	}
	return issues, nil
}
