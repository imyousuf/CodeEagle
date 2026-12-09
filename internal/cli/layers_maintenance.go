package cli

import (
	"context"
	"errors"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"time"
)

type layerMaintenance struct {
	last                         time.Time
	parseCursor, embeddingCursor []byte
}

// Background-only: at most once per minute and 32 cache entries per store.
// Serialize against code preparation, not just publication, so uncommitted
// artifacts cannot be collected between parsing and manifest replacement.
func (o *daemonOwner) maintainLayers(ctx context.Context, cfg *config.Config) error {
	o.write.Lock()
	defer o.write.Unlock()
	if time.Since(o.maintenance.last) < time.Minute {
		return nil
	}
	o.maintenance.last = time.Now()
	work, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	err := func() error {
		if _, err := o.graph.CleanupRetiredLayers(work, 256); err != nil {
			return err
		}
		live := map[string]bool{}
		probed := map[string]bool{}
		for _, root := range repoPaths(cfg) {
			id, err := gitutil.ResolveIdentityContext(work, root)
			if err != nil {
				if work.Err() != nil {
					return work.Err()
				}
				continue
			}
			scopes, err := gitutil.LiveWorktreeScopesContext(work, root)
			if err != nil {
				return err
			}
			probed[id.RepositoryID] = true
			for scope := range scopes {
				live[scope+"\x00"+id.RepositoryID] = true
			}
		}
		store := layers.NewStore(o.graph.LayerStorage())
		states, err := store.Repositories(work)
		if err != nil {
			return err
		}
		// Another configuration can share this database. Do not expire a
		// repository whose worktrees this job did not probe.
		for _, state := range states {
			if !probed[state.RepositoryID] {
				live[state.Scope+"\x00"+state.RepositoryID] = true
			}
		}
		if _, err := store.Expire(work, time.Now(), live, 8); err != nil {
			return err
		}
		next, _, err := store.SweepParseCache(work, o.maintenance.parseCursor, 32)
		if err != nil {
			return err
		}
		o.maintenance.parseCursor = next
		if o.vectors != nil {
			next, _, err = o.vectors.SweepEmbeddingCache(work, o.maintenance.embeddingCursor, 32)
			if err != nil {
				return err
			}
			o.maintenance.embeddingCursor = next
		}
		return nil
	}()
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return nil
	}
	return err
}
