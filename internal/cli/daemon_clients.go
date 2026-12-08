package cli

import (
	"context"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func daemonReadStore(cfg *config.Config) graph.Store {
	paths := repoPaths(cfg)
	root := ""
	if len(paths) > 0 {
		root = paths[0]
	}
	return &daemon.ReadStore{
		Database: cfg.ResolveDBPath(dbPath), ViewRoot: root,
		Open: func(context.Context) (graph.Store, error) {
			store, _, err := openRawReadStore(cfg)
			return store, err
		},
	}
}
