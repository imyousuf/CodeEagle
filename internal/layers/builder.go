package layers

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
	"github.com/imyousuf/CodeEagle/internal/parser"
)

// Select returns the parser and its version/config fingerprints. A nil parser
// skips unsupported paths. PathPrefix is the configured stable repository
// prefix, never a worktree basename. Builds prepare cache artifacts but do not
// publish a manifest until the caller invokes Store.Replace.
type Builder struct {
	Cache                    *parsecache.Cache
	RepositoryID, PathPrefix string
	Select                   func(string) (parser.Parser, string, string)
	// Failed optionally preserves a prior successful version (or masks a
	// first-seen path) while the caller records a durable retry. Storage and
	// cancellation errors must still fail the job.
	Failed func(string, error) (File, bool)
}

func (b *Builder) graphPath(p string) (string, error) {
	if p == "" || path.IsAbs(p) || path.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../") || strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("invalid repository path %q", p)
	}
	if b.PathPrefix == "" {
		return p, nil
	}
	return path.Join(b.PathPrefix, p), nil
}
func (b *Builder) manifest(scope, base, head string) Manifest {
	return Manifest{Metadata: Metadata{Scope: scope, RepositoryID: b.RepositoryID, BaseCommit: base, HeadCommit: head}, Files: map[string]File{}}
}
func (b *Builder) validate(scope string) error {
	if err := validScope(scope); err != nil {
		return err
	}
	if b.Cache == nil || b.Select == nil || b.RepositoryID == "" {
		return fmt.Errorf("layer builder requires cache, parser selector and repository identity")
	}
	return nil
}

// Resolve mutable refs once; both the diff and metadata use these immutable IDs.
func commit(ctx context.Context, root, ref string) (string, error) {
	c := exec.CommandContext(ctx, "git", "--no-optional-locks", "--no-replace-objects", "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	c.Dir = root
	out, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("resolve layer commit %q: %w", ref, err)
	}
	return strings.TrimSpace(string(out)), nil
}
func (b *Builder) Committed(ctx context.Context, root, scope, base, head string) (Manifest, error) {
	if err := b.validate(scope); err != nil {
		return Manifest{}, err
	}
	timingsOn := os.Getenv("CODEEAGLE_TIMINGS") == "1"
	started := time.Now()
	var err error
	base, err = commit(ctx, root, base)
	if err != nil {
		return Manifest{}, err
	}
	head, err = commit(ctx, root, head)
	if err != nil {
		return Manifest{}, err
	}
	m := b.manifest(scope, base, head)
	changes, err := gitutil.RawDiff(ctx, root, base, head)
	if err != nil {
		return m, err
	}
	diffDur := time.Since(started)
	parseStart := time.Now()
	var hits, misses int
	reader, err := gitutil.NewBlobReader(ctx, root)
	if err != nil {
		return m, err
	}
	defer reader.Close()
	// First mask old rename paths, then install destinations. This also
	// handles a rename whose old path is reused by another changed file.
	for _, c := range changes {
		if c.Status[0] == 'R' {
			old, err := b.graphPath(c.OldPath)
			if err != nil {
				return m, err
			}
			m.Files[old] = File{Deleted: true}
		}
	}
	type parseItem struct {
		path   string
		file   File
		parser parser.Parser
	}
	var items []parseItem
	for _, c := range changes {
		if err := ctx.Err(); err != nil {
			return m, err
		}
		p, err := b.graphPath(c.Path)
		if err != nil {
			return m, err
		}
		if c.NewMode == "000000" || c.NewMode == "160000" {
			m.Files[p] = File{Deleted: true}
			continue
		}
		pInst, version, config := b.Select(p)
		if pInst == nil {
			m.Files[p] = File{Deleted: true}
			continue
		}
		items = append(items, parseItem{
			path:   p,
			file:   File{Blob: c.NewOID, ParserVersion: version, ConfigHash: config},
			parser: pInst,
		})
	}
	type parseOutcome struct {
		hit bool
		err error
	}
	outcomes := make([]parseOutcome, len(items))
	workers := min(runtime.GOMAXPROCS(0), 8)
	if len(items) < 4 || workers <= 1 {
		for idx, item := range items {
			if err := ctx.Err(); err != nil {
				return m, err
			}
			_, hit, err := b.Cache.ParseBlob(ctx, CacheKey(m.Metadata, item.path, item.file), item.parser, reader)
			outcomes[idx] = parseOutcome{hit: hit, err: err}
			if err != nil && b.Failed == nil {
				return m, err
			}
		}
	} else {
		workCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		jobs := make(chan int, len(items))
		for idx := range items {
			jobs <- idx
		}
		close(jobs)
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer wg.Done()
				for idx := range jobs {
					if workCtx.Err() != nil {
						return
					}
					item := items[idx]
					_, hit, err := b.Cache.ParseBlob(workCtx, CacheKey(m.Metadata, item.path, item.file), item.parser, reader)
					outcomes[idx] = parseOutcome{hit: hit, err: err}
					if err != nil && b.Failed == nil {
						cancel()
						return
					}
				}
			}()
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return m, err
		}
	}
	for idx, item := range items {
		res := outcomes[idx]
		if res.err != nil {
			if b.Failed != nil && ctx.Err() == nil {
				if prior, ok := b.Failed(item.path, res.err); ok {
					m.Files[item.path] = prior
					continue
				}
			}
			return m, res.err
		}
		if res.hit {
			hits++
		} else {
			misses++
		}
		m.Files[item.path] = item.file
	}
	if timingsOn {
		fmt.Fprintf(os.Stderr, "layer build committed scope=%s files=%d diff=%dms parse=%dms cache_hits=%d cache_misses=%d total=%dms\n",
			scope, len(m.Files), diffDur.Milliseconds(), time.Since(parseStart).Milliseconds(), hits, misses, time.Since(started).Milliseconds())
	}
	return m, nil
}

