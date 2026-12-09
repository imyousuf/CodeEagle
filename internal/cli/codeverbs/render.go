package codeverbs

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/answer"
)

// renderPayload is the shared CLI/MCP rendering seam. Rich definition bodies
// and package-card blocks will use the answer package's document renderer.
func renderPayload(w io.Writer, payload json.RawMessage, request Request) error {
	if request.JSON {
		var value any
		if e := json.Unmarshal(payload, &value); e != nil {
			return e
		}
		return json.NewEncoder(w).Encode(value)
	}
	var result Result
	if e := json.Unmarshal(payload, &result); e != nil {
		return e
	}
	doc := answer.Document{Title: result.Method}
	for _, entry := range result.Entries {
		doc.Files = append(doc.Files, entry.Files...)
		doc.Omitted += entry.Omitted
		block := answer.Block{Title: fmt.Sprintf("%s: %d results", entry.Target, entry.Total)}
		for _, d := range entry.Definitions {
			n := d.Node
			signature := n.Signature
			if signature == "" {
				signature = string(n.Type) + " " + n.Name
			}
			if d.Doc != "" {
				signature += " — " + d.Doc
			}
			block.Lines = append(block.Lines, answer.DocumentLine{Path: n.FilePath, Line: n.Line, EndLine: n.EndLine, Text: signature})
			if d.SourceError != "" {
				block.Lines = append(block.Lines, answer.DocumentLine{Text: "body: " + d.SourceError})
			}
			previous := 0
			for _, line := range d.Body {
				if previous > 0 && line.Line > previous+1 {
					block.Lines = append(block.Lines, answer.DocumentLine{Text: fmt.Sprintf("  … %d body lines omitted", line.Line-previous-1)})
				}
				block.Lines = append(block.Lines, answer.DocumentLine{Text: fmt.Sprintf("  L%d %s", line.Line, line.Text)})
				previous = line.Line
			}
		}
		if len(block.Lines) == 0 {
			block.Lines = append(block.Lines, answer.DocumentLine{Text: "no matching definitions"})
		}
		if (result.Method == "tests" || result.Method == "pkg") && entry.Total > 0 {
			block.Lines = nil
		}
		doc.Blocks = append(doc.Blocks, block)
		for _, s := range entry.Sections {
			b := answer.Block{Title: fmt.Sprintf("%s: %d", s.Name, s.Total)}
			for _, h := range s.Hits {
				text := h.Name
				if h.Text != "" {
					text = h.Text
				}
				if h.Via != "" {
					text += " [" + h.Via
					if h.Confidence != "" {
						text += "/" + h.Confidence
					}
					text += "]"
				}
				b.Lines = append(b.Lines, answer.DocumentLine{Path: h.FilePath, Line: h.Line, Text: text})
			}
			if len(b.Lines) == 0 {
				b.Lines = append(b.Lines, answer.DocumentLine{Text: "none"})
			}
			doc.Omitted += s.Total - len(s.Hits)
			doc.Blocks = append(doc.Blocks, b)
		}
		for _, p := range entry.Packages {
			b := answer.Block{Title: "package " + p.Node.Name}
			b.Lines = append(b.Lines, answer.DocumentLine{Path: p.Node.FilePath, Line: p.Node.Line, Text: fmt.Sprintf("package_card: %d signatures, %d tests", len(p.Card.Signatures), len(p.Card.Tests))})
			if p.Card.Doc != "" {
				b.Lines = append(b.Lines, answer.DocumentLine{Text: "doc: " + firstLine(p.Card.Doc)})
			}
			if result.Method == "pkg" {
				if p.Card.README != "" {
					b.Lines = append(b.Lines, answer.DocumentLine{Text: "readme: " + p.Card.README})
				}
				var names []string
				for name := range p.Card.Signatures {
					names = append(names, name)
				}
				sort.Strings(names)
				for _, name := range names {
					b.Lines = append(b.Lines, answer.DocumentLine{Text: name + " " + p.Card.Signatures[name]})
				}
				for _, group := range []struct {
					name   string
					values []string
				}{{"imports", p.Card.Imports}, {"importers", p.Card.Importers}, {"endpoints", p.Card.Endpoints}, {"tests", p.Card.Tests}} {
					if len(group.values) > 0 {
						b.Lines = append(b.Lines, answer.DocumentLine{Text: group.name + ": " + strings.Join(group.values, ", ")})
					}
				}
			}
			if p.Summary != "" {
				label := "summary"
				if p.Stale {
					label += " [stale]"
				}
				b.Lines = append(b.Lines, answer.DocumentLine{Text: label + ": " + p.Summary})
			}
			doc.Blocks = append(doc.Blocks, b)
		}
	}
	return answer.RenderDocument(w, doc, answer.Opts{Budget: request.Budget, Limit: request.Limit, Roots: result.Roots})
}
