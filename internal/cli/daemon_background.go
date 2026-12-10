package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/internal/queue"
	"github.com/imyousuf/CodeEagle/internal/vectorstore"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/llm"
	"path/filepath"
	"sync"
	"time"
)

// All daemon vector mutations run on this lane. Export pauses the lane while
// copying vec.db and HNSW; graph publication and graph readers keep running.
var backgroundVectorLane sync.RWMutex

func (o *daemonOwner) runBackground(ctx context.Context, job daemon.JobState) (daemon.BackgroundResult, error) {
	return daemon.RunBackgroundCorpora(ctx, job, o.runBackgroundCorpus)
}

func (o *daemonOwner) runBackgroundCorpus(ctx context.Context, job daemon.JobState) (daemon.BackgroundResult, error) {
	backgroundVectorLane.RLock()
	defer backgroundVectorLane.RUnlock()
	var result daemon.BackgroundResult
	var work backgroundWork
	if err := json.Unmarshal(job.Background, &work); err != nil {
		return result, err
	}
	if work.RetirementOnly {
		o.write.Lock()
		_, err := o.graph.CleanupRetiredLayers(ctx, 256)
		o.write.Unlock()
		if err != nil {
			return result, err
		}
		pending, err := o.graph.HasPendingRetirements(ctx)
		if err != nil {
			return result, err
		}
		if pending {
			result.Continuation = job.Background
			result.RetryAt = time.Now().Add(300 * time.Millisecond)
		}
		return result, nil
	}
	cfg, err := o.viewConfig(daemon.Request{ViewRoot: work.Root})
	if err != nil {
		return result, err
	}
	if len(work.Roots) > 0 {
		cfg = configForRoots(cfg, work.Roots)
	}
	if work.Scope != "" {
		ctx = context.WithValue(ctx, layerBranchKey{}, work.Scope)
		// A worktree code job includes its dirty layer. An explicitly selected
		// different branch keeps its committed-only view.
		if id, e := gitutil.ResolveIdentity(work.Root); e == nil && id.CommittedScope() == work.Scope {
			ctx = context.WithValue(ctx, layerBranchKey{}, "")
		}
	}
	ctx = context.WithValue(ctx, daemonOwnerKey{}, o)
	if work.Meetings {
		if o.meetings == nil {
			return result, fmt.Errorf("meeting background handler unavailable")
		}
		return result, o.meetings(ctx, cfg)
	}
	if err := o.maintainLayers(ctx, cfg); err != nil {
		return result, err
	}
	store, branch, err := ownerSyncStore(ctx, cfg, repoPaths(cfg))
	if err != nil {
		return result, err
	}
	if o.vectors != nil {
		if _, e := o.vectors.BackfillMetadata(ctx, 256); e != nil {
			return result, e
		}
		active, e := store.HasLayers(ctx)
		if e != nil {
			return result, e
		}
		if active {
			result.PendingIDs, e = o.vectors.FillViewCache(ctx, store, cfg.Vector.BackfillLimit)
			if e != nil {
				return result, e
			}
			if len(result.PendingIDs) > 0 {
				result.Continuation = job.Background
				result.RetryAt = time.Now().Add(300 * time.Millisecond)
			}
		}
	}
	if !defaultModelScope(repoPaths(cfg), branch) {
		return result, nil
	}
	store = store.PhysicalView(branch, []string{branch, embedded.MeetingScope, embedded.RelationScope})
	if work.SummariesOnly {
		continued, e := o.summaryContinuation(ctx, cfg, store, work)
		continued.PendingIDs = job.PendingIDs
		return continued, e
	}
	log := func(string, ...any) {}
	if err := queueModelWork(ctx, cfg, store, repoPaths(cfg), work.Paths); err != nil {
		return result, err
	}
	if err := drainGlobalLinks(ctx, cfg, store, log, true); err != nil {
		return result, err
	}
	if o.vectors != nil {
		var pending []string
		pending, err = syncBackgroundVectors(ctx, o.vectors, cfg, vectorGraphView(store), work)
		result.PendingIDs = append(result.PendingIDs, pending...)
		if err != nil {
			return result, err
		}
	}
	provider, err := docs.DetectProvider(cfg)
	if err != nil {
		return result, err
	}
	var cache *docs.Cache
	if provider != nil {
		cache, err = docs.OpenCache(cfg.ConfigDir + "/docs.db")
		if err != nil {
			return result, err
		}
		defer cache.Close()
	}
	if err := runQueueEnrichment(ctx, cfg, store, provider, cache, log, log, true); err != nil {
		return result, err
	}
	if err := drainBackgroundModels(ctx, cfg, store); err != nil {
		return result, err
	}
	if o.vectors != nil {
		autoRelations(ctx, cfg, store, repoPaths(cfg), o.vectors, log, log)
	} else {
		autoRelations(ctx, cfg, store, repoPaths(cfg), nil, log, log)
	}
	summaryResult, e := o.summaryContinuation(ctx, cfg, store, work)
	if e != nil {
		return result, e
	}
	result.RetryAt = summaryResult.RetryAt
	result.Continuation = summaryResult.Continuation
	if len(result.PendingIDs) > 0 {
		result.RetryAt = time.Now().Add(300 * time.Millisecond)
		work.Full = false
		work.SummariesOnly = false
		result.Continuation, _ = json.Marshal(work)
	}
	return result, ctx.Err()
}

