package search

import (
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type SymbolRequest struct {
	Method string `json:"method"`
	Name   string `json:"name"`
	Limit  int    `json:"limit,omitempty"`
}
type SymbolHit struct {
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	QualifiedName string         `json:"qualified_name,omitempty"`
	Type          graph.NodeType `json:"type"`
	FilePath      string         `json:"file_path,omitempty"`
	Line          int            `json:"line,omitempty"`
	TargetID      string         `json:"target_id,omitempty"`
	Kind          string         `json:"kind,omitempty"`
	Resolved      bool           `json:"resolved,omitempty"`
	// Text is an optional source excerpt; Lines lists its source line numbers.
	Text  string `json:"text,omitempty"`
	Lines []int  `json:"lines,omitempty"`
	// Via identifies the retrieval path.
	Via string `json:"via,omitempty"`
	// Confidence is the resolver label: static, typed, dispatch, or low
	// for ambiguous Python/TypeScript matches.
	Confidence string `json:"confidence,omitempty"`
}
type SymbolResult struct {
	View              string      `json:"view"`
	Generation        uint64      `json:"generation"`
	PendingEmbeddings int         `json:"pending_embeddings"`
	Results           []SymbolHit `json:"results"`
	Truncated         bool        `json:"truncated,omitempty"`
}
type SymbolSearcher interface {
	SymbolSearch(context.Context, SymbolRequest) (*SymbolResult, error)
}
