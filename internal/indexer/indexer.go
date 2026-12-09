package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/transcript"
	"github.com/imyousuf/CodeEagle/internal/watcher"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/llm"
)

// fileReplacer is an optional store capability. Keep it local until a kit
// release needs this contract; stores implementing graph.Store alone retain
// the per-node fallback.
type fileReplacer interface {
	ReplaceFile(ctx context.Context, path string, nodes []*graph.Node, edges []*graph.Edge) error
}

type fileReferenceReplacer interface {
	ReplaceFileWithReferences(context.Context, string, []*graph.Node, []*graph.Edge, []embedded.FileIndexEntry) error
}

// IndexerConfig holds configuration for the Indexer.
type IndexerConfig struct {
	LayerStore        *embedded.BranchStore
	LayerConfigHash   string
	LayerBranch       string
	BeforeMainPublish func(context.Context, embedded.MainBatch) error
	// BeforeMainFile captures one replacement while its journal is prepared.
	// It must not retain the file or mutate the graph.
	BeforeMainFile func(context.Context, embedded.FileReplacement) error
	GraphStore     graph.Store
	ParserRegistry *parser.Registry
	WatcherConfig  *watcher.WatcherConfig
	RepoRoots      []string        // repository root paths for abs→rel path conversion
	NonGitRoots    map[string]bool // non-git repo roots that need basename prefix in relative paths
	Verbose        bool
	Logger         func(format string, args ...any) // optional logger, defaults to fmt.Fprintf(os.Stderr, ...)
	LLMClient      llm.Client                       // optional client for explicit RunSummarization calls only
	AutoSummarize  bool                             // legacy opt-in for explicit RunSummarization; never run by Start
	PostIndexHook  func(ctx context.Context) error  // optional hook called after initial full index (e.g., linker)
	PostChangeHook func(ctx context.Context) error  // optional model-free hook after a successful watch event
	ShowProgress   bool                             // show progress bars during sync/index (independent of Verbose)
	// MarkTranscripts records, on a document that turns out to be a meeting
	// transcript, that it is one.
	//
	// The file stays in the documents index — it is prose worth searching —
	// and the mark is what lets `codeeagle meetings sync` find it and
	// additionally extract the speakers, decisions and follow-ups inside it.
	// A transcript is therefore both a Document and a Meeting rather than
	// either one.
	MarkTranscripts bool
}

// IndexStats holds statistics about the indexing state.
type IndexStats struct {
	FilesIndexed  int       `json:"files_indexed"`
	NodesTotal    int64     `json:"nodes_total"`
	EdgesTotal    int64     `json:"edges_total"`
	LastIndexTime time.Time `json:"last_index_time"`
	Errors        []string  `json:"errors,omitempty"`
}

// Indexer orchestrates file parsing and knowledge graph updates.
type Indexer struct {
	layerStore        *embedded.BranchStore
	layerConfigHash   string
	layerBranch       string
	beforeMainPublish func(context.Context, embedded.MainBatch) error
	beforeMainFile    func(context.Context, embedded.FileReplacement) error
	store             graph.Store
	registry          *parser.Registry
	wcfg              *watcher.WatcherConfig
	matcher           *watcher.GitIgnoreMatcher
	repoRoots         []string
	recordedRoots     []string        // stable main-checkout roots paired with read roots
	nonGitRoots       map[string]bool // non-git repo roots needing basename prefix
	verbose           bool
	showProgress      bool
	log               func(format string, args ...any)
	llmClient         llm.Client
	autoSummarize     bool
	markTranscripts   bool
	postIndexHook     func(ctx context.Context) error
	postChangeHook    func(ctx context.Context) error

	mu           sync.Mutex
	filesIndexed int
	errors       []string
	lastIndex    time.Time
	changedFiles map[string]struct{} // tracks relative paths of files changed since last reset
	fileFailures map[string]error    // absolute paths; successful indexing clears a failure
}

