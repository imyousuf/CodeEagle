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
