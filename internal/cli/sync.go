package cli

import (
	"context"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/daemon/summaries"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/imyousuf/CodeEagle/internal/cli/timings"
	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/linker"
	"github.com/imyousuf/CodeEagle/internal/queue"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"

	// Register LLM and embedding providers so their init() functions run.
	"github.com/imyousuf/CodeEagle/internal/docs"
	_ "github.com/imyousuf/CodeEagle/internal/embedding"
	_ "github.com/imyousuf/CodeEagle/internal/llm"
	"github.com/imyousuf/CodeEagle/internal/parser"
	csharpparser "github.com/imyousuf/CodeEagle/internal/parser/csharp"
	genericparser "github.com/imyousuf/CodeEagle/internal/parser/generic"
	"github.com/imyousuf/CodeEagle/internal/parser/golang"
	htmlparser "github.com/imyousuf/CodeEagle/internal/parser/html"
	"github.com/imyousuf/CodeEagle/internal/parser/java"
	"github.com/imyousuf/CodeEagle/internal/parser/javascript"
	makefileparser "github.com/imyousuf/CodeEagle/internal/parser/makefile"
	"github.com/imyousuf/CodeEagle/internal/parser/manifest"
	"github.com/imyousuf/CodeEagle/internal/parser/markdown"
	"github.com/imyousuf/CodeEagle/internal/parser/python"
	rubyparser "github.com/imyousuf/CodeEagle/internal/parser/ruby"
	rustparser "github.com/imyousuf/CodeEagle/internal/parser/rust"
	"github.com/imyousuf/CodeEagle/internal/parser/shell"
	"github.com/imyousuf/CodeEagle/internal/parser/terraform"
	"github.com/imyousuf/CodeEagle/internal/parser/typescript"
	yamlparser "github.com/imyousuf/CodeEagle/internal/parser/yaml"
	"github.com/imyousuf/CodeEagle/internal/watcher"
)

// SyncOption configures optional RunSync behavior.
type SyncOption func(*syncOptions)

type syncOptions struct {
	afterCodeSync func(context.Context, *config.Config, *embedded.BranchStore) error
	showProgress  bool
	showTimings   bool
	timingsErr    io.Writer
}

// WithTimings prints wall times for every sync phase through logFn.
func WithTimings() SyncOption {
	return func(o *syncOptions) { o.showTimings = true }
}

// WithProgress enables progress reporting during sync.
func WithProgress() SyncOption {
	return func(o *syncOptions) { o.showProgress = true }
}

