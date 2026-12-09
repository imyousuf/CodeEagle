package cli

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
)

func TestLibraryCacheIdentityIncludesStackAndGeneration(t *testing.T) {
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	a, stamp, err := libraryViewKey(ctx, s, "db")
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := libraryViewKey(ctx, s.View("feature", []string{"feature", "main"}), "db")
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("scope stacks share cache")
	}
	if err := s.AddNode(ctx, &graph.Node{ID: "f", Type: graph.NodeFunction, Name: "f", FilePath: "f.go"}); err != nil {
		t.Fatal(err)
	}
	next, newStamp, err := libraryViewKey(ctx, s, "db")
	if err != nil {
		t.Fatal(err)
	}
	if next != a || stamp.Equal(newStamp) {
		t.Fatal("cache file should be stable per stack and version should change")
	}
}
