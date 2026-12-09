package generic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

type recordingDocs struct{ calls int }

func (p *recordingDocs) Name() string      { return "recording" }
func (p *recordingDocs) ModelName() string { return "recording" }
func (p *recordingDocs) ExtractTopics(context.Context, string) (*docs.ExtractionResult, error) {
	p.calls++
	return &docs.ExtractionResult{Summary: "model summary"}, nil
}
func (p *recordingDocs) DescribeImage(context.Context, []byte, string) (*docs.ExtractionResult, error) {
	p.calls++
	return &docs.ExtractionResult{Summary: "model image"}, nil
}

func TestParseNeverCallsModels(t *testing.T) {
	provider := &recordingDocs{}
	p := NewGenericParser(nil, provider, nil, 1024)
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string][]byte{"notes.txt": []byte(strings.Repeat("source text ", 12)), "photo.png": pngData.Bytes()} {
		result, err := p.ParseFile(path, data)
		if err != nil || len(result.Nodes) == 0 {
			t.Fatalf("parse %s: %v", path, err)
		}
	}
	if provider.calls != 0 {
		t.Fatalf("parsing made %d model calls", provider.calls)
	}
}

func TestParseReplaysCachedEnrichmentWithoutModel(t *testing.T) {
	cache, err := docs.OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	content := []byte(strings.Repeat("source words ", 10))
	hash := fmt.Sprintf("sha256:%x", sha256.Sum256(content))
	if err := cache.Store("note.txt", hash, &docs.ExtractionResult{Summary: "cached summary", Topics: []string{"tools"}}); err != nil {
		t.Fatal(err)
	}
	provider := &recordingDocs{}
	result, err := NewGenericParser(nil, provider, cache, 1024).ParseFile("note.txt", content)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, node := range result.Nodes {
		if node.Type == graph.NodeDocument && node.Properties["kind"] == "text" {
			found = true
			if node.DocComment != "cached summary" {
				t.Fatalf("summary: %q", node.DocComment)
			}
		}
	}
	if !found || provider.calls != 0 {
		t.Fatalf("cached root found=%v model calls=%d", found, provider.calls)
	}
}