// Dirty reads working-tree bytes, including staged/untracked files. For a
// staged deletion restored in the checkout, present bytes win over status D.
func (b *Builder) Dirty(ctx context.Context, root, scope, head string) (Manifest, error) {
	if err := b.validate(scope); err != nil {
		return Manifest{}, err
	}
	timingsOn := os.Getenv("CODEEAGLE_TIMINGS") == "1"
	started := time.Now()
	var err error
	head, err = commit(ctx, root, head)
	if err != nil {
		return Manifest{}, err
	}
	m := b.manifest(scope, head, head)
	changed, deleted, err := gitutil.GetWorkingTreeChanges(root)
	if err != nil {
		return m, err
	}
	diffDur := time.Since(started)
	parseStart := time.Now()
	var hits, misses int
	type dirtyItem struct {
		path    string
		abs     string
		parser  parser.Parser
		version string
		config  string
	}
	var items []dirtyItem
	seen := map[string]bool{}
	for _, rel := range append(changed, deleted...) {
		if seen[rel] {
			continue
		}
		seen[rel] = true
		if err := ctx.Err(); err != nil {
			return m, err
		}
		p, err := b.graphPath(rel)
		if err != nil {
			return m, err
		}
		abs := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Lstat(abs)
		if os.IsNotExist(err) {
			m.Files[p] = File{Deleted: true}
			continue
		}
		if err != nil {
			return m, err
		}
		if !info.Mode().IsRegular() {
			// A symlink or nested checkout has no content to parse; mask main's
			// version rather than fail, so it cannot keep the rest of the
			// worktree's edits out of the index.
			m.Files[p] = File{Deleted: true}
			continue
		}
		pInst, version, config := b.Select(p)
		if pInst == nil {
			m.Files[p] = File{Deleted: true}
			continue
		}
		items = append(items, dirtyItem{path: p, abs: abs, parser: pInst, version: version, config: config})
	}
	type dirtyOutcome struct {
		file File
		hit  bool
		err  error
	}
	outcomes := make([]dirtyOutcome, len(items))
	parseOne := func(workCtx context.Context, item dirtyItem) dirtyOutcome {
		data, err := os.ReadFile(item.abs)
		if err != nil {
			return dirtyOutcome{err: err}
		}
		hash := fmt.Sprintf("%x", sha256.Sum256(data))
		f := File{Blob: hash, ParserVersion: item.version, ConfigHash: item.config}
		_, hit, err := b.Cache.Parse(workCtx, CacheKey(m.Metadata, item.path, f), item.parser, data)
		return dirtyOutcome{file: f, hit: hit, err: err}
	}
	workers := min(runtime.GOMAXPROCS(0), 8)
	if len(items) < 4 || workers <= 1 {
		for idx, item := range items {
			if err := ctx.Err(); err != nil {
				return m, err
			}
			res := parseOne(ctx, item)
			outcomes[idx] = res
			if res.err != nil && b.Failed == nil {
				return m, res.err
			}
		}
	} else {
		workCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		jobs := make(chan int, len(items))
		for idx := range items {
			jobs <- idx
		}
		close(jobs)
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer wg.Done()
				for idx := range jobs {
					if workCtx.Err() != nil {
						return
					}
					res := parseOne(workCtx, items[idx])
					outcomes[idx] = res
					if res.err != nil && b.Failed == nil {
						cancel()
						return
					}
				}
			}()
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return m, err
		}
	}
	for idx, item := range items {
		res := outcomes[idx]
		if res.err != nil {
			if b.Failed != nil && ctx.Err() == nil {
				if prior, ok := b.Failed(item.path, res.err); ok {
					m.Files[item.path] = prior
					continue
				}
			}
			return m, res.err
		}
		if res.hit {
			hits++
		} else {
			misses++
		}
		m.Files[item.path] = res.file
	}
	if timingsOn {
		fmt.Fprintf(os.Stderr, "layer build dirty scope=%s files=%d diff=%dms parse=%dms cache_hits=%d cache_misses=%d total=%dms\n",
			scope, len(m.Files), diffDur.Milliseconds(), time.Since(parseStart).Milliseconds(), hits, misses, time.Since(started).Milliseconds())
	}
	return m, nil
}
