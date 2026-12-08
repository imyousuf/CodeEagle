package indexer

import (
	"context"
	"errors"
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
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/watcher"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

const syncStateFile = "sync.state"

// hashEntry tracks a canonical node for a given content hash during sync.
type hashEntry struct {
	canonicalNodeID string
	mimeType        string
}

// SyncFiles performs an incremental (or full) sync of the given paths.
// For git repositories, it uses commit-based diffing. For non-git directories,
// it compares file modification times. The branch parameter controls which
// branch state to use for git-aware sync tracking.
func SyncFiles(ctx context.Context, idx *Indexer, paths []string, configDir string, full bool, branch string) error {
	statePath := filepath.Join(configDir, syncStateFile)
	state, err := LoadSyncState(statePath)
	if err != nil {
		return fmt.Errorf("load sync state: %w", err)
	}

	// Migrate legacy flat state to branch-aware on first load.
	state.MigrateLegacy(branch)

	// Auto-backpop UpdatedAt for existing nodes that lack it.
	if !state.UpdatedAtBackpopDone {
		count, err := BackpopUpdatedAt(ctx, idx.Store(), paths, idx.log)
		if err != nil {
			idx.log("Warning: UpdatedAt backpop: %v", err)
		} else {
			if count > 0 {
				idx.log("Backpopulated UpdatedAt for %d file nodes", count)
			}
			state.UpdatedAtBackpopDone = true
			_ = state.Save(statePath)
		}
	}

	// Auto-backpop content_hash for existing nodes that lack it.
	if !state.ContentHashBackpopDone {
		count, err := BackpopContentHash(ctx, idx.Store(), paths, idx.log)
		if err != nil {
			idx.log("Warning: content_hash backpop: %v", err)
		} else {
			if count > 0 {
				idx.log("Backpopulated content_hash for %d file nodes", count)
			}
			state.ContentHashBackpopDone = true
			_ = state.Save(statePath)
		}
	}

	// Bring markdown indexed before sections carried their text up to date.
	if bs := state.GetBranchState(branch); bs.MarkdownSectionsVersion < MarkdownSectionsVersion && idx.storesMarkdownText() {
		count, err := BackpopMarkdownSections(ctx, idx, paths)
		if err != nil {
			idx.log("Warning: markdown sections backfill: %v", err)
		} else {
			if count > 0 {
				idx.log("Backfilled section text for %d markdown files", count)
			}
			bs.MarkdownSectionsVersion = MarkdownSectionsVersion
			_ = state.Save(statePath)
		}
	}

	// Bring prose documents indexed before their text was kept in sections
	// up to date, a bounded share per sync.
	if bs := state.GetBranchState(branch); bs.DocumentSectionsVersion < DocumentSectionsVersion {
		count, next, err := BackpopDocumentSections(ctx, idx, paths, bs.DocumentSectionsResume)
		if err != nil {
			idx.log("Warning: document sections backfill: %v", err)
		} else {
			if count > 0 {
				more := ""
				if next != "" {
					more = "; more on the next sync"
				}
				idx.log("Backfilled sections for %d documents%s", count, more)
			}
			bs.DocumentSectionsResume = next
			if next == "" {
				bs.DocumentSectionsVersion = DocumentSectionsVersion
			}
			_ = state.Save(statePath)
		}
	}

	for _, repoPath := range paths {
		if IsGitRepo(repoPath) {
			if err := syncGitRepo(ctx, idx, repoPath, state, full, branch); err != nil {
				return fmt.Errorf("sync git repo %s: %w", repoPath, err)
			}
		} else {
			if err := syncDirectory(ctx, idx, repoPath, full); err != nil {
				return fmt.Errorf("sync directory %s: %w", repoPath, err)
			}
		}
	}

	if err := state.Save(statePath); err != nil {
		return fmt.Errorf("save sync state: %w", err)
	}

	return nil
}

// IsGitRepo checks if the given path has a .git directory.
func IsGitRepo(path string) bool {
	info, err := os.Stat(filepath.Join(path, ".git"))
	return err == nil && (info.IsDir() || info.Mode().IsRegular())
}

// syncGitRepo performs git-aware sync for a repository.
func syncGitRepo(ctx context.Context, idx *Indexer, repoPath string, state *SyncState, full bool, branch string) error {
	identity, err := gitutil.ResolveIdentity(repoPath)
	if err != nil {
		return err
	}
	currentHEAD, err := gitutil.GetCurrentHEAD(repoPath)
	if err != nil {
		return fmt.Errorf("get HEAD: %w", err)
	}

	bs := state.GetBranchState(branch)
	bs.RepositoryID = identity.RepositoryID
	idx.mu.Lock()
	errorsBefore := len(idx.errors)
	idx.mu.Unlock()
	var failures []error

	if bs.LastCommit == "" || full {
		// Full re-index.
		if idx.verbose {
			idx.log("Full index of %s (HEAD: %s, branch: %s)", repoPath, currentHEAD[:min(12, len(currentHEAD))], branch)
		}
		if err := idx.IndexDirectory(ctx, repoPath); err != nil {
			return err
		}
	} else if bs.LastCommit == currentHEAD {
		// HEAD has not moved, but the working tree may still have changed.
		// Skipping here was wrong: a file is usually written long before it
		// is committed, and often never is, so an index that only moves with
		// HEAD is stale for exactly as long as someone is working. It also
		// made the worker useless on git-backed projects -- it fires on a
		// file event, and every sync it triggered did nothing.
	} else {
		// Diff-aware incremental sync.
		added, modified, deleted, err := gitutil.GetChangedFilesSince(repoPath, bs.LastCommit)
		if err != nil {
			// If diff fails (e.g. force push), fall back to full index.
			if idx.verbose {
				idx.log("Diff failed (%v), falling back to full index of %s", err, repoPath)
			}
			if err := idx.IndexDirectory(ctx, repoPath); err != nil {
				return err
			}
		} else {
			if idx.verbose {
				idx.log("Incremental sync of %s: %d added, %d modified, %d deleted",
					repoPath, len(added), len(modified), len(deleted))
			}

			// Delete nodes for deleted files.
			// Git diff returns relative paths — use them directly since the graph
			// now stores relative paths.
			for _, relPath := range deleted {
				if err := idx.Store().DeleteByFile(ctx, idx.toRelativePath(filepath.Join(repoPath, relPath))); err != nil {
					idx.log("Warning: delete by file %s: %v", relPath, err)
					failures = append(failures, err)
				}
			}

			// Re-index added and modified files with current sync time.
			syncTime := time.Now()
			for _, relPath := range append(added, modified...) {
				absPath := filepath.Join(repoPath, relPath)
				// A changed file the configuration leaves out is not indexed
				// because it was committed: the walk of a full index skips
				// it, and a diff must agree.
				if idx.matcher.MatchFile(absPath) {
					continue
				}
				if err := idx.IndexFileWithTimestamp(ctx, absPath, syncTime); err != nil {
					idx.log("Warning: index file %s: %v", absPath, err)
					failures = append(failures, err)
				}
			}
		}
	}

	if err := syncWorkingTree(ctx, idx, repoPath, bs.WorkingTreePaths...); err != nil {
		return err
	}
	changed, deleted, err := gitutil.GetWorkingTreeChanges(repoPath)
	if err != nil {
		return err
	}
	idx.mu.Lock()
	errorsAfter := len(idx.errors)
	idx.mu.Unlock()
	if errorsAfter > errorsBefore {
		failures = append(failures, fmt.Errorf("%d files failed indexing", errorsAfter-errorsBefore))
	}
	if err := errors.Join(failures...); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	bs.LastCommit = currentHEAD
	bs.WorkingTreePaths = append(changed, deleted...)
	bs.Timestamp = time.Now()
	return nil
}

// syncWorkingTree indexes files that differ from HEAD: modified, staged and
// untracked, and removes the nodes of ones that are gone.
//
// Deliberately not gated on mtime. The non-git path compares mtime against
// what the database recorded, but here git has already told us precisely what
// differs, and re-reading a handful of named files costs less than the walk
// that answering the same question by mtime would need.
func syncWorkingTree(ctx context.Context, idx *Indexer, repoPath string, previous ...string) error {
	changed, deleted, err := gitutil.GetWorkingTreeChanges(repoPath)
	if err != nil {
		return fmt.Errorf("read working tree of %s: %w", repoPath, err)
	}
	changed = append(changed, previous...)
	if len(changed) == 0 && len(deleted) == 0 {
		if idx.verbose {
			idx.log("Nothing changed in %s since the last sync", repoPath)
		}
		return nil
	}

	if idx.verbose || idx.showProgress {
		idx.log("Working tree of %s: %d changed, %d deleted", repoPath, len(changed), len(deleted))
	}

	for _, relPath := range deleted {
		if err := idx.Store().DeleteByFile(ctx, idx.toRelativePath(filepath.Join(repoPath, relPath))); err != nil {
			return fmt.Errorf("delete by file %s: %w", relPath, err)
		}
	}

	syncTime := time.Now()
	seen := map[string]bool{}
	for _, relPath := range changed {
		if seen[relPath] {
			continue
		}
		seen[relPath] = true
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		absPath := filepath.Join(repoPath, relPath)
		// git reports a path that may since have been removed again, and a
		// directory when a whole tree is untracked; neither is indexable.
		info, err := os.Stat(absPath)
		if os.IsNotExist(err) {
			if err := idx.Store().DeleteByFile(ctx, idx.toRelativePath(absPath)); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if info.IsDir() || idx.matcher.MatchFile(absPath) {
			continue
		}
		if err := idx.IndexFileWithTimestamp(ctx, absPath, syncTime); err != nil {
			return fmt.Errorf("index file %s: %w", absPath, err)
		}
	}
	return nil
}

// underAny reports whether a path lies beneath one of the given prefixes.
func underAny(path string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// walkResult holds a file discovered during parallel directory walk.
type walkResult struct {
	absPath string
	modTime time.Time
}

// syncWork represents a file that needs to be indexed during directory sync.
type syncWork struct {
	absPath string
	relPath string
	modTime time.Time
}

// parallelWalkDir concurrently walks a directory tree, returning all non-excluded
// regular files with their modification times. Uses os.ReadDir for directory
// listing (no stat per entry) and bounded goroutines for subdirectory traversal.
// This is significantly faster than filepath.Walk on high-latency filesystems
// (e.g., SSHFS) because stat() calls are parallelized across directories.
// It also reports the directories it could not read. A caller that treats
// "not seen on disk" as "deleted from disk" must not apply that to a subtree
// it was never able to look at.
func parallelWalkDir(ctx context.Context, root string, matcher *watcher.GitIgnoreMatcher, numWorkers int) ([]walkResult, []string, error) {
	var (
		mu         sync.Mutex
		results    []walkResult
		unreadable []string
		wg         sync.WaitGroup
		sem        = make(chan struct{}, numWorkers)
		walkErr    error
		errOnce    sync.Once
	)

	var walkDir func(dir string)
	walkDir = func(dir string) {
		defer wg.Done()

		// Check context cancellation.
		select {
		case <-ctx.Done():
			errOnce.Do(func() { walkErr = ctx.Err() })
			return
		default:
		}

		entries, err := os.ReadDir(dir)
		if err != nil {
			// Remember it rather than passing over it silently: a mount that
			// dropped or a directory owned by someone else is indistinguishable
			// here from one whose files were all deleted.
			mu.Lock()
			unreadable = append(unreadable, dir)
			mu.Unlock()
			return
		}

		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())

			if entry.IsDir() {
				if matcher.Match(path) {
					continue // skip excluded directory
				}
				wg.Add(1)
				select {
				case sem <- struct{}{}:
					go func() {
						defer func() { <-sem }()
						walkDir(path)
					}()
				default:
					// All workers busy — process inline to prevent deadlock.
					walkDir(path)
				}
				continue
			}

			// Regular file — skip excluded, and what the repository's
			// include patterns leave out.
			if matcher.MatchFile(path) {
				continue
			}

			info, err := entry.Info() // stat()
			if err != nil {
				continue
			}

			mu.Lock()
			results = append(results, walkResult{absPath: path, modTime: info.ModTime()})
			mu.Unlock()
		}
	}

	wg.Add(1)
	sem <- struct{}{}
	go func() {
		defer func() { <-sem }()
		walkDir(root)
	}()
	wg.Wait()

	return results, unreadable, walkErr
}

// syncDirectory performs mtime-based sync for a non-git directory.
// Uses the DB as the single source of truth — no sync state file needed.
// File paths are basename-prefixed (e.g., "Pictures/a.jpg") for unique
// identity across directories.
//
// The sync operates in four phases:
//  1. Parallel walk — discover all files + mtimes concurrently (fast on SSHFS)
//  2. Filter — skip unchanged files (DB timestamp match) and non-parseable files
//  3. Index — process changed files sequentially with content-hash dedup
//  4. Cleanup — remove DB nodes for files deleted from disk (basename-scoped)
func syncDirectory(ctx context.Context, idx *Indexer, dirPath string, full bool) error {
	if full {
		if idx.verbose {
			idx.log("Full index of %s (non-git)", dirPath)
		}
		return idx.IndexDirectory(ctx, dirPath)
	}

	// Batch-load all indexed file state from the DB into memory.
	// A single scan provides timestamps for skip decisions and content
	// hashes for duplicate detection — no sync state file needed.
	dbState := loadIndexedFileState(ctx, idx.Store())
	indexedTimes := dbState.times
	if idx.verbose {
		idx.log("Loaded %d indexed file timestamps from DB", len(indexedTimes))
	}

	// Build in-memory hash index from existing DB content hashes for dedup.
	hashIndex := make(map[string]*hashEntry)
	for relPath, hash := range dbState.hashes {
		if _, exists := hashIndex[hash]; !exists {
			fileName := filepath.Base(relPath)
			nodeID := graph.NewNodeID(string(graph.NodeDocument), relPath, fileName)
			hashIndex[hash] = &hashEntry{
				canonicalNodeID: nodeID,
				mimeType:        detectMIMEType(relPath),
			}
		}
	}

	// ── Phase 1: Parallel walk ─────────────────────────────────────────
	numWorkers := runtime.NumCPU()
	if numWorkers > 8 {
		numWorkers = 8
	}
	if idx.verbose {
		idx.log("Scanning %s with %d workers...", dirPath, numWorkers)
	}

	walkResults, unreadableDirs, err := parallelWalkDir(ctx, dirPath, idx.matcher, numWorkers)
	if err != nil {
		return err
	}
	if len(unreadableDirs) > 0 {
		idx.log("Warning: %d directories could not be read; their files are left "+
			"in the graph rather than treated as deleted (first: %s)",
			len(unreadableDirs), unreadableDirs[0])
	}

	if idx.verbose {
		idx.log("Scan complete: %d files found", len(walkResults))
	}

	// ── Phase 2: Filter ────────────────────────────────────────────────
	existing := make(map[string]struct{}, len(walkResults))
	var toIndex []syncWork

	for _, wr := range walkResults {
		relPath := idx.toRelativePath(wr.absPath)
		existing[relPath] = struct{}{}

		// Skip if no parser registered for this file type.
		if _, hasParser := idx.registry.ParserForFile(wr.absPath); !hasParser {
			continue
		}

		// Skip if DB has matching or newer timestamp — file hasn't changed.
		if dbTime, inDB := indexedTimes[relPath]; inDB && !wr.modTime.After(dbTime) {
			continue
		}

		toIndex = append(toIndex, syncWork{absPath: wr.absPath, relPath: relPath, modTime: wr.modTime})
	}

	if idx.verbose || idx.showProgress {
		idx.log("Sync %s: %d files to index out of %d total", dirPath, len(toIndex), len(walkResults))
	}

	// ── Phase 3: Index (sequential) ────────────────────────────────────
	var progress *syncProgress
	if idx.showProgress && len(toIndex) > 0 {
		progress = newSyncProgress(len(toIndex), "index", idx.log)
	}

	duplicatesSkipped := 0
	const gcInterval = 50
	filesSinceLastGC := 0

	for _, w := range toIndex {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		indexed, hash := syncIndexFile(ctx, idx, w.absPath, w.relPath, w.modTime, hashIndex)

		if !indexed && hash != "" {
			duplicatesSkipped++
		}

		if progress != nil {
			progress.tick(indexed)
		}

		// Periodically force GC to reclaim large image pixel buffers.
		if indexed {
			filesSinceLastGC++
			if filesSinceLastGC >= gcInterval {
				runtime.GC()
				debug.FreeOSMemory()
				filesSinceLastGC = 0
			}
		}
	}

	if duplicatesSkipped > 0 && idx.showProgress {
		idx.log("Sync %s: %d duplicate files detected (skipped full parsing)", dirPath, duplicatesSkipped)
	}

	// ── Phase 4: Cleanup deleted files ────────────────────────────────
	// Diff walked files against DB entries scoped to this directory's basename.
	// Only basename-scoped paths are checked, preventing cross-directory deletion.
	basename := filepath.Base(dirPath)
	prefix := basename + "/"

	// A subtree that could not be read contributed no files, so every node
	// under it looks deleted. Leaving stale nodes behind is recoverable; a
	// dropped mount erasing the graph for everything below it is not.
	skipPrefixes := make([]string, 0, len(unreadableDirs))
	for _, dir := range unreadableDirs {
		skipPrefixes = append(skipPrefixes, idx.toRelativePath(dir)+"/")
	}

	deletedCount := 0
	for dbPath := range indexedTimes {
		if !strings.HasPrefix(dbPath, prefix) {
			continue
		}
		if underAny(dbPath, skipPrefixes) {
			continue
		}
		if _, stillExists := existing[dbPath]; !stillExists {
			if idx.verbose {
				idx.log("Removing deleted file: %s", dbPath)
			}
			if err := idx.Store().DeleteByFile(ctx, dbPath); err != nil {
				idx.log("Warning: delete %s: %v", dbPath, err)
			}
			deletedCount++
		}
	}
	// A directory's node goes only when the directory itself is gone.
	for dbPath := range dbState.dirs {
		if !strings.HasPrefix(dbPath, prefix) || underAny(dbPath, skipPrefixes) {
			continue
		}
		abs := filepath.Join(filepath.Dir(dirPath), filepath.FromSlash(dbPath))
		if info, err := os.Stat(abs); err == nil && info.IsDir() {
			continue
		} else if err != nil && !os.IsNotExist(err) {
			continue // unreadable is not gone
		}
		if err := idx.Store().DeleteByFile(ctx, dbPath); err != nil {
			idx.log("Warning: delete %s: %v", dbPath, err)
		}
		deletedCount++
	}
	if deletedCount > 0 {
		idx.log("Removed %d deleted file nodes from %s", deletedCount, dirPath)
	}

	return nil
}

// syncIndexFile handles indexing a single file during directory sync, with
// content-hash-based duplicate detection. Returns (didFullIndex, contentHash).
// If the file is a duplicate of an already-indexed generic file, it creates
// a minimal node + DuplicateOf edge and returns (false, hash).
// For code files (non-generic parser), duplicates still get full indexing.
func syncIndexFile(ctx context.Context, idx *Indexer, absPath, relPath string, modTime time.Time, hashIndex map[string]*hashEntry) (bool, string) {
	// Check if this file would be handled by the generic parser (images, docs).
	// Only generic files get duplicate-skip optimization; code files always
	// get full parsing since their nodes depend on path context.
	p, hasParser := idx.registry.ParserForFile(absPath)
	if !hasParser {
		return false, "" // no parser at all
	}

	// Pre-read skip: avoid expensive os.ReadFile for files the parser would skip
	// (e.g., unknown binary formats like .CR3, .NEF in the generic parser).
	if skipper, ok := p.(parser.FileSkipper); ok && skipper.ShouldSkipFile(absPath) {
		return false, ""
	}

	isGeneric := p.Language() == "generic"

	// For generic files, compute hash via streaming (O(1) memory) to check
	// for duplicates BEFORE reading the full file content into memory.
	// This prevents OOM when syncing directories with many large files.
	if isGeneric {
		hash, err := computeContentHashFromFile(absPath)
		if err != nil {
			idx.log("Warning: hash file %s: %v", absPath, err)
			return false, ""
		}

		mimeType := detectMIMEType(relPath)

		// Check if we've already seen this content hash.
		if entry, exists := hashIndex[hash]; exists {
			// Duplicate! Create minimal node + DuplicateOf edge.
			// No need to read file content — saves significant memory.
			if err := idx.IndexDuplicateFile(ctx, absPath, modTime, hash, mimeType, entry.canonicalNodeID); err != nil {
				idx.log("Warning: index duplicate %s: %v", absPath, err)
			}
			return false, hash
		}

		// First occurrence — read content for full parsing.
		content, err := os.ReadFile(absPath)
		if err != nil {
			idx.log("Warning: read file %s: %v", absPath, err)
			return false, ""
		}

		if err := idx.IndexFileWithContent(ctx, absPath, content, hash, modTime); err != nil {
			idx.log("Warning: index file %s: %v", absPath, err)
		}

		// Register in hash index for future duplicates.
		fileName := filepath.Base(relPath)
		nodeID := graph.NewNodeID(string(graph.NodeDocument), relPath, fileName)
		hashIndex[hash] = &hashEntry{
			canonicalNodeID: nodeID,
			mimeType:        mimeType,
		}
		return true, hash
	}

	// Non-generic (code) file — always do full indexing.
	if err := idx.IndexFileWithTimestamp(ctx, absPath, modTime); err != nil {
		idx.log("Warning: index file %s: %v", absPath, err)
	}
	return true, ""
}

// AutoImportIfNeeded checks if the export file has been updated since the last import
// and imports it into the store if needed.
func AutoImportIfNeeded(ctx context.Context, store *embedded.BranchStore, exportFilePath string, state *SyncState, logFn func(format string, args ...any)) error {
	info, err := os.Stat(exportFilePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // no export file, nothing to import
		}
		return fmt.Errorf("stat export file: %w", err)
	}

	exportMtime := info.ModTime()
	if !state.LastImportTime.IsZero() && !exportMtime.After(state.LastImportTime) {
		return nil // export hasn't changed since last import
	}

	// Read the export branch.
	f, err := os.Open(exportFilePath)
	if err != nil {
		return fmt.Errorf("open export file: %w", err)
	}

	exportBranch, err := embedded.ReadExportBranch(f)
	f.Close()
	if err != nil {
		return fmt.Errorf("read export branch: %w", err)
	}

	// Re-open for actual import.
	f, err = os.Open(exportFilePath)
	if err != nil {
		return fmt.Errorf("open export file for import: %w", err)
	}
	defer f.Close()

	targetBranch := exportBranch
	if targetBranch == "" {
		targetBranch = "main" // legacy exports assumed to be main
	}

	if logFn != nil {
		logFn("Auto-importing export file into branch %q", targetBranch)
	}

	if _, err := store.ImportIntoBranch(ctx, f, targetBranch); err != nil {
		return fmt.Errorf("import into branch %s: %w", targetBranch, err)
	}

	state.LastImportTime = time.Now()
	return nil
}

