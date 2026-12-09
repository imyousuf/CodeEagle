package parsecache

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

// HashConfig canonically fingerprints a JSON-serializable parser configuration.
// Map keys are ordered by encoding/json; changes to any config input miss.
func HashConfig(config any) (string, error) {
	data, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

type BlobReader interface {
	Read(context.Context, string) ([]byte, error)
}

func (c *Cache) Parse(ctx context.Context, k Key, p parser.Parser, content []byte) (*Entry, bool, error) {
	return c.GetOrParse(ctx, k, func(ctx context.Context) (*Entry, error) { return parseEntry(ctx, k, p, content) })
}

// ParseBlob avoids both Git I/O and parsing on a cache hit. The committed blob
// is read by OID, so dirty checkout bytes can never enter a committed key.
func (c *Cache) ParseBlob(ctx context.Context, k Key, p parser.Parser, reader BlobReader) (*Entry, bool, error) {
	return c.GetOrParse(ctx, k, func(ctx context.Context) (*Entry, error) {
		if reader == nil {
			return nil, fmt.Errorf("parse cache miss requires a blob reader")
		}
		data, err := reader.Read(ctx, k.Blob)
		if err != nil {
			return nil, err
		}
		return parseEntry(ctx, k, p, data)
	})
}
func parseEntry(ctx context.Context, k Key, p parser.Parser, content []byte) (*Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p == nil {
		return nil, fmt.Errorf("parse cache miss requires a parser")
	}
	var result *parser.ParseResult
	var err error
	if hp, ok := p.(parser.ContentHashParser); ok {
		hash := fmt.Sprintf("%x", sha256.Sum256(content))
		result, err = hp.ParseFileWithHash(ctx, k.Path, content, hash)
	} else {
		result, err = p.ParseFile(k.Path, content)
	}
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("parser returned nil result")
	}
	entry := &Entry{FilePath: k.Path, Language: result.Language, Nodes: result.Nodes, Tokens: map[string][]string{}}
	entry.References = CallSiteBindings(k.Path, result.CallSites)
	ids := map[string]bool{}
	for _, n := range result.Nodes {
		if n == nil {
			return nil, fmt.Errorf("parser returned nil node")
		}
		ids[n.ID] = true
		add := func(dst *[]Binding, name, kind string) {
			if name = strings.TrimSpace(name); name != "" {
				*dst = append(*dst, Binding{Name: name, FilePath: n.FilePath, NodeID: n.ID, Kind: kind, Line: n.Line})
			}
		}
		for _, prop := range []string{"unresolved_calls", "implements", "bases", "extends"} {
			for _, name := range strings.Split(n.Properties[prop], ",") {
				add(&entry.References, name, prop)
			}
		}
		if n.Type == graph.NodeDependency {
			add(&entry.References, n.Name, n.Properties["kind"])
			if n.Properties["kind"] == "api_call" {
				add(&entry.References, n.Properties["path"], "api_call_path")
			}
		}
		switch n.Type {
		case graph.NodeFunction, graph.NodeTestFunction, graph.NodeMethod, graph.NodeClass, graph.NodeStruct, graph.NodeInterface, graph.NodeEnum, graph.NodeType_, graph.NodeConstant, graph.NodeVariable, graph.NodeAPIEndpoint, graph.NodeDBModel:
			add(&entry.Symbols, n.Name, string(n.Type))
			if n.QualifiedName != n.Name {
				add(&entry.Symbols, n.QualifiedName, string(n.Type))
			}
			if n.Type == graph.NodeAPIEndpoint {
				add(&entry.Symbols, n.Properties["path"], "endpoint_path")
			}
		}
		seen := map[string]bool{}
		for _, token := range kitsearch.Tokenize(strings.Join([]string{n.Name, n.QualifiedName, n.Signature, n.DocComment, n.Properties["text"]}, " ")) {
			seen[token] = true
		}
		for token := range seen {
			entry.Tokens[n.ID] = append(entry.Tokens[n.ID], token)
		}
		sort.Strings(entry.Tokens[n.ID])
	}
	for _, e := range result.Edges {
		if e == nil {
			return nil, fmt.Errorf("parser returned nil edge")
		}
		if ids[e.SourceID] && ids[e.TargetID] {
			entry.Edges = append(entry.Edges, e)
		}
	}
	return entry, nil
}

// CallSiteBindings keeps positional evidence separate from graph node output.
// Both cached layers and direct non-git indexing use this conversion.
func CallSiteBindings(path string, sites []parser.CallSite) []Binding {
	if len(sites) == 0 {
		return nil
	}
	out := make([]Binding, 0, len(sites))
	aliases := map[string]bool{}
	for _, site := range sites {
		if site.Kind == "import_binding" && site.Name != "*" && site.Name != site.Qual {
			aliases[site.Qual+"\x00"+site.ImportPath+"\x00"+site.Name] = true
		}
	}
	for _, site := range sites {
		kind := "reference"
		if site.IsCall {
			kind = "call"
		}
		if site.Kind != "" {
			kind = site.Kind
		}
		out = append(out, Binding{Name: site.Name, FilePath: path, NodeID: site.CallerID, Kind: kind, Line: site.Line, Col: site.Col, Qual: site.Qual, QualKind: site.QualKind, ImportPath: site.ImportPath, RecvType: site.RecvType})
		// Index the written alias as well as the export name. This preserves
		// name-only evidence for unresolved/default imports without creating
		// duplicate graph sites (the resolver unions positions per target).
		if (kind == "call" || kind == "jsx") && site.QualKind == "import" && site.RecvType == "" && aliases[site.Qual+"\x00"+site.ImportPath+"\x00"+site.Name] {
			alias := out[len(out)-1]
			alias.Name = site.Qual
			out = append(out, alias)
		}
	}
	return out
}
