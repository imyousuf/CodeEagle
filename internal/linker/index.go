package linker

import (
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// FileIndexEntry is persisted parser evidence used by both materialisation and
// read-time resolution. Its shape is independent of the storage backend.
type FileIndexEntry struct {
	Name                                 string
	FilePath                             string
	NodeID                               string
	Kind                                 string
	Line, Col                            int
	Qual, QualKind, ImportPath, RecvType string
}

type changeStore interface {
	graph.Store
	DefinedSymbols(context.Context, string) ([]FileIndexEntry, error)
	ReferencesTo(context.Context, string) ([]FileIndexEntry, error)
	ReplaceFile(context.Context, string, []*graph.Node, []*graph.Edge) error
}