// NewIndexer creates a new Indexer with the given configuration.
func NewIndexer(cfg IndexerConfig) *Indexer {
	allPatterns := make([]string, 0)
	if cfg.WatcherConfig != nil {
		allPatterns = append(allPatterns, cfg.WatcherConfig.ExcludePatterns...)
		allPatterns = append(allPatterns, cfg.WatcherConfig.GitIgnorePatterns...)
	}

	var paths []string
	if cfg.WatcherConfig != nil {
		paths = cfg.WatcherConfig.Paths
	}

	matcher := watcher.NewGitIgnoreMatcher(paths, allPatterns)
	_ = matcher.LoadPatterns()
	if cfg.WatcherConfig != nil {
		matcher.SetIncludes(cfg.WatcherConfig.Includes)
	}

	logFn := cfg.Logger
	if logFn == nil {
		logFn = func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, format+"\n", args...)
		}
	}

	recorded := append([]string(nil), cfg.RepoRoots...)
	for i, root := range cfg.RepoRoots {
		if _, err := gitutil.ResolveIdentity(root); err == nil {
			if main, err := gitutil.MainWorktreeRoot(root); err == nil {
				recorded[i] = main
			}
		}
	}
	return &Indexer{
		layerStore:        cfg.LayerStore,
		layerConfigHash:   cfg.LayerConfigHash,
		layerBranch:       cfg.LayerBranch,
		beforeMainPublish: cfg.BeforeMainPublish,
		beforeMainFile:    cfg.BeforeMainFile,
		store:             cfg.GraphStore,
		registry:          cfg.ParserRegistry,
		wcfg:              cfg.WatcherConfig,
		matcher:           matcher,
		repoRoots:         cfg.RepoRoots,
		recordedRoots:     recorded,
		nonGitRoots:       cfg.NonGitRoots,
		verbose:           cfg.Verbose,
		showProgress:      cfg.ShowProgress,
		log:               logFn,
		llmClient:         cfg.LLMClient,
		autoSummarize:     cfg.AutoSummarize,
		markTranscripts:   cfg.MarkTranscripts,
		postIndexHook:     cfg.PostIndexHook,
		postChangeHook:    cfg.PostChangeHook,
		changedFiles:      make(map[string]struct{}),
	}
}

// Store returns the underlying graph store used by this Indexer.
func (idx *Indexer) Store() graph.Store {
	return idx.store
}

// HasChanges returns true if any files have been indexed since the Indexer was created.
func (idx *Indexer) HasChanges() bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	return len(idx.changedFiles) > 0
}

// ChangedFiles returns a copy of the relative paths of files that were indexed.
func (idx *Indexer) ChangedFiles() []string {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	files := make([]string, 0, len(idx.changedFiles))
	for f := range idx.changedFiles {
		files = append(files, f)
	}
	return files
}

// toRelativePath converts an absolute file path to a path relative to the
// first matching repo root. For non-git roots, the path is prefixed with the
// root's basename (e.g., "/home/user/Pictures/a.jpg" → "Pictures/a.jpg") to
// ensure unique identity across directories.
// If no repo root matches, the path is returned as-is.
func (idx *Indexer) toRelativePath(absPath string) string {
	for i, root := range idx.repoRoots {
		rel, err := filepath.Rel(root, absPath)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			if idx.nonGitRoots[root] || len(idx.repoRoots) > 1 {
				recorded := root
				if i < len(idx.recordedRoots) {
					recorded = idx.recordedRoots[i]
				}
				return filepath.Join(filepath.Base(recorded), rel)
			}
			return rel
		}
	}
	return absPath
}

