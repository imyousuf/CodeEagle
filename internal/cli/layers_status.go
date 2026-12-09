package cli

import (
	"context"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"io"
)

func printLayerMigrationStatus(ctx context.Context, cfg *config.Config, out io.Writer) error {
	s, _, err := commandStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	pending, err := s.PendingLayerMigrations(ctx)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		fmt.Fprintln(out, "  Pending layer migration:")
		for _, p := range pending {
			if p.RepositoryID != "" {
				fmt.Fprintf(out, "    %s: repository %s (rebuild on next read)\n", p.Scope, p.RepositoryID)
			} else {
				fmt.Fprintf(out, "    %s: unresolved legacy path %s\n", p.Scope, p.PathHint)
			}
		}
	}
	manifests := layers.NewStore(s.LayerStorage())
	for _, root := range repoPaths(cfg) {
		id, err := gitutil.ResolveIdentity(root)
		if err != nil {
			continue
		}
		state, err := manifests.MainState(ctx, id.RepositoryID)
		if err != nil {
			return err
		}
		if state.PrefixChanged {
			fmt.Fprintf(out, "  Repository %s rebuilt for graph-path prefix %q -> %q\n", id.RepositoryID, state.PreviousPrefix, state.PathPrefix)
		}
	}
	return nil
}
