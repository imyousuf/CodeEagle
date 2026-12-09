package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/cli/codeverbs"
	"github.com/imyousuf/CodeEagle/internal/cli/timings"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/daemon/summaries"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/queue"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/internal/vectorstore"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
	"time"
)

type captureKey struct{}
type backgroundCapture struct{ result daemon.JobResult }
type backgroundWork = daemon.BackgroundWork
type lazyFlight struct {
	done chan struct{}
	err  error
}

// acquireLazyView builds missing sparse layers for a brand-new worktree or
// branch immediately without paying the scheduler's 300ms file-watch settle
// window. Concurrent readers for the same view share a single build.
func (o *daemonOwner) acquireLazyView(ctx context.Context, view string, cfg *config.Config, branch string) error {
	o.lazyMu.Lock()
	if f := o.lazyFlights[view]; f != nil {
		o.lazyMu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-f.done:
			return f.err
		}
	}
	if o.lazyFlights == nil {
		o.lazyFlights = map[string]*lazyFlight{}
	}
	f := &lazyFlight{done: make(chan struct{})}
	o.lazyFlights[view] = f
	o.lazyMu.Unlock()

	run := func() error {
		o.write.Lock()
		defer o.write.Unlock()
		syncCtx := context.WithoutCancel(ctx)
		syncCtx = context.WithValue(syncCtx, layerBranchKey{}, branch)
		needed, err := needsLayerRead(syncCtx, o.graph, cfg)
		if err != nil || !needed {
			return err
		}
		capture := &backgroundCapture{}
		syncCtx = context.WithValue(context.WithValue(syncCtx, daemonOwnerKey{}, o), captureKey{}, capture)
		syncCtx = context.WithValue(syncCtx, commandConfigKey{}, cfg)
		if o.index != nil {
			return o.index(syncCtx, cfg, nil)
		}
		log := func(string, ...any) {}
		return RunSync(syncCtx, cfg, repoPaths(cfg), false, false, log, log)
	}
	go func() {
		f.err = run()
		o.lazyMu.Lock()
		delete(o.lazyFlights, view)
		o.lazyMu.Unlock()
		close(f.done)
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.done:
		return f.err
	}
}

func isSymbolOperation(operation string) bool {
	return operation == "callers" || operation == "refs" || operation == "find_symbol" || operation == "impls"
}

func (o *daemonOwner) startScheduler(ctx context.Context) error {
	scheduler, err := daemon.NewScheduler(ctx, o.graph, func(ctx context.Context, r daemon.Request) (daemon.JobResult, error) {
		if r.Operation == "retirement" {
			payload, e := json.Marshal(backgroundWork{Scope: "@retirement", RetirementOnly: true})
			return daemon.JobResult{Background: payload}, e
		}
		ctx = context.WithValue(ctx, layerBranchKey{}, r.Branch)
		cfg, err := o.viewConfig(r)
		if err != nil {
			return daemon.JobResult{}, err
		}
		capture := &backgroundCapture{}
		if r.Operation == "meetings" {
			payload, e := json.Marshal(backgroundWork{Root: r.ViewRoot, Meetings: true})
			return daemon.JobResult{Background: payload}, e
		}
		ctx = context.WithValue(context.WithValue(ctx, daemonOwnerKey{}, o), captureKey{}, capture)
		ctx = context.WithValue(ctx, commandConfigKey{}, cfg)
		o.write.Lock()
		defer o.write.Unlock()
		if r.Operation == "command" {
			if r.Full {
				var command commandRequest
				if e := json.Unmarshal(r.Payload, &command); e != nil {
					return daemon.JobResult{}, e
				}
				if command.Flags == nil {
					command.Flags = map[string]string{}
				}
				command.Flags["full"] = "true"
				r.Payload, _ = json.Marshal(command)
			}
			capture.result.Output, err = serveCommand(ctx, cfg, r)
		} else if o.index != nil && !r.Full {
			err = o.index(ctx, cfg, r.Paths)
		} else {
			log := func(string, ...any) {}
			err = RunSync(ctx, cfg, repoPaths(cfg), r.Full, false, log, log)
		}
		return capture.result, err
	}, o.runBackground)
	if err != nil {
		return err
	}
	o.scheduler = scheduler
	if pending, err := o.graph.HasPendingRetirements(ctx); err != nil {
		return err
	} else if pending {
		_, err = scheduler.Submit(ctx, o.lock.Path+"#retirement", daemon.Request{Operation: "retirement"})
		return err
	}
	return nil
}