// CleanupStaleBranches removes graph data for branches that no longer exist in git.
func CleanupStaleBranches(ctx context.Context, store *embedded.BranchStore, repoPath string, state *SyncState, logFn func(format string, args ...any)) error {
	if !IsGitRepo(repoPath) {
		return nil
	}
	identity, err := gitutil.ResolveIdentity(repoPath)
	if err != nil {
		return err
	}
	branches, err := gitutil.ListLocalBranches(repoPath)
	if err != nil {
		return fmt.Errorf("list local branches: %w", err)
	}

	existing := make(map[string]struct{}, len(branches))
	for _, b := range branches {
		existing[b] = struct{}{}
	}
	// Always keep "default" (used by NewStore backward-compat wrapper).
	existing["default"] = struct{}{}
	live, err := gitutil.LiveWorktreeScopes(repoPath)
	if err != nil {
		return err
	}
	for scope := range live {
		existing[scope] = struct{}{}
	}
	var cleaned []string
	// One-time adoption of databases created before scopes were registered.
	if !state.ScopeRegistryReady {
		scopes, err := store.ListBranches()
		if err != nil {
			return err
		}
		for _, scope := range scopes {
			state.GetBranchState(scope)
		}
		state.ScopeRegistryReady = true
	}
	// State is the scope registry: never scan every node to discover scopes
	// during sync. Legacy orphan scopes are left to explicit maintenance.
	for branch, bs := range state.BranchStates {
		if err := ctx.Err(); err != nil {
			return err
		}
		if bs.RepositoryID != "" && bs.RepositoryID != identity.RepositoryID {
			continue
		}
		if embedded.IsReservedScope(branch) && !strings.HasPrefix(branch, "@d/"+identity.RepositoryID+"/") && !strings.HasPrefix(branch, "@w/"+identity.RepositoryID+"/") {
			continue
		}
		if _, ok := existing[branch]; !ok {
			if logFn != nil {
				logFn("Cleaning up stale branch data: %s", branch)
			}
			if err := store.DeleteByBranch(branch); err != nil {
				return fmt.Errorf("delete branch %s: %w", branch, err)
			}
			cleaned = append(cleaned, branch)
			delete(state.BranchStates, branch)
		}
	}

	if logFn != nil && len(cleaned) > 0 {
		logFn("Cleaned up %d stale branches", len(cleaned))
	}

	return nil
}
