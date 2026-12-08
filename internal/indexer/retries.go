package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func (idx *Indexer) recordFileOutcome(path string, err error) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if err == nil {
		delete(idx.fileFailures, path)
		return
	}
	if idx.fileFailures == nil {
		idx.fileFailures = map[string]error{}
	}
	idx.fileFailures[path] = err
}
func (idx *Indexer) warnFileFailure(path string, err error) {
	idx.recordFileOutcome(path, err)
	idx.mu.Lock()
	idx.errors = append(idx.errors, fmt.Sprintf("%s: %v", path, err))
	idx.mu.Unlock()
	idx.log("Warning: index file %s: %v", path, err)
}

// syncGitPath treats indexing/deletion failures as per-file work. Context
// cancellation remains fatal. All paths, including retries, honor exclusions.
func syncGitPath(ctx context.Context, idx *Indexer, root, rel string, attempted map[string]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	abs := filepath.Join(root, rel)
	key := idx.toRelativePath(abs)
	if attempted[key] {
		return nil
	}
	attempted[key] = true
	if idx.matcher.MatchFile(abs) {
		idx.recordFileOutcome(abs, nil)
		return nil
	}
	info, err := os.Stat(abs)
	if os.IsNotExist(err) {
		err = idx.Store().DeleteByFile(ctx, key)
		if err != nil {
			idx.warnFileFailure(abs, err)
		} else {
			idx.recordFileOutcome(abs, nil)
		}
		return ctx.Err()
	}
	if err != nil {
		idx.warnFileFailure(abs, err)
		return ctx.Err()
	}
	if info.IsDir() {
		idx.recordFileOutcome(abs, nil)
		return nil
	}
	if err := idx.IndexFileWithTimestamp(ctx, abs, time.Now()); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		idx.warnFileFailure(abs, err)
	}
	return ctx.Err()
}

// Git full walks already attempted every supported file. Avoid parsing dirty
// files (especially failed ones) twice when replaying the working-tree diff.
func markWalkAttempts(idx *Indexer, attempted map[string]bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	for path := range idx.changedFiles {
		attempted[path] = true
	}
	for abs := range idx.fileFailures {
		attempted[idx.toRelativePath(abs)] = true
	}
}
func repositoryRetryPaths(idx *Indexer, root string) []string {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	var out []string
	for abs := range idx.fileFailures {
		rel, err := filepath.Rel(root, abs)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			out = append(out, filepath.ToSlash(rel))
		}
	}
	sort.Strings(out)
	return out
}