func (o *daemonOwner) summaryContinuation(ctx context.Context, cfg *config.Config, s *embedded.BranchStore, work backgroundWork) (daemon.BackgroundResult, error) {
	if !cfg.Agents.AutoSummarize {
		return daemon.BackgroundResult{}, nil
	}
	due, err := refreshPackageSummaries(ctx, cfg, s, "")
	if err != nil {
		return daemon.BackgroundResult{}, err
	}
	result := daemon.BackgroundResult{RetryAt: due}
	if !due.IsZero() {
		work.SummariesOnly = true
		result.Continuation, _ = json.Marshal(work)
	}
	return result, nil
}

// syncBackgroundVectors never discovers work by scanning the graph on a save.
// Full jobs rebuild/backfill and remove stale vectors; ordinary jobs check only
// their accumulated paths. Search already filters vectors of deleted nodes.
func syncBackgroundVectors(ctx context.Context, vs *vectorstore.VectorStore, cfg *config.Config, store graph.Store, work backgroundWork) ([]string, error) {
	// A changed provider, model or embeddable text cannot be mixed with the
	// existing vectors, so it rebuilds as a full job does, as sync always has.
	if work.Full || vs.NeedsReindex() {
		if err := vs.Rebuild(ctx); err != nil {
			return nil, err
		}
		return nil, vs.Save()
	}
	var changed []*graph.Node
	paths := map[string]bool{}
	ids := map[string]bool{}
	for _, path := range work.Paths {
		if path == "" || paths[path] {
			continue
		}
		paths[path] = true
		nodes, err := store.QueryNodes(ctx, graph.NodeFilter{FilePath: path})
		if err != nil {
			return nil, err
		}
		for _, n := range nodes {
			if !ids[n.ID] {
				ids[n.ID] = true
				changed = append(changed, n)
			}
		}
	}
	remaining := cfg.Vector.BackfillLimit
	var pending []string
	for len(changed) > 0 {
		// A batch contains at most the remaining budget. Cache hits do not
		// consume that budget, so keep checking later batches when possible.
		n := len(changed)
		if remaining > 0 {
			n = min(n, remaining)
		}
		added, _, err := vs.ReconcileChanges(ctx, changed[:n], nil, 0)
		if err != nil {
			return nil, err
		}
		changed = changed[n:]
		if cfg.Vector.BackfillLimit > 0 {
			remaining -= added
			if remaining <= 0 {
				for _, node := range changed {
					if vectorstore.IsEmbeddable(node.Type) && vectorstore.EmbeddableText(node) != "" {
						pending = append(pending, node.ID)
					}
				}
				break
			}
		}
	}
	if vs.Dirty() {
		if err := vs.Save(); err != nil {
			return nil, err
		}
	}
	return pending, nil
}

func drainBackgroundModels(ctx context.Context, cfg *config.Config, store *embedded.BranchStore) error {
	qs, err := queue.Open(filepath.Join(cfg.ConfigDir, "queue.db"))
	if err != nil {
		return err
	}
	defer qs.Close()
	var client llm.Client
	defer func() {
		if client != nil {
			_ = client.Close()
		}
	}()
	getClient := func() error {
		if client != nil {
			return nil
		}
		var err error
		client, err = createLLMClient(cfg)
		return err
	}
	log := func(string, ...any) {}
	// Legacy service jobs are acknowledged; package refresh intent is persisted
	// independently and obeys the shared freshness/budget lane.
	if err := drainModelJobs(ctx, qs, queue.JobServiceSummary, store.WriteBranch(), "", func(*queue.Job) error { return nil }); err != nil {
		return err
	}
	return drainModelJobs(ctx, qs, queue.JobLLMLink, store.WriteBranch(), "", func(*queue.Job) error {
		if err := getClient(); err != nil {
			return err
		}
		return linker.NewLinker(store, client, log, false).RunAll(ctx)
	})
}