// GraphPath returns the path a file at absPath is recorded under in the graph,
// given the configured repository roots and which of them are not git
// repositories. A path outside every root is returned unchanged.
func GraphPath(repoRoots []string, nonGitRoots map[string]bool, absPath string) string {
	for _, root := range repoRoots {
		rel, err := filepath.Rel(root, absPath)
		if err == nil && !strings.HasPrefix(rel, "..") {
			if nonGitRoots[root] || len(repoRoots) > 1 {
				// A path is only an identity if it is unique, and a bare
				// repository-relative one is not: two repositories both
				// holding cmd/main.go produce the same path, so the same node
				// ID, so one silently overwrites the other. Naming the
				// repository keeps them apart. A lone repository keeps the
				// bare path, since there is nothing for it to collide with
				// and changing it would invalidate every ID already indexed.
				return filepath.Join(filepath.Base(root), rel)
			}
			return rel
		}
	}
	return absPath
}

// IndexFile parses a single file and updates the knowledge graph.
// It uses the file's modification time as the UpdatedAt timestamp.
// filePath must be an absolute path (for reading from disk). It is converted
// to a relative path (relative to repo roots) before passing to the parser
// and graph store.
// If no parser is registered for the file extension, it silently returns nil.
func (idx *Indexer) IndexFile(ctx context.Context, filePath string) error {
	info, err := os.Stat(filePath)
	if err != nil {
		return fmt.Errorf("stat file %s: %w", filePath, err)
	}
	return idx.IndexFileWithTimestamp(ctx, filePath, info.ModTime())
}

// IndexFileWithTimestamp parses a single file and updates the knowledge graph
// using the provided timestamp as UpdatedAt for all nodes.
// filePath must be an absolute path. It is converted to a relative path before
// passing to the parser and graph store.
func (idx *Indexer) IndexFileWithTimestamp(ctx context.Context, filePath string, updatedAt time.Time) (indexErr error) {
	defer func() { idx.recordFileOutcome(filePath, indexErr) }()
	p, ok := idx.registry.ParserForFile(filePath)
	if !ok {
		return nil // no parser for this file
	}

	// Pre-read skip: avoid expensive os.ReadFile for files the parser would skip.
	if skipper, ok := p.(parser.FileSkipper); ok && skipper.ShouldSkipFile(filePath) {
		return nil
	}

	content, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("read file %s: %w", filePath, err)
	}

	contentHash := computeContentHash(content)
	return idx.IndexFileWithContent(ctx, filePath, content, contentHash, updatedAt)
}

// IndexFileWithContent parses a single file using pre-read content and a
// pre-computed content hash, updating the knowledge graph.
// This avoids redundant file reads and hash computations when the caller
// has already read the file (e.g., during sync with duplicate detection).
func (idx *Indexer) IndexFileWithContent(ctx context.Context, filePath string, content []byte, contentHash string, updatedAt time.Time) error {
	return idx.indexContent(ctx, filePath, content, contentHash, updatedAt, true)
}

// reindexQuietly re-parses a file already in the graph without reporting it
// as changed. A changed file sets off summarization, the linker and the
// enrichment queue; re-parsing every file of a kind to pick up a new parser
// field must not, or one upgrade becomes a sync over the whole corpus.
// updatedAt is the node's existing timestamp, so a file that really did
// change since is still found by the next walk.
func (idx *Indexer) reindexQuietly(ctx context.Context, filePath string, updatedAt time.Time) error {
	content, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("read file %s: %w", filePath, err)
	}
	return idx.indexContent(ctx, filePath, content, computeContentHash(content), updatedAt, false)
}

