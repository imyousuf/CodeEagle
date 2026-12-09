package codeverbs

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/gitutil"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func init() {
	register("def", "Show definitions, signatures and optionally an unambiguous source body", handler("def", define))
}
func define(ctx context.Context, s graph.Store, nodes []*graph.Node, r Request, name string) (Entry, error) {
	found := definitions(nodes, name, r.In)
	entry := Entry{Target: name, Total: len(found), Files: nodeFiles(found)}
	entry.Omitted = max(0, len(found)-r.Limit)
	entry.Truncated = entry.Omitted > 0
	for _, n := range found[:min(len(found), r.Limit)] {
		d := Definition{Node: n, Doc: firstLine(n.DocComment)}
		if r.Body && len(found) == 1 {
			body, err := source(ctx, nodes, n)
			if err != nil {
				d.SourceError = err.Error()
			} else {
				lines := strings.Split(strings.TrimSuffix(string(body), "\n"), "\n")
				if n.Line < 1 || n.EndLine < n.Line || n.EndLine > len(lines) {
					d.SourceError = "indexed source range unavailable; retry with --fresh"
				} else {
					for line := n.Line; line <= n.EndLine; line++ {
						if n.EndLine-n.Line+1 > 80 && line >= n.Line+40 && line <= n.EndLine-40 {
							d.BodyTruncated = true
							d.BodyOmitted++
							continue
						}
						d.Body = append(d.Body, SourceLine{line, lines[line-1]})
					}
				}
			}
		}
		entry.Definitions = append(entry.Definitions, d)
	}
	return entry, nil
}
func source(ctx context.Context, nodes []*graph.Node, n *graph.Node) ([]byte, error) {
	v, _ := ctx.Value(viewKey{}).(View)
	expected := ""
	for _, f := range nodes {
		if f.FilePath == n.FilePath && (f.Type == graph.NodeFile || f.Type == graph.NodeTestFile) {
			expected = f.Properties[graph.PropContentHash]
			break
		}
	}
	for _, root := range v.Roots {
		paths := []string{n.FilePath}
		if filepath.IsAbs(n.FilePath) {
			rel, e := filepath.Rel(root, n.FilePath)
			if e != nil {
				continue
			}
			paths = []string{rel}
		}
		main, e := gitutil.MainWorktreeRoot(root)
		if e == nil {
			prefix := filepath.Base(main) + "/"
			if strings.HasPrefix(n.FilePath, prefix) {
				paths = append(paths, strings.TrimPrefix(n.FilePath, prefix))
			}
		}
		for _, path := range paths {
			if path == ".." || filepath.IsAbs(path) || strings.HasPrefix(filepath.Clean(path), ".."+string(filepath.Separator)) {
				continue
			}
			var data []byte
			var err error
			if v.Branch != "" {
				data, err = exec.CommandContext(ctx, "git", "-C", root, "show", v.Branch+":"+filepath.ToSlash(path)).Output()
			} else {
				full, e := filepath.EvalSymlinks(filepath.Join(root, path))
				if e != nil {
					continue
				}
				base, e := filepath.EvalSymlinks(root)
				if e != nil {
					continue
				}
				rel, e := filepath.Rel(base, full)
				if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					continue
				}
				data, err = os.ReadFile(full)
			}
			if err != nil {
				continue
			}
			if expected == "" {
				return nil, fmt.Errorf("indexed file hash unavailable; retry with --fresh")
			}
			if !matchesHash(data, expected) {
				return nil, fmt.Errorf("source differs from indexed view; retry with --fresh")
			}
			return data, nil
		}
	}
	return nil, fmt.Errorf("source unavailable in selected repository view")
}

// Layered files use Git object IDs or raw dirty-content hashes; older indexes
// use the schema's sha256: prefix. Verify all supported representations.
func matchesHash(data []byte, expected string) bool {
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	if expected == digest || expected == "sha256:"+digest {
		return true
	}
	object := append([]byte(fmt.Sprintf("blob %d\x00", len(data))), data...)
	return expected == fmt.Sprintf("%x", sha1.Sum(object)) || expected == fmt.Sprintf("%x", sha256.Sum256(object))
}
