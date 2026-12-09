package cli

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/internal/queue"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/spf13/cobra"
)

func newLinkCmd() *cobra.Command {
	var useLLM bool
	cmd := &cobra.Command{Use: "link", Short: "Resolve graph relationships; opt into model calls with --llm", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			if !defaultModelScope(repoPaths(cfg), gitutil.DetectBranch(repoPaths(cfg))) {
				return fmt.Errorf("linking requires the default branch checkout")
			}
			store, _, err := openBranchStore(cfg)
			if err != nil {
				return err
			}
			defer store.Close()
			log := func(f string, a ...any) { fmt.Fprintf(cmd.OutOrStdout(), f+"\n", a...) }
			if !useLLM {
				return drainGlobalLinks(ctx(cmd), cfg, store, log, true)
			}
			nodes, err := store.QueryNodes(ctx(cmd), graph.NodeFilter{})
			if err != nil {
				return err
			}
			qs, err := queue.Open(filepath.Join(cfg.ConfigDir, "queue.db"))
			if err != nil {
				return err
			}
			defer qs.Close()
			if err := enqueueModelJob(qs, queue.JobLLMLink, store.WriteBranch(), "", modelKey(cfg), nodes, true); err != nil {
				return err
			}
			client, err := createLLMClient(cfg)
			if err != nil {
				return err
			}
			defer client.Close()
			done := false
			return drainModelJobs(ctx(cmd), qs, queue.JobLLMLink, store.WriteBranch(), "", func(*queue.Job) error {
				if done {
					return nil
				}
				if err := linker.NewLinker(store, client, log, verbose).RunAll(ctx(cmd)); err != nil {
					return err
				}
				done = true
				return nil
			})
		}}
	cmd.Flags().BoolVar(&useLLM, "llm", false, "run LLM-assisted linking on the default branch")
	return cmd
}

// drainGlobalLinks is shared by explicit maintenance and integration harnesses
// that need a settled graph before taking historical compatibility snapshots.
func drainGlobalLinks(ctx context.Context, cfg *config.Config, store *embedded.BranchStore, log func(string, ...any), force bool) error {
	qs, err := queue.Open(filepath.Join(cfg.ConfigDir, "queue.db"))
	if err != nil {
		return err
	}
	defer qs.Close()
	if force {
		if err := qs.QueueGlobalLink(store.WriteBranch()); err != nil {
			return err
		}
	}
	return drainModelJobs(ctx, qs, queue.JobGlobalLink, store.WriteBranch(), "", func(*queue.Job) error { return linker.NewLinker(store, nil, log, verbose).RunBackground(ctx) })
}
