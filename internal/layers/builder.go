package layers

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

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
		parser, version, config := b.Select(p)
		if parser == nil {
			m.Files[p] = File{Deleted: true}
			continue
		}
		f := File{Blob: c.NewOID, ParserVersion: version, ConfigHash: config}
		if _, _, err := b.Cache.ParseBlob(ctx, CacheKey(m.Metadata, p, f), parser, reader); err != nil {
			if b.Failed != nil && ctx.Err() == nil {
				if prior, ok := b.Failed(p, err); ok {
					m.Files[p] = prior
					continue
				}
			}
			return m, err
		}
		m.Files[p] = f
	}
	return m, nil
}

// Dirty reads working-tree bytes, including staged/untracked files. For a
// staged deletion restored in the checkout, present bytes win over status D.
func (b *Builder) Dirty(ctx context.Context, root, scope, head string) (Manifest, error) {
	if err := b.validate(scope); err != nil {
		return Manifest{}, err
	}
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
		parser, version, config := b.Select(p)
		if parser == nil {
			m.Files[p] = File{Deleted: true}
			continue
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			return m, err
		}
		hash := fmt.Sprintf("%x", sha256.Sum256(data))
		f := File{Blob: hash, ParserVersion: version, ConfigHash: config}
		if _, _, err := b.Cache.Parse(ctx, CacheKey(m.Metadata, p, f), parser, data); err != nil {
			if b.Failed != nil && ctx.Err() == nil {
				if prior, ok := b.Failed(p, err); ok {
					m.Files[p] = prior
					continue
				}
			}
			return m, err
		}
		m.Files[p] = f
	}
	return m, nil
}
