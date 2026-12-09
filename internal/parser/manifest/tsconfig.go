package manifest

import (
	"encoding/json"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"strings"
)

// NodeTSConfig is local to the manifest contract, avoiding a kit schema release.
const NodeTSConfig graph.NodeType = "TSConfig"

// JSONC permits comments and trailing commas. Preserve string contents so URL
// and wildcard path aliases are not mistaken for comment delimiters.
func configJSON(content []byte) []byte {
	out := append([]byte(nil), content...)
	quoted, escape := false, false
	for i := 0; i < len(out); i++ {
		if quoted {
			if escape {
				escape = false
			} else if out[i] == '\\' {
				escape = true
			} else if out[i] == '"' {
				quoted = false
			}
			continue
		}
		if out[i] == '"' {
			quoted = true
			continue
		}
		if i+1 < len(out) && out[i] == '/' && out[i+1] == '/' {
			for i < len(out) && out[i] != '\n' {
				out[i] = ' '
				i++
			}
			i--
			continue
		}
		if i+1 < len(out) && out[i] == '/' && out[i+1] == '*' {
			out[i] = ' '
			i++
			out[i] = ' '
			for i+1 < len(out) && (out[i] != '*' || out[i+1] != '/') {
				out[i] = ' '
				i++
			}
			if i+1 < len(out) {
				out[i] = ' '
				i++
				out[i] = ' '
			}
		}
	}
	quoted = false
	escape = false
	for i := 0; i < len(out); i++ {
		if quoted {
			if escape {
				escape = false
			} else if out[i] == '\\' {
				escape = true
			} else if out[i] == '"' {
				quoted = false
			}
			continue
		}
		if out[i] == '"' {
			quoted = true
			continue
		}
		if out[i] == ',' {
			j := i + 1
			for j < len(out) && strings.ContainsRune(" \r\n\t", rune(out[j])) {
				j++
			}
			if j < len(out) && (out[j] == '}' || out[j] == ']') {
				out[i] = ' '
			}
		}
	}
	return out
}
func parseTSConfig(file string, content []byte) (*parser.ParseResult, error) {
	var cfg struct {
		CompilerOptions struct {
			BaseURL string              `json:"baseUrl"`
			Paths   map[string][]string `json:"paths"`
		} `json:"compilerOptions"`
	}
	if err := json.Unmarshal(configJSON(content), &cfg); err != nil {
		return nil, err
	}
	paths, err := json.Marshal(cfg.CompilerOptions.Paths)
	if err != nil {
		return nil, err
	}
	id := graph.NewNodeID(string(NodeTSConfig), file, file)
	return &parser.ParseResult{FilePath: file, Language: parser.LangManifest, CallSites: []parser.CallSite{{Kind: parser.CatalogBinding, Name: parser.TSConfigCatalog, CallerID: id}}, Nodes: []*graph.Node{{ID: id, Type: NodeTSConfig, Name: file, FilePath: file, Language: "manifest", Properties: map[string]string{"base_url": cfg.CompilerOptions.BaseURL, "paths": string(paths)}}}}, nil
}