// RunSync performs the full sync pipeline: auto-import, parse, index, queue summaries,
// link, vector-index, cleanup, and stats. It is called by both the CLI command
// and the desktop app's sync handler.
//
// warnFn receives non-fatal warnings (e.g., provider detection failures).
// logFn receives progress messages.
func RunSync(cmdCtx context.Context, cfg *config.Config, paths []string, full, verboseMode bool, logFn func(format string, args ...any), warnFn func(format string, args ...any), opts ...SyncOption) (syncErr error) {
	releaseMemory := acquireSyncMemoryLimit()
	defer releaseMemory()
	if mixedLayerRoots(paths) {
		return syncMixedRoots(cmdCtx, cfg, paths, full, verboseMode, logFn, warnFn, opts...)
	}
	var sopts syncOptions
	for _, o := range opts {
		o(&sopts)
	}
	jsonTimings := os.Getenv("CODEEAGLE_TIMINGS_JSON") == "1"
	var timer *timings.Recorder
	if sopts.showTimings || jsonTimings {
		timer = timings.New()
		// Register first so reports include deferred resource closes and are
		// emitted even when opening the store or indexing fails.
		defer func() {
			report := timer.Finish(syncErr == nil)
			if sopts.showTimings {
				logFn("%s", report.Table())
			}
			if jsonTimings {
				w := sopts.timingsErr
				if w == nil {
					w = os.Stderr
				}
				// Reporting must not change the outcome of the sync.
				_ = report.WriteJSON(w)
			}
		}()
	}
	// Open read-write store, waiting out a reader such as an agent's query:
	// readers hold the database only while they run.
	store, currentBranch, err := syncStore(cmdCtx, cfg, paths)
	if err != nil {
		return err
	}
	defer store.Close()
	layeredSync := layerSyncEnabled(paths)
	if layeredSync {
		store = store.PhysicalView(currentBranch, []string{currentBranch, embedded.MeetingScope, embedded.RelationScope})
	}
	// Share the existing queue handle across linker/enrichment stages. Direct
	// sync otherwise opens and closes the same Badger DB several times; the
	// daemon already holds this lease for its lifetime.
	primarySync := defaultModelScope(paths, currentBranch)
	cmdCtx = context.WithValue(cmdCtx, summaryPrimaryKey{}, primarySync)
	if primarySync {
		queueLease, e := queue.Open(filepath.Join(cfg.ConfigDir, "queue.db"))
		if e != nil {
			return e
		}
		defer queueLease.Close()
	}

	// Auto-import if .CodeEagle.conf is available.
	if cfg.ProjectConf != nil && cfg.ProjectConfDir != "" {
		exportFilePath := config.ExportFilePath(cfg.ProjectConfDir, cfg.ProjectConf)
		statePath := cfg.ConfigDir + "/" + "sync.state"
		state, err := indexer.LoadSyncState(statePath)
		if err == nil {
			if err := indexer.AutoImportIfNeeded(cmdCtx, store, exportFilePath, state, logFn); err != nil {
				warnFn("Warning: auto-import failed: %v", err)
			} else {
				_ = state.Save(statePath)
			}
		}
	}

	// Build parser registry.
	registry := parser.NewRegistry()
	registry.Register(golang.NewParser())
	registry.Register(python.NewParser())
	registry.Register(typescript.NewParser())
	registry.Register(javascript.NewParser())
	registry.Register(java.NewParser())
	registry.Register(htmlparser.NewParser())
	registry.Register(markdown.NewParser(markdown.WithSectionText(cfg.Docs.MarkdownSectionText())))
	registry.Register(makefileparser.NewParser())
	registry.Register(shell.NewParser())
	registry.Register(terraform.NewParser())
	registry.Register(yamlparser.NewParser())
	registry.Register(rustparser.NewParser())
	registry.Register(rubyparser.NewParser())
	registry.Register(manifest.NewParser())
	registry.Register(csharpparser.NewParser())

	// Detect docs LLM provider for topic extraction.
	var docsProvider docs.Provider
	var docsCache *docs.Cache
	dp, dpErr := docs.DetectProvider(cfg)
	if dpErr != nil {
		warnFn("Warning: docs provider: %v", dpErr)
	}
	if dp != nil {
		docsProvider = dp
		logFn("[docs] Using %s (%s)", dp.Name(), dp.ModelName())
		cachePath := cfg.ConfigDir + "/docs.db"
		dc, dcErr := docs.OpenCache(cachePath)
		if dcErr != nil {
			warnFn("Warning: docs cache: %v", dcErr)
		} else {
			docsCache = dc
			defer docsCache.Close()
		}
	}

	// Register generic fallback parser for non-code files.
	registry.SetFallback(genericparser.NewGenericParser(cfg.Docs.ExcludeExtensions, docsProvider, docsCache, cfg.Docs.MaxImageRes))
	registry.SetExcludeExtensions(cfg.Docs.ExcludeExtensions)

	// Build watcher config for the matcher.
	wcfg := &watcher.WatcherConfig{
		Paths:           paths,
		ExcludePatterns: cfg.Watch.Exclude,
		Includes:        cfg.RepositoryIncludes(),
	}

	// Determine non-git roots for basename-prefixed paths.
	nonGitRoots := make(map[string]bool)
	for _, p := range paths {
		if !indexer.IsGitRepo(p) {
			nonGitRoots[p] = true
		}
	}

	// Capture parser evidence before any file replacement or deletion.
	var linkChanges *linker.Changes
	var indexGraph graph.Store = store
	if primarySync && !layeredSync {
		linkChanges = linker.CaptureChanges(store)
		indexGraph = linkChanges
	}
	cardChanges := summaries.Capture(indexGraph, paths)
	if layeredSync {
		cardChanges = summaries.Capture(layerCaptureStore{store}, paths)
	}
	indexGraph = cardChanges
	// Create indexer.
	indexConfig := indexer.IndexerConfig{
		// A document that is also a transcript is marked as one, so meeting
		// indexing can find it later and additionally extract who spoke and
		// what was agreed. It stays in the documents index either way.
		MarkTranscripts: cfg.Transcripts.Enabled,
		GraphStore:      indexGraph,
		ParserRegistry:  registry,
		WatcherConfig:   wcfg,
		RepoRoots:       paths,
		NonGitRoots:     nonGitRoots,
		Verbose:         verboseMode,
		ShowProgress:    sopts.showProgress,
		Logger:          logFn,
	}
	if layeredSync {
		if err := configureLayerSync(cmdCtx, cfg, store, cardChanges, &indexConfig); err != nil {
			return err
		}
	}
	idx := indexer.NewIndexer(indexConfig)

	mode := "incremental"
	if full {
		mode = "full"
	}
	logFn("Syncing (%s) on branch %q...", mode, currentBranch)

	timer.Start("index")
	if err := indexer.SyncFiles(cmdCtx, idx, paths, cfg.ConfigDir, full, currentBranch); err != nil {
		timer.Start("")
		return fmt.Errorf("sync: %w", err)
	}

	// Publish deterministic code links before completing the code job.
	timer.Start("linker")
	if linkChanges != nil && (len(linkChanges.Paths()) > 0 || full) {
		lnk := linker.NewLinker(store, nil, logFn, verboseMode)
		sources, err := linkChanges.Sources(cmdCtx)
		if err == nil {
			err = lnk.RunScoped(cmdCtx, sources)
		}
		if err != nil {
			if cmdCtx.Value(captureKey{}) != nil {
				return fmt.Errorf("linker: %w", err)
			}
			logFn("Warning: linker failed: %v", err)
		}
		if cmdCtx.Value(captureKey{}) == nil {
			qs, err := queue.Open(filepath.Join(cfg.ConfigDir, "queue.db"))
			if err != nil {
				return err
			}
			err = qs.QueueGlobalLink(currentBranch)
			closeErr := qs.Close()
			if err != nil {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
		}
	}
	timer.Start("summarize")
	cardPaths, err := cardChanges.CardPaths(cmdCtx)
	if err != nil {
		return err
	}
	var cardErr error
	if layeredSync && !primarySync {
		// Branch package cards come from the layer's parser artifacts.
	} else if full {
		cardErr = publishPackageCards(cmdCtx, cfg, store, paths, cardChanges.Old, false, "")
	} else {
		cardErr = publishPackageCards(cmdCtx, cfg, store, paths, cardChanges.Old, false, "", cardPaths, cardChanges.ImporterPaths(), cardChanges.StablePaths())
	}
	if cardErr != nil {
		return cardErr
	}
	if sopts.afterCodeSync != nil {
		if err := sopts.afterCodeSync(cmdCtx, cfg, store); err != nil {
			return err
		}
	}
	if cmdCtx.Value(captureKey{}) != nil {
		if err := captureBackground(cmdCtx, cfg, store, idx.ChangedFiles(), full); err != nil {
			return err
		}
	} else {
		timer.Start("summarize")
		if err := queueModelWork(cmdCtx, cfg, store, paths, cardChanges.ChangedPaths()); err != nil {
			warnFn("Warning: queue model enrichment: %v", err)
		}
		timer.Start("enrichment")
		if (idx.HasChanges() || full) && primarySync {
			var process []bool
			if layeredSync {
				// A missing provider must not turn a git code sync into a
				// synchronous queue drain. The daemon/background lane (or an
				// explicit queue run) owns this work. Preserve the legacy
				// non-git extraction path and its output.
				process = []bool{false}
			}
			if err := runQueueEnrichment(cmdCtx, cfg, store, docsProvider, docsCache, logFn, warnFn, process...); err != nil {
				warnFn("Warning: queue enrichment: %v", err)
			}
		}
		timer.Start("vectors")
		if verboseMode {
			logFn("[vector] Detecting embedding provider...")
		}
		vecGraph := vectorGraphView(store)
		vs, closeVectors, vecErr := commandVectors(cmdCtx, cfg, vecGraph, currentBranch, true, logFn)
		defer closeVectors()
		if vecErr != nil {
			warnFn("Warning: vector store: %v", vecErr)
		}
		if vs != nil {
			if err := syncVectorIndex(vs, cfg, full, vecGraph, idx.ChangedFiles(), logFn); err != nil {
				warnFn("Warning: vector indexing failed: %v", err)
			}
			timer.Start("relations")
			autoRelations(cmdCtx, cfg, store, paths, vs, logFn, warnFn)
		} else {
			timer.Start("relations")
			autoRelations(cmdCtx, cfg, store, paths, nil, logFn, warnFn)
		}
	}

	// Cleanup stale branches.
	timer.Start("cleanup")
	if len(cfg.Repositories) > 0 && !layeredSync {
		statePath := cfg.ConfigDir + "/" + "sync.state"
		state, err := indexer.LoadSyncState(statePath)
		if err == nil {
			if err := indexer.CleanupStaleBranches(cmdCtx, store, cfg.Repositories[0].Path, state, logFn); err != nil {
				warnFn("Warning: branch cleanup failed: %v", err)
			}
			_ = state.Save(statePath)
		}
	}

	// Print stats.
	timer.Start("stats")
	stats := idx.Stats()
	// Totals need a scan of the whole graph, so the sync no longer counts
	// them; `codeeagle status` reports them.
	if stats.NodesTotal >= 0 && stats.EdgesTotal >= 0 {
		logFn("Sync complete: %d files indexed, %d nodes, %d edges",
			stats.FilesIndexed, stats.NodesTotal, stats.EdgesTotal)
	} else {
		logFn("Sync complete: %d files indexed", stats.FilesIndexed)
	}
	if len(stats.Errors) > 0 {
		logFn("  Errors: %d", len(stats.Errors))
		if capture, ok := cmdCtx.Value(captureKey{}).(*backgroundCapture); ok {
			// Indexer diagnostics start with the attempted file path. The
			// retry ledger owns retrying these files; they do not prevent
			// publishing or reading the rest of this job's code graph.
			for _, diagnostic := range stats.Errors {
				path, message, _ := strings.Cut(diagnostic, ": ")
				capture.result.FileErrors = append(capture.result.FileErrors, daemon.FileError{Path: path, Message: message})
			}
		}
	}
	timer.Start("")

	return nil
}

// The runtime limit is process-wide. Share it across overlapping/nested syncs
// and restore it only when the last sync finishes. Never override GOMEMLIMIT
// or raise a tighter limit installed by the embedding application.
var syncMemory struct {
	sync.Mutex
	users             int
	previous, applied int64
}

func acquireSyncMemoryLimit() func() {
	syncMemory.Lock()
	if syncMemory.users == 0 {
		syncMemory.previous = debug.SetMemoryLimit(-1)
		syncMemory.applied = syncMemory.previous
		if os.Getenv("GOMEMLIMIT") == "" && syncMemory.previous > 4<<30 {
			syncMemory.applied = 4 << 30
			debug.SetMemoryLimit(syncMemory.applied)
		}
	}
	syncMemory.users++
	syncMemory.Unlock()
	return func() {
		syncMemory.Lock()
		defer syncMemory.Unlock()
		syncMemory.users--
		if syncMemory.users == 0 && debug.SetMemoryLimit(-1) == syncMemory.applied {
			debug.SetMemoryLimit(syncMemory.previous)
		}
	}
}

func newSyncCmd(extraOptions ...SyncOption) *cobra.Command {
	var full bool
	var exportGraph bool
	var importGraph bool
	var branch string
	var showProgress bool
	var showTimings bool

	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync the knowledge graph with file changes",
		Long: `Perform an on-demand sync of the knowledge graph.

By default, syncs incrementally using git diffs (or file modification times
for non-git directories). Use --full for a complete re-index.

Use --export to export the current branch's graph to a portable file, and
--import to import a previously exported graph. Use --branch to specify the
target branch for import.

Use --faces-only to skip all indexing and only run face detection on
already-indexed images. Use --force with --faces-only to re-scan all images.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := commandConfig(cmd.Context())
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			if err := cfg.Validate(); err != nil {
				return fmt.Errorf("invalid config: %w", err)
			}

			if exportGraph && importGraph {
				return fmt.Errorf("cannot use --export and --import together")
			}

			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()
			logFn := func(format string, a ...any) {
				fmt.Fprintf(out, format+"\n", a...)
			}
			warnFn := func(format string, a ...any) {
				fmt.Fprintf(errOut, format+"\n", a...)
			}

			// Handle export/import.
			if exportGraph || importGraph {
				return handleExportImport(cfg, exportGraph, branch, out)
			}

			// Normal sync — delegate to RunSync.
			paths := repoPaths(cfg)
			syncOpts := []SyncOption{func(o *syncOptions) { o.timingsErr = errOut }}
			syncOpts = append(syncOpts, extraOptions...)
			if showTimings {
				syncOpts = append(syncOpts, WithTimings())
			}
			if showProgress {
				syncOpts = append(syncOpts, WithProgress())
			}
			return RunSync(ctx(cmd), cfg, paths, full, verbose, logFn, warnFn, syncOpts...)
		},
	}

	cmd.Flags().BoolVar(&full, "full", false, "full re-index of all files")
	cmd.Flags().BoolVar(&showProgress, "progress", false, "show sync progress")
	cmd.Flags().BoolVar(&showTimings, "timings", false, "show wall time for every sync phase")
	cmd.Flags().BoolVar(&exportGraph, "export", false, "export current branch graph to a file")
	cmd.Flags().BoolVar(&importGraph, "import", false, "import a graph export file")
	cmd.Flags().StringVar(&branch, "branch", "", "target branch for import (auto-detected if empty)")

	return routeCommand(cmd)
}

// ctx returns the command's context or a background context.
func ctx(cmd *cobra.Command) context.Context {
	if c := cmd.Context(); c != nil {
		return c
	}
	return context.Background()
}

// runQueueEnrichment populates document/image jobs. By default model work is
// deferred; a nil provider retains legacy model-free bookkeeping. An explicit
// process flag selects execution (queue run) or queue-only behavior (watch).
func runQueueEnrichment(
	ctx context.Context,
	cfg *config.Config,
	graphStore graph.Store,
	docsProvider docs.Provider,
	docsCache *docs.Cache,
	logFn func(format string, args ...any),
	warnFn func(format string, args ...any),
	process ...bool,
) error {
	queuePath := cfg.ConfigDir + "/queue.db"
	qs, err := queue.Open(queuePath)
	if err != nil {
		return fmt.Errorf("open queue: %w", err)
	}
	defer qs.Close()

	if err := qs.RecoverStalled(); err != nil {
		warnFn("Warning: queue recover stalled: %v", err)
	}

	retries := cfg.Queue.RetryAttempts
	if retries <= 0 {
		retries = 3
	}

	if err := populateQueue(ctx, graphStore, qs, cfg.Docs.Faces.Enabled, retries, logFn); err != nil {
		return fmt.Errorf("populate queue: %w", err)
	}

	pending := 0
	for _, kind := range []queue.JobType{queue.JobDocExtract, queue.JobImageDescribe} {
		n, _, _ := qs.CountByType(kind)
		pending += n
	}
	if pending == 0 {
		return nil
	}
	deferWork := docsProvider != nil
	if len(process) > 0 {
		deferWork = !process[0]
	}
	if deferWork {
		logFn("[queue] %d document/image jobs pending; run 'codeeagle queue run' to enrich", pending)
		return nil
	}

	throttler := queue.NewThrottler(cfg.Queue.MaxWorkers, float64(cfg.Queue.TargetCPU))
	defer throttler.Stop()

	// Track completions for periodic progress reporting.
	var completed atomic.Int32
	total := pending
	var pool *queue.WorkerPool
	emitter := func(event string, data ...any) {
		switch event {
		case "sync:progress":
			completed.Add(1)
		case "job:failed":
			if len(data) > 0 {
				if m, ok := data[0].(map[string]string); ok {
					warnFn("[queue] %s failed for %s: %s", m["type"], m["file"], m["error"])
				}
			}
		}
	}

	pool = queue.NewWorkerPool(qs, throttler, emitter)
	paths := repoPaths(cfg)
	pool.Register(queue.JobDocExtract, queue.NewDocExtractHandler(docsProvider, docsCache, graphStore, paths))
	pool.Register(queue.JobImageDescribe, queue.NewImageDescribeHandler(docsProvider, docsCache, graphStore, cfg.Docs.MaxImageRes, paths))

	maxW := cfg.Queue.MaxWorkers
	if maxW <= 0 {
		maxW = throttler.TargetWorkers()
	}
	logFn("[queue] Processing %d jobs (max %d workers, target CPU %d%%)", total, maxW, cfg.Queue.TargetCPU)

	// Periodic progress reporter.
	progressDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-progressDone:
				return
			case <-ticker.C:
				done := int(completed.Load())
				active := pool.ActiveCount()
				remaining := total - done
				logFn("[queue] Progress: %d/%d done, %d active, %d remaining", done, total, active, remaining)
			}
		}
	}()

	pool.Run(ctx)
	close(progressDone)

	stats, err := qs.Stats()
	if err != nil {
		return err
	}
	done, failed := 0, 0
	for _, kind := range []queue.JobType{queue.JobDocExtract, queue.JobImageDescribe} {
		done += stats.ByType[kind].Done
		failed += stats.ByType[kind].Failed
	}
	logFn("[queue] Enrichment complete: %d done, %d failed, %d skipped", done, failed, stats.Skipped)

	if err := qs.PurgeCompletedTypes(queue.JobDocExtract, queue.JobImageDescribe); err != nil {
		warnFn("Warning: queue purge completed: %v", err)
	}
	if err := qs.PurgeFailed(); err != nil {
		warnFn("Warning: queue purge failed: %v", err)
	}

	return nil
}

// populateQueue scans the graph for NodeDocument nodes and enqueues enrichment jobs
// for documents that haven't been processed yet.
func populateQueue(
	ctx context.Context,
	graphStore graph.Store,
	qs *queue.Store,
	facesEnabled bool,
	retries int,
	logFn func(format string, args ...any),
) error {
	nodes, err := graphStore.QueryNodes(ctx, graph.NodeFilter{Type: graph.NodeDocument})
	if err != nil {
		return fmt.Errorf("query documents: %w", err)
	}

	type hashGroup struct {
		contentHash string
		filePaths   []string
		kind        string
	}
	groups := make(map[string]*hashGroup)

	for _, node := range nodes {
		hash := node.Properties["content_hash"]
		if hash == "" {
			continue
		}
		// Skip already-extracted documents.
		if node.Properties["extraction_status"] == "success" {
			continue
		}
		kind := node.Properties["kind"]
		if kind == "section" {
			continue
		}
		g, ok := groups[hash]
		if !ok {
			g = &hashGroup{contentHash: hash, kind: kind}
			groups[hash] = g
		}
		g.filePaths = append(g.filePaths, node.FilePath)
	}

	var jobs []*queue.Job
	for _, g := range groups {
		switch g.kind {
		case "text", "document":
			jobs = append(jobs, &queue.Job{
				Type:        queue.JobDocExtract,
				Priority:    10,
				ContentHash: g.contentHash,
				FilePaths:   g.filePaths,
				MaxRetries:  retries,
			})
		case "image":
			jobs = append(jobs, &queue.Job{
				Type:        queue.JobImageDescribe,
				Priority:    20,
				ContentHash: g.contentHash,
				FilePaths:   g.filePaths,
				MaxRetries:  retries,
			})
		}
	}

	if len(jobs) == 0 {
		return nil
	}

	// Count per-type breakdown for log.
	typeCounts := make(map[queue.JobType]int)
	for _, j := range jobs {
		typeCounts[j.Type]++
	}
	parts := make([]string, 0, len(typeCounts))
	for jt, c := range typeCounts {
		parts = append(parts, fmt.Sprintf("%d %s", c, jt))
	}
	logFn("[queue] Enqueuing %d jobs (%s)", len(jobs), strings.Join(parts, ", "))
	return qs.EnqueueBatch(jobs)
}

func handleExportImport(cfg *config.Config, isExport bool, targetBranch string, out io.Writer) error {
	if cfg.ConfigDir == "" {
		return fmt.Errorf("no config directory found; run 'codeeagle init' first")
	}

	// Determine export path: from .CodeEagle.conf if available, else default.
	exportPath := cfg.ConfigDir + "/graph.export"
	if cfg.ProjectConf != nil && cfg.ProjectConfDir != "" {
		exportPath = config.ExportFilePath(cfg.ProjectConfDir, cfg.ProjectConf)
	}

	store, currentBranch, err := openBranchStore(cfg)
	if err != nil {
		return err
	}
	defer store.Close()

	ctx := context.Background()

	if isExport {
		f, err := os.Create(exportPath)
		if err != nil {
			return fmt.Errorf("create export file: %w", err)
		}
		defer f.Close()

		if err := store.ExportBranch(ctx, f, currentBranch); err != nil {
			return fmt.Errorf("export: %w", err)
		}

		fmt.Fprintf(out, "Exported branch %q to %s\n", currentBranch, exportPath)
	} else {
		f, err := os.Open(exportPath)
		if err != nil {
			return fmt.Errorf("open export file: %w", err)
		}

		// If no target branch specified, read it from the export.
		if targetBranch == "" {
			exportBranch, err := embedded.ReadExportBranch(f)
			f.Close()
			if err != nil {
				return fmt.Errorf("read export branch: %w", err)
			}
			if exportBranch == "" {
				targetBranch = "main" // legacy export
			} else {
				targetBranch = exportBranch
			}

			// Re-open for actual import.
			f, err = os.Open(exportPath)
			if err != nil {
				return fmt.Errorf("re-open export file: %w", err)
			}
		}
		defer f.Close()

		sourceBranch, err := store.ImportIntoBranch(ctx, f, targetBranch)
		if err != nil {
			return fmt.Errorf("import: %w", err)
		}

		stats, _ := store.Stats(ctx)
		if sourceBranch != "" {
			fmt.Fprintf(out, "Imported graph (source: %q) into branch %q: %d nodes, %d edges\n",
				sourceBranch, targetBranch, stats.NodeCount, stats.EdgeCount)
		} else {
			fmt.Fprintf(out, "Imported graph into branch %q: %d nodes, %d edges\n",
				targetBranch, stats.NodeCount, stats.EdgeCount)
		}
	}

	return nil
}
