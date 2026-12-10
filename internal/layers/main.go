package layers

import (
	"context"
	"fmt"
	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"os/exec"
	"strings"
)

// Main prepares an initial committed inventory. It never reads working-tree
// bytes; subsequent publications use Committed to prepare only the raw diff.
func (b *Builder) Main(ctx context.Context, root, scope, head string) (Manifest, error) {
	if err := b.validate(scope); err != nil {
		return Manifest{}, err
	}
	head, err := commit(ctx, root, head)
	if err != nil {
		return Manifest{}, err
	}
	m := b.manifest(scope, head, head)
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "--no-replace-objects", "ls-tree", "-r", "-z", head)
	cmd.Dir = root
	data, err := cmd.Output()
	if err != nil {
		return m, fmt.Errorf("list committed files: %w", err)
	}
	reader, err := gitutil.NewBlobReader(ctx, root)
	if err != nil {
		return m, err
	}
	defer reader.Close()
	for _, record := range strings.Split(string(data), "\x00") {
		if record == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return m, err
		}
		header, rel, ok := strings.Cut(record, "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 {
			return m, fmt.Errorf("invalid tree record")
		}
		if fields[1] != "blob" {
			continue
		}
		path, err := b.graphPath(rel)
		if err != nil {
			return m, err
		}
		p, version, config := b.Select(path)
		if p == nil {
			continue
		}
		f := File{RepositoryID: b.RepositoryID, Blob: fields[2], ParserVersion: version, ConfigHash: config}
		if _, _, err := b.Cache.ParseBlob(ctx, CacheKey(m.Metadata, path, f), p, reader); err != nil {
			if b.Failed != nil && ctx.Err() == nil {
				if prior, ok := b.Failed(path, err); ok {
					m.Files[path] = prior
					continue
				}
			}
			return m, err
		}
		m.Files[path] = f
	}
	return m, nil
}

// Paths prepares the given graph paths as they are at head, and nothing
// else. It retries files that failed to parse before without inventorying
// the whole tree again: a path absent at head is recorded as deleted.
func (b *Builder) Paths(ctx context.Context, root, scope, head string, paths []string) (Manifest, error) {
	if err := b.validate(scope); err != nil {
		return Manifest{}, err
	}
	head, err := commit(ctx, root, head)
	if err != nil {
		return Manifest{}, err
	}
	m := b.manifest(scope, head, head)
	if len(paths) == 0 {
		return m, nil
	}
	args := []string{"--no-optional-locks", "--no-replace-objects", "ls-tree", "-z", head, "--"}
	for _, p := range paths {
		rel := p
		if b.PathPrefix != "" {
			rel = strings.TrimPrefix(p, b.PathPrefix+"/")
		}
		args = append(args, rel)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = root
	data, err := cmd.Output()
	if err != nil {
		return m, fmt.Errorf("list retried files: %w", err)
	}
	reader, err := gitutil.NewBlobReader(ctx, root)
	if err != nil {
		return m, err
	}
	defer reader.Close()
	seen := make(map[string]bool, len(paths))
	for _, record := range strings.Split(string(data), "\x00") {
		if record == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return m, err
		}
		header, rel, ok := strings.Cut(record, "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 {
			return m, fmt.Errorf("invalid tree record")
		}
		if fields[1] != "blob" {
			continue
		}
		path, err := b.graphPath(rel)
		if err != nil {
			return m, err
		}
		seen[path] = true
		p, version, config := b.Select(path)
		if p == nil {
			m.Files[path] = File{Deleted: true}
			continue
		}
		f := File{RepositoryID: b.RepositoryID, Blob: fields[2], ParserVersion: version, ConfigHash: config}
		if _, _, err := b.Cache.ParseBlob(ctx, CacheKey(m.Metadata, path, f), p, reader); err != nil {
			if b.Failed != nil && ctx.Err() == nil {
				if prior, ok := b.Failed(path, err); ok {
					m.Files[path] = prior
					continue
				}
			}
			return m, err
		}
		m.Files[path] = f
	}
	for _, p := range paths {
		if !seen[p] {
			m.Files[p] = File{Deleted: true}
		}
	}
	return m, nil
}