func (idx *Indexer) indexContent(ctx context.Context, filePath string, content []byte, contentHash string, updatedAt time.Time, record bool) error {
	p, ok := idx.registry.ParserForFile(filePath)
	if !ok {
		return nil // no parser for this file
	}

	relPath := idx.toRelativePath(filePath)

	if idx.verbose {
		idx.log("Parsing %s (%s)...", relPath, p.Language())
	}

	// Use ContentHashParser if available to avoid re-hashing in the parser.
	var result *parser.ParseResult
	var err error
	if chp, ok := p.(parser.ContentHashParser); ok {
		result, err = chp.ParseFileWithHash(ctx, relPath, content, contentHash)
	} else {
		result, err = p.ParseFile(relPath, content)
	}
	if err != nil {
		return fmt.Errorf("parse file %s: %w", relPath, err)
	}

	// Classify nodes with architectural roles, design patterns, and layer tags.
	classifier := parser.NewClassifier()
	result = classifier.Classify(result)

	// A document that is also a meeting transcript is marked as one. It stays
	// in the documents index, and the mark is what lets meeting indexing find
	// it and additionally extract who spoke and what was agreed.
	transcriptFormat := ""
	if idx.markTranscripts && transcript.MayBeTranscript(filePath) {
		if f := transcript.FormatFor(filePath, content); f != nil {
			transcriptFormat = f.Name()
		}
	}

	// Inject content_hash and mime_type into file-type nodes that lack them.
	mimeType := detectMIMEType(relPath)
	for _, node := range result.Nodes {
		if isFileTypeNode(node.Type) && node.Type != graph.NodeDirectory {
			if node.Properties == nil {
				node.Properties = make(map[string]string)
			}
			if transcriptFormat != "" {
				node.Properties[graph.PropIsTranscript] = "true"
				node.Properties[graph.PropTranscriptFormat] = transcriptFormat
			}
			if node.Properties[graph.PropContentHash] == "" {
				node.Properties[graph.PropContentHash] = contentHash
			}
			if node.Properties[graph.PropMimeType] == "" {
				node.Properties[graph.PropMimeType] = mimeType
			}
		}
	}

	// Detect symlinks and record the target path.
	if linfo, lerr := os.Lstat(filePath); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
		if target, eerr := filepath.EvalSymlinks(filePath); eerr == nil {
			relTarget := idx.toRelativePath(target)
			for _, node := range result.Nodes {
				if isFileTypeNode(node.Type) && node.Type != graph.NodeDirectory {
					if node.Properties == nil {
						node.Properties = make(map[string]string)
					}
					node.Properties[graph.PropSymlinkTarget] = relTarget
					break
				}
			}
		}
	}

	// Prepare timestamps before publishing the parsed file.
	// Parser edges belong to this file even when both endpoints are shared
	// package nodes. Preserve that ownership on the per-node fallback too.
	for _, edge := range result.Edges {
		if edge.Properties == nil {
			edge.Properties = make(map[string]string)
		}
		edge.Properties["owner_path"] = relPath
	}
	for _, node := range result.Nodes {
		node.UpdatedAt = updatedAt
	}
	if replacer, ok := idx.store.(fileReferenceReplacer); ok {
		bindings := parsecache.CallSiteBindings(relPath, result.CallSites)
		references := make([]embedded.FileIndexEntry, len(bindings))
		for i, binding := range bindings {
			references[i] = embedded.FileIndexEntry(binding)
		}
		if err := replacer.ReplaceFileWithReferences(ctx, relPath, result.Nodes, result.Edges, references); err != nil {
			return fmt.Errorf("replace file %s: %w", relPath, err)
		}
	} else if replacer, ok := idx.store.(fileReplacer); ok {
		if err := replacer.ReplaceFile(ctx, relPath, result.Nodes, result.Edges); err != nil {
			return fmt.Errorf("replace file %s: %w", relPath, err)
		}
	} else {
		if err := idx.store.DeleteByFile(ctx, relPath); err != nil {
			return fmt.Errorf("delete old nodes for %s: %w", relPath, err)
		}
		for _, node := range result.Nodes {
			if err := idx.store.AddNode(ctx, node); err != nil {
				return fmt.Errorf("add node %s: %w", node.ID, err)
			}
		}
		for _, edge := range result.Edges {
			if err := idx.store.AddEdge(ctx, edge); err != nil {
				return fmt.Errorf("add edge %s: %w", edge.ID, err)
			}
		}
	}

	// Create date hierarchy nodes and UpdatedOn edge for the file node.
	for _, node := range result.Nodes {
		if isFileTypeNode(node.Type) {
			if err := DeleteUpdatedOnEdges(ctx, idx.store, node.ID); err != nil {
				idx.log("Warning: delete UpdatedOn edges for %s: %v", node.ID, err)
			}
			if err := EnsureDateNodes(ctx, idx.store, updatedAt, node.ID); err != nil {
				idx.log("Warning: create date nodes for %s: %v", node.ID, err)
			}
			break
		}
	}

	if record {
		idx.mu.Lock()
		idx.filesIndexed++
		idx.lastIndex = time.Now()
		idx.changedFiles[relPath] = struct{}{}
		idx.mu.Unlock()
	}

	if idx.verbose {
		idx.log("  -> %d nodes, %d edges", len(result.Nodes), len(result.Edges))
	}

	return nil
}

