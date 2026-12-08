package cli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/queue"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/llm"
	"github.com/spf13/cobra"
)

func defaultModelScope(paths []string, scope string) bool {
	current, reads := gitutil.BuildReadBranches(paths)
	return scope == current && current != "HEAD" && !strings.HasPrefix(current, "@") && (current == "default" || len(reads) == 1)
}

func summaryGroups(ctx context.Context, store graph.Store, paths []string, only string) (map[string][]*graph.Node, error) {
	nodes, err := store.QueryNodes(ctx, graph.NodeFilter{})
	if err != nil {
		return nil, err
	}
	var source []*graph.Node
	for _, n := range nodes {
		if n.Properties["generated"] == "true" || (n.FilePath == "" && n.Package == "") {
			continue
		}
		if only != "" && n.Package != only && !strings.HasPrefix(filepath.ToSlash(n.FilePath), strings.TrimSuffix(only, "/")+"/") {
			continue
		}
		source = append(source, n)
	}
	if only != "" {
		if len(source) == 0 {
			return nil, fmt.Errorf("package %q has no indexed nodes", only)
		}
		return map[string][]*graph.Node{only: source}, nil
	}
	return indexer.GroupNodesByTopDir(source, paths), nil
}

func enqueueModelJob(qs *queue.Store, kind queue.JobType, scope, pkg, model string, nodes []*graph.Node, force bool) error {
	key := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x001\x00%s", kind, scope, pkg, model, indexer.SummaryDigest(nodes))
	if force {
		key += fmt.Sprintf("\x00%d", time.Now().UnixNano())
	}
	return qs.EnqueueBatch([]*queue.Job{{Type: kind, Scope: scope, Package: pkg,
		ContentHash: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(key))), Priority: 50, MaxRetries: 3}})
}

func modelKey(cfg *config.Config) string { return cfg.Agents.LLMProvider + "\x00" + cfg.Agents.Model }

// queueModelWork only persists intent. It never constructs an LLM client.
func queueModelWork(ctx context.Context, cfg *config.Config, store *embedded.BranchStore, paths []string) error {
	if (!cfg.Agents.AutoSummarize && !cfg.Agents.AutoLink) || !defaultModelScope(paths, store.WriteBranch()) {
		return nil
	}
	groups, err := summaryGroups(ctx, store, paths, "")
	if err != nil {
		return err
	}
	qs, err := queue.Open(filepath.Join(cfg.ConfigDir, "queue.db"))
	if err != nil {
		return err
	}
	defer qs.Close()
	var all []*graph.Node
	names := make([]string, 0, len(groups))
	for name := range groups {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		nodes := groups[name]
		all = append(all, nodes...)
		if cfg.Agents.AutoSummarize {
			if err := enqueueModelJob(qs, queue.JobServiceSummary, store.WriteBranch(), name, modelKey(cfg), nodes, false); err != nil {
				return err
			}
		}
	}
	if cfg.Agents.AutoLink {
		return enqueueModelJob(qs, queue.JobLLMLink, store.WriteBranch(), "", modelKey(cfg), all, false)
	}
	return nil
}

func openModelStore(cfg *config.Config) (*embedded.BranchStore, error) {
	paths := repoPaths(cfg)
	scope := gitutil.DetectBranch(paths)
	if !defaultModelScope(paths, scope) {
		return nil, fmt.Errorf("model enrichment requires the default branch checkout")
	}
	s, _, err := openBranchStore(cfg)
	return s, err
}

// drainModelJobs processes only the requested scope/type/package. Other jobs
// remain pending; errors are persisted and returned to the on-demand caller.
func drainModelJobs(ctx context.Context, qs *queue.Store, kind queue.JobType, scope, only string, handle func(*queue.Job) error) error {
	if err := qs.RecoverStalled(); err != nil {
		return err
	}
	for {
		jobs, err := qs.DequeueMatching(1, []queue.JobType{kind}, func(j *queue.Job) bool { return j.Scope == scope && (only == "" || j.Package == only) })
		if err != nil {
			return err
		}
		if len(jobs) == 0 {
			return nil
		}
		job := jobs[0]
		if err := handle(job); err != nil {
			_ = qs.Fail(job.ID, err.Error())
			_ = qs.Requeue(job.ID)
			return err
		}
		if err := qs.Complete(job.ID, nil); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

func newSummarizeCmd() *cobra.Command {
	var only string
	var force bool
	cmd := &cobra.Command{Use: "summarize", Short: "Refresh service summaries on demand on the default branch", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			store, err := openModelStore(cfg)
			if err != nil {
				return err
			}
			defer store.Close()
			paths := repoPaths(cfg)
			groups, err := summaryGroups(ctx(cmd), store, paths, only)
			if err != nil {
				return err
			}
			qs, err := queue.Open(filepath.Join(cfg.ConfigDir, "queue.db"))
			if err != nil {
				return err
			}
			defer qs.Close()
			for name, nodes := range groups {
				if err := enqueueModelJob(qs, queue.JobServiceSummary, store.WriteBranch(), name, modelKey(cfg), nodes, force); err != nil {
					return err
				}
			}
			var client llm.Client
			defer func() {
				if client != nil {
					_ = client.Close()
				}
			}()
			processed := make(map[string]bool)
			return drainModelJobs(ctx(cmd), qs, queue.JobServiceSummary, store.WriteBranch(), only, func(job *queue.Job) error {
				if processed[job.Package] {
					return nil
				}
				nodes := groups[job.Package]
				if len(nodes) == 0 {
					return nil
				} // package removed since it was queued
				if client == nil {
					var err error
					client, err = createLLMClient(cfg)
					if err != nil {
						return err
					}
				}
				log := func(f string, a ...any) { fmt.Fprintf(cmd.OutOrStdout(), f+"\n", a...) }
				if err := indexer.NewSummarizer(client, store, log, verbose).RefreshService(ctx(cmd), job.Package, nodes, force); err != nil {
					return err
				}
				processed[job.Package] = true
				return nil
			})
		}}
	cmd.Flags().StringVar(&only, "package", "", "limit to a package path or service directory")
	cmd.Flags().BoolVar(&force, "force", false, "refresh even when inputs and model are unchanged")
	return cmd
}

func newEnrichmentRunCmd() *cobra.Command {
	return &cobra.Command{Use: "run", Short: "Process queued document and image enrichment on the default branch", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			store, err := openModelStore(cfg)
			if err != nil {
				return err
			}
			defer store.Close()
			provider, err := docs.DetectProvider(cfg)
			if err != nil {
				return err
			}
			if provider == nil {
				return fmt.Errorf("no docs provider available; enrichment remains queued")
			}
			cache, err := docs.OpenCache(filepath.Join(cfg.ConfigDir, "docs.db"))
			if err != nil {
				return err
			}
			defer cache.Close()
			log := func(f string, a ...any) { fmt.Fprintf(cmd.OutOrStdout(), f+"\n", a...) }
			warn := func(f string, a ...any) { fmt.Fprintf(cmd.ErrOrStderr(), f+"\n", a...) }
			return runQueueEnrichment(ctx(cmd), cfg, store, provider, cache, log, warn, true)
		}}
}
