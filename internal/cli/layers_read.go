package cli

import (
	"context"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/layers"
	"path/filepath"
	"strings"
)

type layerBranchKey struct{}

func selectedLayerBranch(ctx context.Context) string {
	if branch, ok := ctx.Value(layerBranchKey{}).(string); ok {
		return branch
	}
	if ctx.Value(daemonOwnerKey{}) != nil {
		return ""
	}
	return branchName
}

func needsLayerRead(ctx context.Context, s *embedded.BranchStore, cfg *config.Config) (bool, error) {
	needed, _, err := needsLayerReadState(ctx, s, cfg)
	return needed, err
}

func needsLayerReadState(ctx context.Context, s *embedded.BranchStore, cfg *config.Config) (needed bool, mainReady bool, err error) {
	paths := repoPaths(cfg)
	paths, _ = splitLayerRoots(paths)
	if !layerSyncEnabled(paths) {
		return false, false, nil
	}
	selected := selectedLayerBranch(ctx)
	if err := validateLayerBranch(selected); err != nil {
		return false, false, err
	}
	store := layers.NewStore(s.LayerStorage())
	mainReady = true
	for _, root := range paths {
		id, err := gitutil.ResolveIdentity(root)
		if err != nil {
			return false, false, err
		}
		main, err := store.MainState(ctx, id.RepositoryID)
		if err != nil {
			return false, false, err
		}
		prefix := ""
		if len(repoPaths(cfg)) > 1 {
			mainRoot, err := gitutil.MainWorktreeRoot(root)
			if err != nil {
				return false, false, err
			}
			prefix = filepath.Base(mainRoot)
		}
		if main.HeadCommit == "" || main.PathPrefix != prefix {
			return true, false, nil
		}
		scope := id.CommittedScope()
		if selected != "" {
			scope = selected
		}
		if scope != main.Scope {
			meta, err := store.RepositoryState(ctx, scope, id.RepositoryID)
			if err != nil {
				return false, false, err
			}
			if meta.Generation == 0 || meta.PathPrefix != prefix {
				needed = true
			}
		}
		if selected == "" {
			meta, err := store.RepositoryState(ctx, id.DirtyScope(), id.RepositoryID)
			if err != nil {
				return false, false, err
			}
			if meta.Generation == 0 || meta.PathPrefix != prefix || meta.ParentScope != scope {
				needed = true
			}
		}
	}
	return needed, mainReady, nil
}
func validateLayerBranch(branch string) error {
	if strings.HasPrefix(branch, "@") || strings.HasPrefix(branch, "-") || strings.ContainsAny(branch, ":\x00") {
		return fmt.Errorf("branch %q uses reserved scope syntax", branch)
	}
	return nil
}
func layerReadScopes(ctx context.Context, paths []string) (string, []string, error) {
	branch := selectedLayerBranch(ctx)
	if err := validateLayerBranch(branch); err != nil {
		return "", nil, err
	}
	if branch == "" {
		b, reads, err := gitutil.ResolveReadBranches(paths)
		if mixedLayerRoots(paths) {
			reads = append(reads, "default")
		}
		return b, reads, err
	}
	def := gitutil.DetectDefaultBranch(paths)
	reads := []string{branch}
	if def != branch {
		reads = append(reads, def)
	}
	if mixedLayerRoots(paths) && branch != "default" {
		reads = append(reads, "default")
	}
	return branch, reads, nil
}
func layerReadView(ctx context.Context, s *embedded.BranchStore, paths []string) (*embedded.BranchStore, string, error) {
	branch, reads, err := layerReadScopes(ctx, paths)
	if err != nil {
		return nil, "", err
	}
	view := s.View(branch, append(reads, embedded.MeetingScope, embedded.RelationScope))
	if selectedLayerBranch(ctx) == "" {
		view, err = view.WithDirtyLayers(ctx, paths)
	}
	return view, branch, err
}