// IndexDuplicateFile creates a minimal node for a file that is a content
// duplicate of an already-indexed file. Instead of full parsing, it creates
// a Document node with the same content_hash and mime_type, plus a DuplicateOf
// edge pointing to the canonical (first-seen) node. This is much faster than
// full indexing for directories with many duplicate files (e.g., photos).
func (idx *Indexer) IndexDuplicateFile(ctx context.Context, filePath string, updatedAt time.Time, contentHash, mimeType, canonicalNodeID string) error {
	relPath := idx.toRelativePath(filePath)
	fileName := filepath.Base(relPath)
	nodeID := graph.NewNodeID(string(graph.NodeDocument), relPath, fileName)

	// Delete old nodes for this file.
	if err := idx.store.DeleteByFile(ctx, relPath); err != nil {
		return fmt.Errorf("delete old nodes for %s: %w", relPath, err)
	}

	// Create minimal document node.
	node := &graph.Node{
		ID:            nodeID,
		Type:          graph.NodeDocument,
		Name:          fileName,
		QualifiedName: relPath,
		FilePath:      relPath,
		Package:       filepath.Dir(relPath),
		Properties: map[string]string{
			graph.PropContentHash: contentHash,
			graph.PropMimeType:    mimeType,
		},
		UpdatedAt: updatedAt,
	}
	if err := idx.store.AddNode(ctx, node); err != nil {
		return fmt.Errorf("add duplicate node %s: %w", nodeID, err)
	}

	// Create DuplicateOf edge.
	edge := &graph.Edge{
		ID:       graph.NewNodeID(string(graph.EdgeDuplicateOf), nodeID, canonicalNodeID),
		Type:     graph.EdgeDuplicateOf,
		SourceID: nodeID,
		TargetID: canonicalNodeID,
		Properties: map[string]string{
			graph.PropContentHash: contentHash,
			graph.PropMimeType:    mimeType,
		},
	}
	if err := idx.store.AddEdge(ctx, edge); err != nil {
		return fmt.Errorf("add DuplicateOf edge: %w", err)
	}

	// Create date hierarchy nodes.
	if err := EnsureDateNodes(ctx, idx.store, updatedAt, nodeID); err != nil {
		idx.log("Warning: create date nodes for %s: %v", nodeID, err)
	}

	idx.mu.Lock()
	idx.filesIndexed++
	idx.lastIndex = time.Now()
	idx.changedFiles[relPath] = struct{}{}
	idx.mu.Unlock()

	if idx.verbose {
		idx.log("  -> duplicate of canonical node (skipped parsing)")
	}

	return nil
}

