package cli

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon/summaries"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func layerSyncEnabled(paths []string) bool {
	if len(paths) == 0 {
		return false
	}
	for _, path := range paths {
		if !indexer.IsGitRepo(path) {
			return false
		}
	}
	return true
}

// Capture summary facts before the atomic publication without forwarding
// per-file mutations. The existing summary policy receives the same before/
// after evidence, while the store publishes nodes and links in one batch.
type layerCaptureStore struct{ graph.Store }

func (layerCaptureStore) ReplaceFile(context.Context, string, []*graph.Node, []*graph.Edge) error {
	return nil
}
func (layerCaptureStore) DeleteByFile(context.Context, string) error { return nil }

func configureLayerSync(ctx context.Context, cfg *config.Config, s *embedded.BranchStore, capture *summaries.Changes, c *indexer.IndexerConfig) error {
	hash, err := parsecache.HashConfig(struct {
		Docs        any
		Transcripts bool
	}{cfg.Docs, cfg.Transcripts.Enabled})
	if err != nil {
		return err
	}
	c.LayerStore = s
	if roots, ok := ctx.Value(layerIdentityRootsKey{}).([]string); ok {
		c.RepoRoots = roots
	}
	c.LayerBranch = selectedLayerBranch(ctx)
	c.LayerConfigHash = hash
	c.BeforeMainPublish = func(ctx context.Context, batch embedded.MainBatch) error {
		for _, file := range batch.Files {
			if err := capture.ReplaceFile(ctx, file.Path, file.Nodes, file.Edges); err != nil {
				return err
			}
		}
		return nil
	}
	return nil
}
