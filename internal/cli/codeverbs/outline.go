package codeverbs

import (
	"context"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func init() {
	register("outline", "List every indexed symbol in a file or directory with its source range", handler("outline", outline))
}
func outline(_ context.Context, _ graph.Store, nodes []*graph.Node, r Request, path string) (Entry, error) {
	var found []*graph.Node
	for _, n := range nodes {
		if symbol(n) && under(n.FilePath, path) {
			found = append(found, n)
		}
	}
	e := Entry{Target: path, Files: nodeFiles(found), Total: len(found), Omitted: max(0, len(found)-r.Limit)}
	e.Truncated = e.Omitted > 0
	for _, n := range found[:min(len(found), r.Limit)] {
		e.Definitions = append(e.Definitions, Definition{Node: n})
	}
	return e, nil
}
