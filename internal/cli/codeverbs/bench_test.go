package codeverbs

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/daemon/postings"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/search"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	kitsearch "github.com/imyousuf/CodeEagle/pkg/kit/search"
)

func BenchmarkLookupIngest(b *testing.B) {
	for _, count := range []int{100, 1000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			s, err := embedded.NewBranchStore(b.TempDir(), "main", []string{"main"})
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			nodes := make([]*graph.Node, count)
			for i := range nodes {
				nodes[i] = &graph.Node{ID: fmt.Sprint(i), Name: fmt.Sprintf("Name%d", i), Type: graph.NodeFunction, FilePath: "p/a.go", Package: "p"}
			}
			b.ResetTimer()
			for b.Loop() {
				if err := s.ReplaceFile(context.Background(), "p/a.go", nodes, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkMillionNodeVerbs keeps construction outside the measured request.
// Snapshot exercises the in-process handler transaction used by the daemon;
// it does not include socket or process startup costs.
func BenchmarkMillionNodeVerbs(b *testing.B) {
	ctx := context.Background()
	s, err := embedded.NewBranchStore(b.TempDir(), "main", []string{"main"})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	for file := 0; file < 1000; file++ {
		path := fmt.Sprintf("p%04d/source.go", file)
		nodes := make([]*graph.Node, 1000)
		for j := range nodes {
			id := fmt.Sprintf("N%04d_%04d", file, j)
			nodes[j] = &graph.Node{ID: id, Name: id, Type: graph.NodeFunction, FilePath: path, Package: fmt.Sprintf("p%04d", file), Line: j + 1}
		}
		if err := s.ReplaceFile(ctx, path, nodes, nil); err != nil {
			b.Fatal(err)
		}
		if (file+1)%100 == 0 {
			b.Logf("fixture: %d nodes", (file+1)*1000)
		}
	}
	candidates, err := s.KeywordCandidates(ctx, []string{"absentfixtureterm"})
	if err != nil || candidates.Scanned != 1000000 {
		b.Fatalf("fixture count: %+v %v", candidates, err)
	}
	index, err := postings.New(ctx, s)
	if err != nil {
		b.Fatal(err)
	}
	defer index.Close()
	for _, before := range []bool{true, false} {
		arm := "after"
		if before {
			arm = "before"
		}
		for _, snapshot := range []bool{false, true} {
			mode := "direct"
			if snapshot {
				mode = "daemon-handler"
			}
			for _, method := range []string{"def", "outline", "explain", "tests", "pkg", "callers", "where"} {
				b.Run(arm+"/"+mode+"/"+method, func(b *testing.B) {
					target := "N0000_0000"
					if method == "outline" {
						target = "p0000/source.go"
					}
					if method == "pkg" {
						target = "p0000"
					}
					raw, _ := json.Marshal(map[string]any{"target": target, "query": target})
					run := func(ctx context.Context) error {
						if method == "callers" {
							_, err := search.Symbols(ctx, s, search.SymbolRequest{Method: method, Name: target})
							return err
						}
						if before {
							ops := map[string]operation{"def": define, "outline": outline, "explain": explain, "tests": testsView, "pkg": packageView}
							if op, ok := ops[method]; ok {
								_, err := wholeGraphHandler(method, op)(ctx, s, raw)
								return err
							}
							if !snapshot {
								ctx = kitsearch.WithCandidates(ctx, kitsearch.ScanCandidates)
							}
						}
						v, ok := Lookup(method)
						if !ok {
							return fmt.Errorf("missing %s", method)
						}
						_, err := v.Handle(ctx, s, raw)
						return err
					}
					b.ResetTimer()
					for b.Loop() {
						var err error
						if snapshot {
							err = s.Snapshot(ctx, func(ctx context.Context) error { return run(kitsearch.WithCandidates(ctx, index.Candidates)) })
						} else {
							err = run(ctx)
						}
						if err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		}
	}
}
