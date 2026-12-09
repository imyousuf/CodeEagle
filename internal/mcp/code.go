package mcp

import "github.com/imyousuf/CodeEagle/internal/agents"

// CodeInstructions is shared by code-mode MCP and the printable project guide.
const CodeInstructions = "This repository is indexed by CodeEagle. Prefer its tools over grep and whole-file reads: each call returns a short budgeted block with path:line evidence. Start with def for definitions; request body=true (CLI: def --body) for one function. Use callers and refs for relationships resolved across packages and through interfaces; batch names comma-separated. Use impls for implementations, tests for coverage evidence, pkg for package context, outline for file structure, and explain for callers, callees and tests together. Use search for literal strings, environment variables or URLs grouped by enclosing function; where for where something is handled, flow for cross-service paths, and config for environment keys. Read only missing source lines with offset/limit; read whole files when needed to edit. Fall back to grep when results are not relevant or say not indexed. Stop once you can answer with citations, usually within six calls. Do not re-verify path:line evidence already returned."

type describedCodeTool struct {
	agents.Tool
	description string
}

func (t describedCodeTool) Description() string { return t.description }

// DescribeCodeTool preserves execution and schemas while keeping discovery concise.
func DescribeCodeTool(tool agents.Tool) agents.Tool {
	if description, ok := codeDescriptions[tool.Name()]; ok {
		return describedCodeTool{Tool: tool, description: description}
	}
	return tool
}

var codeDescriptions = map[string]string{
	"def":     "Definitions and signatures with path:line, optionally the function body. Use instead of grep or a whole-file read to inspect one symbol.",
	"outline": "Symbols and signatures in a file, with line locations. Use instead of reading the whole file to learn its structure.",
	"explain": "A symbol's callers, callees and tests in one compact answer. Use instead of several grep searches to understand its context.",
	"callers": "Call sites resolved across packages and through interfaces, with path:line and calling functions; tests grouped. Use instead of grep to find who calls a symbol.",
	"refs":    "Indexed references and graph relationships, including unresolved evidence, with path:line. Use instead of grep for symbol usage; batch names comma-separated.",
	"impls":   "Resolved implementations of an interface with source locations. Use instead of grep to find types satisfying a contract.",
	"tests":   "Tests linked to a symbol or file, with evidence and locations. Use instead of grep to find relevant tests before a change.",
	"impact":  "Affected symbols and files reached through graph relationships. Use instead of repeated grep searches to scope a change.",
	"pkg":     "Package context and its indexed structure in a compact block. Use instead of listing and reading every file to understand a package.",
	"where":   "Ranked code locations for a natural-language question. Use instead of guessing grep terms for where something is handled.",
	"search":  "Literal matches grouped by enclosing function with path:line. Use instead of grep for strings, environment variables or URLs.",
	"flow":    "Cross-service API paths with callers and downstream handlers. Use instead of repeated grep searches to trace an endpoint.",
	"config":  "Environment key definitions, reads and defaults with source locations. Use instead of grep to trace an environment setting.",
}
