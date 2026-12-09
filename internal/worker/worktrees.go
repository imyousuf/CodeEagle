package worker

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"maps"
)

func withWorktrees(ctx context.Context, p Project) Project {
	p.Includes = maps.Clone(p.Includes)
	p.worktrees = map[string]string{}
	for _, repo := range p.Repos {
		roots, err := gitutil.WorktreeRoots(ctx, repo)
		if err != nil {
			continue
		} // Non-git corpora retain their configured roots.
		for _, root := range roots {
			p.worktrees[root] = repo
			if includes := p.Includes[repo]; len(includes) > 0 {
				if p.Includes == nil {
					p.Includes = map[string][]string{}
				}
				p.Includes[root] = includes
			}
		}
	}
	return p
}

// ChangeRunner queues file events directly in the owner's coalescing code
// lane. Returning means the durable intent was accepted, not that sync ended.
type ChangeRunner interface {
	Change(context.Context, Project, string, string) error
}

func (p Project) viewRoot(path string) string {
	best := ""
	for _, root := range p.Repos {
		if under(path, root) && len(root) > len(best) {
			best = root
		}
	}
	for root := range p.worktrees {
		if under(path, root) && len(root) > len(best) {
			best = root
		}
	}
	return best
}
