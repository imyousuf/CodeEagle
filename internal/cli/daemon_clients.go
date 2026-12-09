package cli

import (
	"context"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func daemonReadStore(cfg *config.Config) graph.Store {
	paths := repoPaths(cfg)
	root := ""
	if len(paths) > 0 {
		root = paths[0]
	}
	return &daemon.ReadStore{
		Database: cfg.ResolveDBPath(dbPath), ViewRoot: root, Branch: branchName,
		NeedsPrepare: func(ctx context.Context, store graph.Store) (bool, error) {
			return needsLayerRead(ctx, store.(*embedded.BranchStore), cfg)
		},
		Prepare: func(ctx context.Context) error {
			ctx = context.WithValue(context.WithValue(ctx, directLeaseKey{}, true), captureKey{}, &backgroundCapture{})
			quiet := func(string, ...any) {}
			return RunSync(ctx, cfg, paths, false, false, quiet, quiet)
		},
		Open: func(context.Context) (graph.Store, error) {
			store, _, err := openRawReadStore(cfg)
			return store, err
		},
	}
}