func (o *daemonOwner) handle(ctx context.Context, r daemon.Request) (daemon.Response, error) {
	var timer *timings.QueryRecorder
	if timings.Enabled(false) && isSymbolOperation(r.Operation) {
		timer = timings.NewSymbol()
		defer func() { fmt.Fprintf(os.Stderr, "symbols daemon %s %s\n", r.Operation, timer.Finish().Line()) }()
	}
	timer.Start("prepare")
	ctx = context.WithValue(ctx, layerBranchKey{}, r.Branch)
	if err := validateLayerBranch(r.Branch); err != nil {
		return daemon.Response{}, err
	}
	if r.Operation == "ping" {
		return o.handleOperation(ctx, r)
	}
	cfg, err := o.viewConfig(r)
	if err != nil {
		return daemon.Response{}, err
	}
	root := r.ViewRoot
	if root == "" && len(cfg.Repositories) > 0 {
		root = cfg.Repositories[0].Path
	}
	view := root
	if view == "" {
		view = o.lock.Path
	}
	view, err = filepath.Abs(view)
	if err != nil {
		return daemon.Response{}, err
	}
	if canonical, e := filepath.EvalSymlinks(view); e == nil {
		view = canonical
	}
	r.ViewRoot = root
	if r.Branch != "" {
		view += "#branch=" + r.Branch
	}
	write := r.Operation == "index" || r.Operation == "meetings"
	if r.Operation == "meetings" {
		view += "#meetings"
	}
	if r.Operation == "command" {
		var c commandRequest
		if err := json.Unmarshal(r.Payload, &c); err != nil {
			return daemon.Response{}, err
		}
		write = len(c.Path) > 0 && c.Path[0] == "sync"
		if write {
			r.Full = c.Flags["full"] == "true"
		}
	}
	var revision uint64
	// Explicit summary requests use the serialized model lane outside a read
	// transaction; stamp their reply with a fresh snapshot after publication.
	var manualSummary *daemon.Response
	if r.Operation == "summarize" {
		reply, e := o.handleOperation(ctx, r)
		if e != nil {
			return daemon.Response{}, e
		}
		manualSummary = &reply
	}
	if r.Fresh {
		if root == "" {
			return daemon.Response{}, errors.New("fresh requires a repository view")
		}
		// The incremental sync probes this view's working tree, including
		// dirty, untracked and deleted paths. A separate status probe would
		// duplicate that work and race the one whose paths are actually used.
	}
	timer.Start("acquire")
	lazy := false
	mainReady := false
	if !write && r.Operation != "wait" && r.Operation != "summarize" {
		lazy, mainReady, err = needsLayerReadState(ctx, o.graph, cfg)
		if err != nil {
			return daemon.Response{}, err
		}
	}
	if !write && !r.Fresh && lazy && mainReady {
		if err = o.acquireLazyView(ctx, view, cfg, r.Branch); err != nil {
			return daemon.Response{}, err
		}
	} else if write || r.Fresh || lazy {
		job := r
		job.Fresh = false
		if !write {
			job.Operation = "index"
			job.Payload = nil
		}
		revision, err = o.scheduler.Submit(ctx, view, job)
		if err != nil {
			return daemon.Response{}, err
		}
		if err = o.scheduler.Wait(ctx, view, revision); err != nil {
			return daemon.Response{}, err
		}
	} else if r.Operation == "wait" {
		revision = r.Revision
		if revision == 0 {
			return daemon.Response{}, errors.New("wait requires a job revision, not a graph generation")
		}
		if err = o.scheduler.Wait(ctx, view, revision); err != nil {
			return daemon.Response{}, err
		}
	}
	timer.Start("prepare")
	s, branch, err := layerReadView(ctx, o.graph, repoPaths(cfg))
	if err != nil {
		return daemon.Response{}, err
	}
	// Package stamping needs the committed read order, not dirty/auxiliary
	// scopes. Derive it from the acquired view without more Git subprocesses.
	reads := []string{}
	for _, scope := range s.ReadBranches() {
		if scope != embedded.MeetingScope && scope != embedded.RelationScope && !strings.HasPrefix(scope, "@w/") {
			reads = append(reads, scope)
		}
	}
	symbolVerb := isSymbolOperation(r.Operation)
	var response daemon.Response
	summaryHits := map[string]uint64{}
	summaryMethod := r.Operation
	if r.Operation == "command" {
		var command commandRequest
		if json.Unmarshal(r.Payload, &command) == nil && len(command.Path) > 0 {
			summaryMethod = command.Path[0]
		}
	}
	timer.Start("resolve")
	err = s.Snapshot(ctx, func(snapshot context.Context) error {
		snapshot, vectorReport := vectorstore.WithSearchReport(snapshot)
		if o.postings != nil {
			snapshot = kitsearch.WithCandidates(snapshot, o.postings.Candidates)
		}
		var e error
		if write || r.Operation == "wait" {
			response = daemon.Response{Version: daemon.Version}
		} else {
			if manualSummary != nil {
				response = *manualSummary
			} else {
				response, e = o.handlePreparedOperation(snapshot, r, cfg, s, branch)
			}
			if e != nil {
				return e
			}
		}
		timer.Start("render")
		response.View = view
		response.Branch = r.Branch
		for _, scope := range s.ReadBranches() {
			p, err := o.graph.View(scope, []string{scope}).Publishing(snapshot)
			if err != nil {
				return err
			}
			if p != nil {
				response.Publishing = true
			}
		}
		response.Revision = revision
		response.Generation, e = s.Generation(snapshot)
		if e != nil {
			return e
		}
		job, e := o.graph.Job(snapshot, view)
		if e != nil {
			return e
		}
		response.PendingEmbeddings = job.PendingEmbeddings
		if o.vectors != nil && !symbolVerb {
			pending, err := o.vectors.PendingIDsInView(snapshot, s)
			if err != nil {
				return err
			}
			layerMisses, exhausted := vectorReport.Counts()
			ids := map[string]bool{}
			for _, id := range job.PendingIDs {
				ids[id] = true
			}
			for _, id := range pending {
				ids[id] = true
			}
			response.PendingEmbeddings = max(response.PendingEmbeddings, len(ids), layerMisses)
			response.VectorSearchExhausted = exhausted
		}
		response.BackgroundFailures = job.BackgroundFailures
		response.BackgroundError = job.BackgroundError
		response.BackgroundRetryAt = job.BackgroundRetryAt
		response.FileErrors = job.FileErrors
		response.FileErrorCount = len(job.FileErrors)
		switch r.Operation {
		case "find_symbol", "refs", "callers", "impls":
			var symbols search.SymbolResult
			if e = json.Unmarshal(response.Payload, &symbols); e != nil {
				return e
			}
			symbols.View = response.View
			symbols.Generation = response.Generation
			symbols.PendingEmbeddings = response.PendingEmbeddings
			response.Payload, e = json.Marshal(symbols)
			if e != nil {
				return e
			}
		default:
			response.Payload, e = codeverbs.Stamp(r.Operation, response.Payload, response.View, response.Generation, response.PendingEmbeddings)
			if e != nil {
				return e
			}
		}
		if write && r.Operation == "command" {
			response.Payload = job.Output
		}
		response.CompletedRevision = job.Completed
		response.RequestedRevision = job.Requested
		if !write && !symbolVerb {
			main := branch
			if len(reads) > 0 {
				main = reads[len(reads)-1]
			}
			response.Payload, summaryHits = stampPackageResults(snapshot, s, response.Payload, summaryMethod, main, !defaultModelScope(repoPaths(cfg), branch))
		}
		if r.Operation == "status" {
			packages, e := s.QueryNodes(snapshot, graph.NodeFilter{Type: graph.NodePackage})
			if e != nil {
				return e
			}
			modules, e := s.QueryNodes(snapshot, graph.NodeFilter{Type: graph.NodeModule})
			if e != nil {
				return e
			}
			packages = append(packages, modules...)
			counts := summaries.Counts(packages, time.Now())
			response.StaleSummaries = counts.Stale
			response.SummaryStalenessP95Seconds = counts.StalenessAgeP95Seconds
		}
		return nil
	})
	if err == nil && cfg.Agents.AutoSummarize && o.summaryQueue != nil && len(summaryHits) > 0 {
		hitScope := branch
		if len(reads) > 1 {
			hitScope = reads[len(reads)-1]
		}
		_, _ = o.summaryQueue.UpdateSummaries(hitScope, func(st *queue.SummaryState) error {
			for pkg, n := range summaryHits {
				st.Hits[pkg] += n
			}
			return nil
		})
	}

	return response, err
}