// IndexDirectory walks a directory tree and indexes all supported files.
func (idx *Indexer) IndexDirectory(ctx context.Context, dirPath string) error {
	// Pre-scan to count indexable files for progress reporting.
	var progress *syncProgress
	if idx.showProgress {
		idx.log("Indexing %s: counting files...", dirPath)
		totalFiles := idx.countIndexableFiles(dirPath)
		idx.log("Indexing %s: %d files to process", dirPath, totalFiles)
		progress = newSyncProgress(totalFiles, "index", idx.log)
	}

	const gcInterval = 50
	filesIndexedSinceGC := 0

	err := filepath.Walk(dirPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// Check context cancellation.
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		// Skip ignored directories.
		if info.IsDir() {
			if idx.matcher.Match(path) {
				if idx.verbose {
					idx.log("  Skipping directory: %s (excluded)", path)
				}
				return filepath.SkipDir
			}
			return nil
		}

		// Skip ignored files, and what include patterns leave out.
		if idx.matcher.MatchFile(path) {
			return nil
		}

		if err := idx.IndexFileWithTimestamp(ctx, path, info.ModTime()); err != nil {
			idx.warnFileFailure(path, err)
			// Continue indexing other files.
		}

		// Periodically force GC to reclaim large image pixel buffers.
		filesIndexedSinceGC++
		if filesIndexedSinceGC >= gcInterval {
			runtime.GC()
			debug.FreeOSMemory()
			filesIndexedSinceGC = 0
		}

		if progress != nil {
			progress.tickIndexed()
		}

		return nil
	})

	if progress != nil {
		elapsed := time.Since(progress.startTime).Round(time.Second)
		idx.log("Indexing %s: complete (%d files in %s)", dirPath, progress.indexed, elapsed)
	}

	return err
}

// countIndexableFiles counts files in a directory tree, respecting exclude patterns.
func (idx *Indexer) countIndexableFiles(dirPath string) int {
	count := 0
	_ = filepath.Walk(dirPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			if idx.matcher.Match(path) {
				return filepath.SkipDir
			}
			return nil
		}
		if idx.matcher.MatchFile(path) {
			return nil
		}
		count++
		return nil
	})
	return count
}

// Start performs an initial full index of all configured paths, then starts
// watching for changes and processing them incrementally. It blocks until
// the context is cancelled.
func (idx *Indexer) Start(ctx context.Context) error {
	if idx.wcfg == nil {
		return fmt.Errorf("watcher config is required")
	}

	// Initial full index.
	indexStart := time.Now()
	for _, path := range idx.wcfg.Paths {
		if err := idx.IndexDirectory(ctx, path); err != nil {
			return fmt.Errorf("initial index of %s: %w", path, err)
		}
	}

	// Run post-index hook (e.g., cross-service linker).
	if idx.postIndexHook != nil {
		if err := idx.postIndexHook(ctx); err != nil {
			idx.log("Warning: post-index hook failed: %v", err)
		}
	}
	// Completion listeners may cancel the watch. Publish this event only
	// after the post-index hook has linked files and queued deferred work.
	if idx.verbose {
		elapsed := time.Since(indexStart)
		stats := idx.Stats()
		idx.log("Initial indexing complete: %d files, %d nodes, %d edges in %s",
			stats.FilesIndexed, stats.NodesTotal, stats.EdgesTotal, elapsed)
	}

	// Start file watcher.
	w, err := watcher.NewWatcher(*idx.wcfg)
	if err != nil {
		return fmt.Errorf("create watcher: %w", err)
	}
	defer w.Close()

	events, err := w.Start(ctx)
	if err != nil {
		return fmt.Errorf("start watcher: %w", err)
	}

	// Process events until context is cancelled.
	for {
		select {
		case <-ctx.Done():
			return nil
		case evt, ok := <-events:
			if !ok {
				return nil
			}
			idx.handleEvent(ctx, evt)
		}
	}
}

func (idx *Indexer) handleEvent(ctx context.Context, evt watcher.Event) {
	changed := false
	switch evt.Op {
	case watcher.Create, watcher.Write:
		if err := idx.IndexFileWithTimestamp(ctx, evt.Path, time.Now()); err != nil {
			idx.mu.Lock()
			idx.errors = append(idx.errors, fmt.Sprintf("index %s: %v", evt.Path, err))
			idx.mu.Unlock()
		} else {
			changed = true
		}
	case watcher.Remove, watcher.Rename:
		relPath := idx.toRelativePath(evt.Path)
		if err := idx.store.DeleteByFile(ctx, relPath); err != nil {
			idx.mu.Lock()
			idx.errors = append(idx.errors, fmt.Sprintf("delete %s: %v", relPath, err))
			idx.mu.Unlock()
		} else {
			changed = true
		}
	}
	if changed && idx.postChangeHook != nil {
		if err := idx.postChangeHook(ctx); err != nil {
			idx.log("Warning: post-change hook failed: %v", err)
		}
	}
}

