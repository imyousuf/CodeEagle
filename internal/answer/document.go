package answer

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode/utf8"
)

// Document is a transport-neutral answer with verb-specific blocks. Files is
// the complete returned file set, including results omitted by a query limit.
type Document struct {
	Title   string   `json:"title"`
	Blocks  []Block  `json:"blocks"`
	Files   []string `json:"files,omitempty"`
	Omitted int      `json:"omitted,omitempty"`
}
type Block struct {
	Title string         `json:"title,omitempty"`
	Lines []DocumentLine `json:"lines"`
}
type DocumentLine struct {
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line,omitempty"`
	EndLine int    `json:"end_line,omitempty"`
	Text    string `json:"text"`
}

// RenderDocument preserves whole lines and every file path. The budget is a
// target: the title, omitted-count hint and complete path inventory form a
// minimum output size, just as an O1 header may exceed a tiny budget.
func RenderDocument(w io.Writer, d Document, o Opts) error {
	if o.Format == FormatJSON {
		return json.NewEncoder(w).Encode(d)
	}
	if o.Budget <= 0 {
		o.Budget = DefaultBudget
	}
	paths := map[string]bool{}
	count := 0
	for _, p := range d.Files {
		if p != "" {
			paths[displayPath(p, o.roots())] = true
		}
	}
	for _, b := range d.Blocks {
		count += len(b.Lines)
		for _, l := range b.Lines {
			if l.Path != "" {
				paths[displayPath(l.Path, o.roots())] = true
			}
		}
	}
	compose := func(keep int) string {
		lines := []string{d.Title}
		seen := map[string]bool{}
		left := keep
		for _, b := range d.Blocks {
			n := min(left, len(b.Lines))
			if n == 0 {
				continue
			}
			if b.Title != "" {
				lines = append(lines, b.Title)
			}
			for _, l := range b.Lines[:n] {
				text := l.Text
				if l.Path != "" {
					p := displayPath(l.Path, o.roots())
					seen[p] = true
					loc := p
					if l.Line > 0 {
						loc += fmt.Sprintf(":%d", l.Line)
						if l.EndLine > l.Line {
							loc += fmt.Sprintf("-%d", l.EndLine)
						}
					}
					text = loc + " " + text
				}
				lines = append(lines, text)
			}
			left -= n
		}
		var missing []string
		for p := range paths {
			if !seen[p] {
				missing = append(missing, p)
			}
		}
		sort.Strings(missing)
		if len(missing) > 0 {
			lines = append(lines, "files: "+strings.Join(missing, ", "))
		}
		if n := d.Omitted + count - keep; n > 0 {
			lines = append(lines, fmt.Sprintf("%d more lines: --limit %d or --budget %d", n, max(o.Limit*2, 200), max(o.Budget*2, 8000)))
		}
		return strings.Join(lines, "\n") + "\n"
	}
	text := compose(count)
	// Find a fitting prefix without quadratic scans for large outlines.
	// Mandatory file inventories can exceed exceptionally small budgets.
	if utf8.RuneCountInString(text) > o.Budget {
		lo, hi := 0, count
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if utf8.RuneCountInString(compose(mid)) <= o.Budget {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		text = compose(lo)
	}
	_, err := io.WriteString(w, text)
	return err
}