func captureBackground(ctx context.Context, cfg *config.Config, store graph.Store, paths []string, full bool) error {
	capture, _ := ctx.Value(captureKey{}).(*backgroundCapture)
	if capture == nil {
		return errors.New("missing background capture")
	}
	root := ""
	if len(cfg.Repositories) > 0 {
		root = cfg.Repositories[0].Path
	}
	scope := ""
	if scoped, ok := store.(interface{ WriteBranch() string }); ok {
		scope = scoped.WriteBranch()
	}
	work, err := json.Marshal(backgroundWork{Root: root, Scope: scope, Roots: repoPaths(cfg), Full: full, Paths: paths})
	if err != nil {
		return err
	}
	capture.result.Background, err = daemon.MergeBackground(capture.result.Background, work)
	if err != nil {
		return err
	}
	if retired, ok := store.(interface {
		HasPendingRetirements(context.Context) (bool, error)
	}); ok {
		pending, err := retired.HasPendingRetirements(ctx)
		if err != nil {
			return err
		}
		if pending {
			work, err := json.Marshal(backgroundWork{Scope: "@retirement", RetirementOnly: true})
			if err != nil {
				return err
			}
			capture.result.Background, err = daemon.MergeBackground(capture.result.Background, work)
			if err != nil {
				return err
			}
		}
	}
	for _, path := range paths {
		nodes, err := store.QueryNodes(ctx, graph.NodeFilter{FilePath: path})
		if err != nil {
			return err
		}
		for _, n := range nodes {
			if vectorstore.IsEmbeddable(n.Type) {
				capture.result.PendingEmbeddings++
				capture.result.PendingIDs = append(capture.result.PendingIDs, n.ID)
			}
		}
	}
	return nil
}
