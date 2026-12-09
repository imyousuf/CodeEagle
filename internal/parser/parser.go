package parser

import (
	"context"

	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Language represents a supported programming language.
type Language string

const (
	LangGo         Language = "go"
	LangPython     Language = "python"
	LangTypeScript Language = "typescript"
	LangJavaScript Language = "javascript"
	LangJava       Language = "java"
	LangHTML       Language = "html"
	LangMarkdown   Language = "markdown"
	LangMakefile   Language = "makefile"
	LangShell      Language = "shell"
	LangTerraform  Language = "terraform"
	LangYAML       Language = "yaml"
	LangManifest   Language = "manifest"
	LangRust       Language = "rust"
	LangCSharp     Language = "csharp"
	LangRuby       Language = "ruby"
)

// FileExtensions maps each language to its recognized file extensions.
var FileExtensions = map[Language][]string{
	LangGo:         {".go"},
	LangPython:     {".py", ".pyi"},
	LangTypeScript: {".ts", ".tsx"},
	LangJavaScript: {".js", ".jsx", ".mjs", ".cjs"},
	LangJava:       {".java"},
	LangHTML:       {".html", ".htm", ".jinja2", ".j2", ".tmpl", ".gohtml", ".vue", ".svelte"},
	LangMarkdown:   {".md", ".mdx"},
	LangMakefile:   {".mk"},
	LangShell:      {".sh", ".bash"},
	LangTerraform:  {".tf", ".tfvars"},
	LangYAML:       {".yml", ".yaml"},
	LangManifest:   {".toml"},
	LangRust:       {".rs"},
	LangCSharp:     {".cs"},
	LangRuby:       {".rb", ".rake"},
}

// ParseResult holds the extracted nodes and edges from parsing a file.
type ParseResult struct {
	CallSites []CallSite
	Nodes     []*graph.Node
	Edges     []*graph.Edge
	FilePath  string
	Language  Language
}

// CallSite preserves syntactic evidence without requiring cross-package type
// checking. Positions point at the callee identifier, using one-based bytes.
type CallSite struct {
	Kind       string // optional: jsx, import_binding, export_binding
	CallerID   string
	Name       string
	Qual       string
	QualKind   string // bare|import|recv_field|local|param|assert|anon_iface|unknown
	ImportPath string
	RecvType   string
	Line, Col  int
	IsCall     bool
}

// Catalog bindings expose small resolution identities through the reference
// index. Readers need not decode every graph node of a type to find modules,
// service roots or tsconfig files. They are metadata, never code references.
const (
	ModuleCatalog   = "__codeeagle_modules_v1__"
	ServiceCatalog  = "__codeeagle_python_services_v1__"
	TSConfigCatalog = "__codeeagle_tsconfigs_v1__"
	CatalogBinding  = "resolution_catalog"
)

// ClassifiedVersion changes only when that language's parser evidence changes.
// Keeping these identities separate lets a Go upgrade reuse Python/TS blobs.
func ClassifiedVersion(lang Language) string {
	version := classifiedVersions[lang]
	if version == "" {
		version = "1"
	}
	return string(lang) + "/classified-v" + version
}

var classifiedVersions = map[Language]string{
	LangGo: "2", LangPython: "4", LangTypeScript: "3", LangJavaScript: "1", LangJava: "1", LangHTML: "1", LangMarkdown: "1", LangMakefile: "1", LangShell: "1", LangTerraform: "1", LangYAML: "1", LangManifest: "3", LangRust: "1", LangCSharp: "1", LangRuby: "1",
}

// ClassifiedVersions returns an owned snapshot for manifest freshness checks.
func ClassifiedVersions() map[Language]string {
	out := make(map[Language]string, len(classifiedVersions))
	for lang := range classifiedVersions {
		out[lang] = ClassifiedVersion(lang)
	}
	return out
}

// Parser defines the interface for language-specific source code parsers.
type Parser interface {
	// Language returns which language this parser handles.
	Language() Language

	// Extensions returns the file extensions this parser can handle.
	Extensions() []string

	// ParseFile parses the given file content and returns extracted nodes and edges.
	ParseFile(filePath string, content []byte) (*ParseResult, error)
}

// FilenameParser extends Parser for languages where files are identified by
// exact filenames rather than extensions (e.g., "Makefile", "Dockerfile").
type FilenameParser interface {
	Parser
	// Filenames returns the exact filenames this parser can handle.
	Filenames() []string
}

// FileSkipper is an optional interface that parsers can implement to indicate
// that a file should be skipped without reading its content. This is used by
// the indexer to avoid expensive os.ReadFile calls for files that the parser
// would immediately skip (e.g., unknown binary formats in the generic parser).
type FileSkipper interface {
	// ShouldSkipFile returns true if the file should be skipped without reading.
	ShouldSkipFile(filePath string) bool
}

// ContentHashParser is an optional interface that parsers can implement to
// accept a pre-computed content hash, avoiding redundant SHA-256 computation.
// This is used by the indexer when content has already been read and hashed
// (e.g., during sync with duplicate detection).
type ContentHashParser interface {
	// ParseFileWithHash parses the file content using a pre-computed content hash.
	ParseFileWithHash(ctx context.Context, filePath string, content []byte, contentHash string) (*ParseResult, error)
}
