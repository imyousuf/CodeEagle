package indexer

import (
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
	"time"
)

func TestCardDeterministicAndBodyIndependent(t *testing.T) {
	nodes := []*graph.Node{{ID: "pkg", Type: graph.NodePackage, DocComment: "Package example."}, {ID: "f", Type: graph.NodeFunction, Name: "Run", Signature: "func Run()", Exported: true}, {ID: "file", Type: graph.NodeFile, FilePath: "p/a.go", Properties: map[string]string{"content_hash": "one"}}}
	a := BuildPackageCard(nodes, "First paragraph.\n\nOther details.", nil)
	nodes[2].Properties["content_hash"] = "two"
	b := BuildPackageCard([]*graph.Node{nodes[2], nodes[1], nodes[0]}, "First paragraph.\n\nChanged details.", nil)
	if a.SurfaceDigest() != b.SurfaceDigest() || a.BodyDigest() == b.BodyDigest() {
		t.Fatal("body-only edit changed public surface")
	}
	if a.README != "First paragraph." || a.Doc != "Package example." || len(a.Signatures) != 1 {
		t.Fatalf("%+v", a)
	}
}
func TestSummaryFreshnessDecisionTable(t *testing.T) {
	now := time.Unix(100000, 0).UTC()
	base := PackageCard{Signatures: map[string]string{}}
	for i := range 20 {
		base.Signatures[string(rune('A'+i))] = "func()"
	}
	old := SummaryRecord{Card: base, SurfaceDigest: base.SurfaceDigest(), PromptVersion: "1", Model: "m", GeneratedAt: now.Add(-time.Hour)}
	for _, tc := range []struct {
		name         string
		mutate       func(*PackageCard)
		prompt       string
		stale, queue bool
	}{
		{"body only", func(c *PackageCard) { c.Blobs = []string{"new body"} }, "1", false, false},
		{"small delta", func(c *PackageCard) { c.Signatures["New"] = "func()" }, "1", true, false},
		{"ten percent", func(c *PackageCard) { delete(c.Signatures, "A"); delete(c.Signatures, "B") }, "1", true, true},
		{"resignatures", func(c *PackageCard) { c.Signatures["A"] = "new"; c.Signatures["B"] = "new"; c.Signatures["C"] = "new" }, "1", true, true},
		{"readme", func(c *PackageCard) { c.README = "new docs" }, "1", true, true},
		{"prompt", func(*PackageCard) {}, "2", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := base.Clone()
			tc.mutate(&c)
			d := DecideSummary(c, &old, tc.prompt, "m", now)
			if d.Stale != tc.stale || d.Queue != tc.queue {
				t.Fatalf("%+v", d)
			}
		})
	}
	c := base.Clone()
	c.Signatures["New"] = "func()"
	d := DecideSummary(c, &old, "1", "m", now)
	if d.StaleSince != now {
		t.Fatal(d)
	}
	c.Signatures["New2"] = "func()"
	if !DecideSummary(c, &old, "1", "m", now).Queue {
		t.Fatal("delta did not accumulate against last summary")
	}
}
