package answer

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// lineCache reads each working-tree file at most once per Render. A missing
// file, a path outside the roots, or a short file leaves the excerpt empty.
// Committed views are the daemon's concern; this reads the working tree.
type lineCache struct {
	roots []string
	files map[string][]string
}

func (c *lineCache) get(file string, line int) string {
	if c == nil || line < 1 || file == "" || len(c.roots) == 0 {
		return ""
	}
	abs, ok := readable(c.roots, file)
	if !ok {
		return ""
	}
	lines, known := c.files[abs]
	if !known {
		lines = readLines(abs)
		if c.files == nil {
			c.files = map[string][]string{}
		}
		c.files[abs] = lines
	}
	if line > len(lines) {
		return ""
	}
	return lines[line-1]
}

func readable(roots []string, file string) (string, bool) {
	file = filepath.Clean(file)
	if filepath.IsAbs(file) {
		for _, root := range roots {
			if within(root, file) {
				return file, true
			}
		}
		return "", false
	}
	slash := filepath.ToSlash(file)
	if slash == ".." || strings.HasPrefix(slash, "../") {
		return "", false
	}
	var first string
	for _, root := range roots {
		candidate := filepath.Join(filepath.Clean(root), file)
		if !within(root, candidate) {
			continue
		}
		if first == "" {
			first = candidate
		}
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() {
			return candidate, true
		}
	}
	if first != "" {
		return first, true
	}
	return "", false
}

func within(root, abs string) bool {
	root = filepath.Clean(root)
	abs = filepath.Clean(abs)
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func displayPath(file string, roots []string) string {
	if file == "" {
		return ""
	}
	cleaned := filepath.Clean(file)
	if filepath.IsAbs(cleaned) {
		for _, root := range roots {
			if !within(root, cleaned) {
				continue
			}
			rel, err := filepath.Rel(filepath.Clean(root), cleaned)
			if err == nil {
				return filepath.ToSlash(rel)
			}
		}
	}
	return filepath.ToSlash(cleaned)
}

func readLines(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return nil
	}
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		// Call sites past this are not given a source line. The cap keeps
		// one render from reading a generated file into memory.
		if len(lines) >= 20000 {
			break
		}
	}
	if sc.Err() != nil && len(lines) == 0 {
		return nil
	}
	return lines
}
