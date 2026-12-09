package cli

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/indexer"
)

type layerIdentityRootsKey struct{}

func splitLayerRoots(paths []string) (git, plain []string) {
	for _, p := range paths {
		if indexer.IsGitRepo(p) {
			git = append(git, p)
		} else {
			plain = append(plain, p)
		}
	}
	return
}
func mixedLayerRoots(paths []string) bool {
	git, plain := splitLayerRoots(paths)
	return len(git) > 0 && len(plain) > 0
}
func configForRoots(cfg *config.Config, paths []string) *config.Config {
	copy := *cfg
	copy.Repositories = nil
	for _, r := range cfg.Repositories {
		for _, p := range paths {
			if r.Path == p {
				copy.Repositories = append(copy.Repositories, r)
			}
		}
	}
	return &copy
}

// Non-git files keep their mtime pipeline and the default scope. A mixed
// request publishes the two corpora sequentially, as independent repositories.
func syncMixedRoots(ctx context.Context, cfg *config.Config, paths []string, full, verbose bool, log, warn func(string, ...any), opts ...SyncOption) error {
	ctx = context.WithValue(ctx, layerIdentityRootsKey{}, append([]string(nil), paths...))
	git, plain := splitLayerRoots(paths)
	if err := RunSync(context.WithValue(ctx, layerBranchKey{}, "default"), configForRoots(cfg, plain), plain, full, verbose, log, warn, opts...); err != nil {
		return err
	}
	return RunSync(ctx, configForRoots(cfg, git), git, full, verbose, log, warn, opts...)
}
