// Package answer renders symbol-verb results for people and agents.
//
// Text is the default. Paths are repo-relative, node IDs stay hidden unless
// asked for, source lines are trimmed, extra hits in a file collapse, and
// test sites fold into one line. The rendered text stays within a character
// budget by dropping source text before it drops locations. JSON is the
// historical SymbolResult object, byte for byte with encoding/json.
package answer

import (
	"encoding/json"
	"io"
	"sort"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/search"
)

const (
	// DefaultBudget is the text cap in characters (Unicode code points).
	DefaultBudget = 2000
	// SourceLimit is the longest source excerpt on a text line, in characters.
	SourceLimit = 100
	// HitsPerFile is how many hits in one file are printed in full.
	// Further hits in that file share one collapse line.
	HitsPerFile = 3
)

// Format selects text or the historical JSON object.
type Format string

const (
	FormatText Format = "text"
	FormatJSON Format = "json"
)

// Tests selects whether test sites are one summary or listed like other hits.
type Tests string

const (
	TestsCollapse Tests = "collapse"
	TestsShow     Tests = "show"
)

// Opts controls Render. Zero values mean text, collapsed tests, and DefaultBudget.
type Opts struct {
	Budget int
	Format Format
	// Root is the primary repository root. Absolute paths under it, or under
	// Roots, are printed repo-relative. When Text on a hit is empty, Render
	// reads that source line from the working tree under these roots.
	Root  string
	Roots []string
	Tests Tests
	// IDs prints node IDs. The default text leaves them out.
	IDs bool
	// Limit is the search limit already applied. A truncated render suggests
	// a higher one. Zero is treated as the command default of 20.
	Limit int
}

// Query is one name inside a symbol verb, which may name several symbols.
type Query struct {
	Name string
	// Defs are definitions of Name, used only in the text header. They are
	// not listed again as hits. JSON ignores them.
	Defs []search.SymbolHit
	// Result is today's payload for this name.
	Result *search.SymbolResult
}

// Answer is one symbol-verb reply. Several queries are one call, the way
// grep alternation is one command.
type Answer struct {
	Method  string
	Queries []Query
}

// SplitNames splits grep-style alternation into symbol names. Arguments are
// kept in order, and each argument may itself be comma-separated. Empty
// parts are dropped. Names are not deduplicated: a repeated name is a
// repeated query.
func SplitNames(args []string) []string {
	var out []string
	for _, arg := range args {
		for _, part := range strings.Split(arg, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

// JSONResult is the historical object. A single query is returned as the
// search left it, so --json stays byte-identical. Several queries merge
// into one object of the same shape.
func (a Answer) JSONResult() *search.SymbolResult {
	if len(a.Queries) == 1 && a.Queries[0].Result != nil {
		return a.Queries[0].Result
	}
	out := &search.SymbolResult{Results: []search.SymbolHit{}}
	for _, q := range a.Queries {
		r := q.Result
		if r == nil {
			continue
		}
		if out.View == "" {
			out.View = r.View
		}
		if r.Generation > out.Generation {
			out.Generation = r.Generation
		}
		if r.PendingEmbeddings > out.PendingEmbeddings {
			out.PendingEmbeddings = r.PendingEmbeddings
		}
		if r.Truncated {
			out.Truncated = true
		}
		out.Results = append(out.Results, r.Results...)
	}
	sort.Slice(out.Results, func(i, j int) bool {
		a, b := out.Results[i], out.Results[j]
		if a.FilePath != b.FilePath {
			return a.FilePath < b.FilePath
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.ID != b.ID {
			return a.ID < b.ID
		}
		if a.TargetID != b.TargetID {
			return a.TargetID < b.TargetID
		}
		return a.Kind < b.Kind
	})
	return out
}

// Render writes a to w. Text ends with a newline and stays within the
// budget when the header alone fits. JSON is encoding/json's compact
// encoding plus a trailing newline, the same bytes json.Encoder writes.
func Render(w io.Writer, a Answer, o Opts) error {
	if o.Format == FormatJSON {
		return json.NewEncoder(w).Encode(a.JSONResult())
	}
	_, err := io.WriteString(w, renderText(a, o))
	return err
}
