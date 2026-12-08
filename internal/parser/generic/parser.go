package generic

import (
	"context"
	"crypto/sha256"
	"fmt"
	"mime"
	"path/filepath"
	"strings"

	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/parser/markdown"
	"github.com/imyousuf/CodeEagle/pkg/kit/extract"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

const (
	// LangGeneric is the language identifier for generic (non-code) files.
	LangGeneric parser.Language = "generic"
)

// GenericParser handles non-code files (text and images) that have no
// registered language parser. It creates NodeDocument nodes with raw text
// as DocComment and builds directory hierarchy nodes.
//
// Cached enrichment can supply topics and summaries. Parsing never calls a
// model; uncached content is enriched by the persistent queue.
type GenericParser struct {
	excludeExts []string
	docsCache   *docs.Cache
}

// NewGenericParser creates a new GenericParser.
// The provider and image-resolution arguments are retained for source
// compatibility; model work and downscaling now belong to queue handlers.
// A nil cache produces raw text/image placeholders without enrichment.
func NewGenericParser(excludeExts []string, _ docs.Provider, docsCache *docs.Cache, _ int) *GenericParser {
	return &GenericParser{
		excludeExts: excludeExts,
		docsCache:   docsCache,
	}
}

// Language returns the language identifier.
func (p *GenericParser) Language() parser.Language {
	return LangGeneric
}

// Extensions returns an empty slice — the generic parser is used as a fallback,
// not matched by extension.
func (p *GenericParser) Extensions() []string {
	return nil
}

// ShouldSkipFile returns true if the file would be skipped by Classify.
// This allows the indexer to skip reading the file content entirely.
func (p *GenericParser) ShouldSkipFile(filePath string) bool {
	return Classify(filePath, p.excludeExts) == FileClassSkip
}

// ParseFile parses a non-code file and returns document + directory nodes.
func (p *GenericParser) ParseFile(filePath string, content []byte) (*parser.ParseResult, error) {
	contentHash := fmt.Sprintf("sha256:%x", sha256.Sum256(content))
	return p.ParseFileWithHash(context.TODO(), filePath, content, contentHash)
}

// ParseFileWithHash parses a non-code file using a pre-computed content hash,
// avoiding redundant SHA-256 computation.
func (p *GenericParser) ParseFileWithHash(ctx context.Context, filePath string, content []byte, contentHash string) (*parser.ParseResult, error) {
	class := Classify(filePath, p.excludeExts)
	if class == FileClassSkip {
		return &parser.ParseResult{FilePath: filePath, Language: LangGeneric}, nil
	}

	// Check content for binary files that passed extension check.
	if class == FileClassText && ClassifyContent(content) == FileClassSkip {
		return &parser.ParseResult{FilePath: filePath, Language: LangGeneric}, nil
	}

	result := &parser.ParseResult{
		FilePath: filePath,
		Language: LangGeneric,
	}

	// Build the document node.
	fileName := filepath.Base(filePath)
	nodeID := graph.NewNodeID(string(graph.NodeDocument), filePath, fileName)

	// Determine kind and MIME type.
	kind := "text"
	mimeType := detectMIMEType(filePath)
	switch class {
	case FileClassImage:
		kind = "image"
	case FileClassDocument:
		kind = "document"
	}

	docNode := &graph.Node{
		ID:            nodeID,
		Type:          graph.NodeDocument,
		Name:          fileName,
		QualifiedName: filePath,
		FilePath:      filePath,
		Package:       filepath.Dir(filePath),
		Properties: map[string]string{
			"content_hash":  contentHash,
			"mime_type":     mimeType,
			"kind":          kind,
			"original_size": fmt.Sprintf("%d", len(content)),
		},
	}

	// A document's text is read at most once. A cached summary is replayed,
	// but the sections still need the source text.
	var docText string
	var docErr error
	docRead := false
	extractDoc := func() (string, error) {
		if !docRead {
			docRead = true
			docText, docErr = ExtractDocumentWithCtx(ctx, filePath, content)
		}
		return docText, docErr
	}

	// Extract content and topics based on file class.
	switch class {
	case FileClassText:
		extraction := p.extractTopicsWithCtx(ctx, filePath, contentHash, content)
		if extraction != nil {
			docNode.DocComment = extraction.Summary
			topicNodes, topicEdges := CreateTopicNodes(extraction.Topics, nodeID)
			result.Nodes = append(result.Nodes, topicNodes...)
			result.Edges = append(result.Edges, topicEdges...)
		} else {
			docNode.DocComment = ExtractText(filePath, content)
		}
	case FileClassImage:
		extraction := p.describeImageWithCtx(ctx, filePath, contentHash, content, mimeType)
		if extraction != nil {
			docNode.DocComment = extraction.Summary
			topicNodes, topicEdges := CreateTopicNodes(extraction.Topics, nodeID)
			result.Nodes = append(result.Nodes, topicNodes...)
			result.Edges = append(result.Edges, topicEdges...)
		} else {
			docNode.DocComment = fmt.Sprintf("Image file: %s (%s, %d bytes)", fileName, mimeType, len(content))
		}
	case FileClassDocument:
		// Check cache FIRST — skip expensive extraction if already processed.
		if cached := p.checkCache(filePath, contentHash); cached != nil {
			docNode.DocComment = cached.Summary
			topicNodes, topicEdges := CreateTopicNodes(cached.Topics, nodeID)
			result.Nodes = append(result.Nodes, topicNodes...)
			result.Edges = append(result.Edges, topicEdges...)
		} else {
			text, err := extractDoc()
			if err != nil || len(strings.TrimSpace(text)) < 10 {
				docNode.DocComment = fmt.Sprintf("Document file: %s (%s, %d bytes)", fileName, mimeType, len(content))
			} else {
				// Replay any cached enrichment; otherwise keep the source text.
				extraction := p.extractTopicsWithCtx(ctx, filePath, contentHash, []byte(text))
				if extraction != nil {
					docNode.DocComment = extraction.Summary
					topicNodes, topicEdges := CreateTopicNodes(extraction.Topics, nodeID)
					result.Nodes = append(result.Nodes, topicNodes...)
					result.Edges = append(result.Edges, topicEdges...)
				} else {
					docNode.DocComment = text
				}
			}
		}
	}

	result.Nodes = append(result.Nodes, docNode)

	// The text itself, in sections, whatever the root's summary says: the
	// summary is for search, the sections are what can be read and quoted.
	// A chat log is sectioned by day instead, whatever format holds it.
	if class == FileClassText || class == FileClassDocument {
		var secs []TextSection
		if log, ok := extract.DetectChat(filePath, class, content, extractDoc); ok {
			docNode.Properties[PropChatFormat] = log.Format
			for _, sec := range log.Sections() {
				secs = append(secs, TextSection{Heading: sec.Heading, Text: sec.Text})
			}
		} else if Sectioned(filePath) {
			raw := ""
			if class == FileClassText {
				raw = ExtractText(filePath, content)
			} else if text, err := extractDoc(); err == nil {
				raw = text
			}
			secs = Sectionize(filePath, raw)
		}
		if len(secs) > 0 {
			docNode.Language = LangDocument
			docNode.Properties["sections"] = fmt.Sprintf("%d", len(secs))
			title := strings.TrimSuffix(fileName, filepath.Ext(fileName))
			seen := make(map[string]int)
			for i, sec := range secs {
				seen[sec.Heading]++
				key := "section:" + sec.Heading
				if n := seen[sec.Heading]; n > 1 {
					key = fmt.Sprintf("%s#%d", key, n)
				}
				secNode := &graph.Node{
					ID:            graph.NewNodeID(string(graph.NodeDocument), filePath, key),
					Type:          graph.NodeDocument,
					Name:          sec.Heading,
					QualifiedName: title + " > " + sec.Heading,
					FilePath:      filePath,
					Package:       filepath.Dir(filePath),
					Language:      LangDocument,
					DocComment:    sec.Text,
					Properties: map[string]string{
						"kind":         "section",
						"heading_path": title + " > " + sec.Heading,
						"ordinal":      fmt.Sprintf("%d", seen[sec.Heading]),
						"position":     fmt.Sprintf("%d", i+1),
						"section_hash": markdown.TextHash(sec.Text),
						"text_only":    "true",
						"content_hash": contentHash,
						"mime_type":    mimeType,
					},
				}
				result.Nodes = append(result.Nodes, secNode)
				result.Edges = append(result.Edges, &graph.Edge{
					ID:       graph.NewNodeID("edge", nodeID, secNode.ID+":"+string(graph.EdgeContains)),
					Type:     graph.EdgeContains,
					SourceID: nodeID,
					TargetID: secNode.ID,
				})
			}
		}
	}

	// Build directory hierarchy.
	dirSeen := make(map[string]bool)
	dirNodes, dirEdges := EnsureDirectoryHierarchy(filePath, dirSeen)
	result.Nodes = append(result.Nodes, dirNodes...)
	result.Edges = append(result.Edges, dirEdges...)

	return result, nil
}

// checkCache checks the docs cache for a previously extracted result.
// Returns nil if no cache, no match, or previously skipped.
func (p *GenericParser) checkCache(filePath, contentHash string) *docs.ExtractionResult {
	if p.docsCache == nil {
		return nil
	}
	cached, err := p.docsCache.Check(filePath, contentHash)
	if err == nil && cached != nil {
		return cached
	}
	return nil
}

// extractTopicsWithCtx replays completed enrichment without calling a model.
func (p *GenericParser) extractTopicsWithCtx(ctx context.Context, filePath, contentHash string, content []byte) *docs.ExtractionResult {
	return p.checkCache(filePath, contentHash)
}

// describeImageWithCtx replays a cached description; downscaling/model work is
// owned by the queue's image-describe handler.
func (p *GenericParser) describeImageWithCtx(ctx context.Context, filePath, contentHash string, content []byte, mimeType string) *docs.ExtractionResult {
	return p.checkCache(filePath, contentHash)
}

// detectMIMEType returns the MIME type for a file path based on extension.
func detectMIMEType(filePath string) string {
	ext := filepath.Ext(filePath)
	if ext == "" {
		return "text/plain"
	}

	mimeType := mime.TypeByExtension(ext)
	if mimeType == "" {
		ext = strings.ToLower(ext)
		switch ext {
		case ".svg":
			return "image/svg+xml"
		case ".csv":
			return "text/csv"
		case ".tsv":
			return "text/tab-separated-values"
		case ".json":
			return "application/json"
		case ".yaml", ".yml":
			return "application/x-yaml"
		case ".toml":
			return "application/toml"
		case ".log":
			return "text/plain"
		default:
			return "application/octet-stream"
		}
	}
	return mimeType
}