// Stats returns current indexing statistics.
func (idx *Indexer) Stats() IndexStats {
	idx.mu.Lock()
	stats := IndexStats{
		FilesIndexed:  idx.filesIndexed,
		LastIndexTime: idx.lastIndex,
		Errors:        make([]string, len(idx.errors)),
		// Exact totals require a graph scan; -1 explicitly means unavailable.
		NodesTotal: -1,
		EdgesTotal: -1,
	}
	copy(stats.Errors, idx.errors)
	idx.mu.Unlock()

	return stats
}

// FullStats adds exact graph totals for explicit diagnostics, off the sync path.
func (idx *Indexer) FullStats() IndexStats {
	stats := idx.Stats()
	ctx := context.Background()
	if gs, err := idx.store.Stats(ctx); err == nil {
		stats.NodesTotal = gs.NodeCount
		stats.EdgesTotal = gs.EdgeCount
	}

	return stats
}

// RunSummarization explicitly runs service summaries with the configured client.
// Sync and watch never call this method; automatic work is queued by the CLI.
// It scopes summarization to groups affected by changed files.
func (idx *Indexer) RunSummarization(ctx context.Context) {
	if idx.autoSummarize && idx.llmClient != nil {
		idx.runSummarization(ctx, idx.ChangedFiles())
	}
}

// runSummarization queries all nodes, groups them by top-level directory,
// and uses the LLM to generate per-service summaries on demand.
// If changedFiles is non-nil, only groups containing changed files are summarized.
// Pass nil to summarize all groups (e.g., after a full index).
func (idx *Indexer) runSummarization(ctx context.Context, changedFiles []string) {
	if idx.verbose {
		idx.log("Running LLM-assisted summarization...")
	}

	allNodes, err := idx.store.QueryNodes(ctx, graph.NodeFilter{})
	if err != nil {
		idx.log("Summarization: failed to query nodes: %v", err)
		return
	}
	if len(allNodes) == 0 {
		return
	}

	var basePaths []string
	if idx.wcfg != nil {
		basePaths = idx.wcfg.Paths
	}

	// Compute affected groups from changed files.
	var affectedGroups map[string]struct{}
	if changedFiles != nil {
		affectedGroups = make(map[string]struct{})
		for _, fp := range changedFiles {
			parts := strings.SplitN(fp, string(filepath.Separator), 2)
			if len(parts) > 0 && parts[0] != "" {
				affectedGroups[parts[0]] = struct{}{}
			} else {
				affectedGroups["(root)"] = struct{}{}
			}
		}
	}

	summarizer := NewSummarizer(idx.llmClient, idx.store, idx.log, idx.verbose)

	// Summarize each top-level directory group as a "service".
	var sourceNodes []*graph.Node
	for _, n := range allNodes {
		if n.Properties["generated"] != "true" && (n.FilePath != "" || n.Package != "") {
			sourceNodes = append(sourceNodes, n)
		}
	}
	groups := GroupNodesByTopDir(sourceNodes, basePaths)
	for groupName, nodes := range groups {
		// Skip groups unaffected by changes (when scoping is active).
		if affectedGroups != nil {
			if _, ok := affectedGroups[groupName]; !ok {
				if idx.verbose {
					idx.log("  Skipping unchanged group: %s", groupName)
				}
				continue
			}
		}
		if idx.verbose {
			idx.log("  Summarizing group: %s (%d nodes)", groupName, len(nodes))
		}
		if err := summarizer.SummarizeService(ctx, groupName, nodes); err != nil {
			idx.log("Summarization of %s failed: %v", groupName, err)
		}
	}

	if idx.verbose {
		idx.log("Summarization complete.")
	}
}
