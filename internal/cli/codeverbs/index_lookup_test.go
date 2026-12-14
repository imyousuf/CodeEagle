package codeverbs

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"testing"

	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

func TestIndexedFileUsesWinningPhysicalVersion(t *testing.T) {
	ctx := context.Background()
	s, err := embedded.NewBranchStore(t.TempDir(), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, scope := range []string{"main", "feature"} {
		if err := s.View(scope, []string{scope}).AddNode(ctx, &graph.Node{ID: "same", Name: "Alpha", Type: graph.NodeFunction, FilePath: scope + "/a.go", Package: scope}); err != nil {
			t.Fatal(err)
		}
	}
	view := s.View("feature", []string{"feature", "main"})
	for _, tc := range []struct {
		method, target string
		op             operation
	}{{"outline", "main/a.go", outline}, {"outline", "feature/a.go", outline}, {"pkg", "main", packageView}, {"pkg", "feature", packageView}, {"tests", "main/a.go", testsView}, {"tests", "feature/a.go", testsView}, {"tests", "Alpha", testsView}} {
		raw, _ := json.Marshal(Request{Target: tc.target})
		want, err := wholeGraphHandler(tc.method, tc.op)(ctx, view, raw)
		if err != nil {
			t.Fatal(err)
		}
		got, err := handler(tc.method, tc.op)(ctx, view, raw)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s %s: got %s want %s", tc.method, tc.target, got, want)
		}
	}
}

// wholeGraphHandler freezes the pre-index acquisition path. Operations and
// rendering are shared so this oracle detects missing or reordered entries.
func wholeGraphHandler(method string, op operation) Handler {
	return func(ctx context.Context, s graph.Store, raw json.RawMessage) (json.RawMessage, error) {
		r, err := decode(raw)
		if err != nil {
			return nil, err
		}
		nodes, err := s.QueryNodes(ctx, graph.NodeFilter{})
		if err != nil {
			return nil, err
		}
		sortNodes(nodes)
		view, _ := ctx.Value(viewKey{}).(View)
		result := Result{Method: method, Entries: []Entry{}, Roots: view.Roots}
		for _, name := range r.Names {
			entry, err := op(ctx, s, nodes, r, name)
			if err != nil {
				return nil, err
			}
			result.Entries = append(result.Entries, entry)
		}
		return json.Marshal(result)
	}
}

func TestIndexedVerbByteEquivalence(t *testing.T) {
	ctx, s := synthFixture(t)
	for _, tc := range []struct {
		method  string
		op      operation
		request Request
	}{
		{"def", define, Request{Names: []string{"Target", "helper", "missing"}, Body: true}},
		{"outline", outline, Request{Names: []string{"example.go", "./example.go", "./", ".", "missing"}}},
		{"explain", explain, Request{Names: []string{"Target", "helper", "missing"}}},
		{"tests", testsView, Request{Names: []string{"Target", "helper", "example.go", "missing"}}},
		{"pkg", packageView, Request{Names: []string{"sample", ".", "missing"}}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			raw, err := json.Marshal(tc.request)
			if err != nil {
				t.Fatal(err)
			}
			want, err := wholeGraphHandler(tc.method, tc.op)(ctx, s, raw)
			if err != nil {
				t.Fatal(err)
			}
			got, err := handler(tc.method, tc.op)(ctx, s, raw)
			if err != nil {
				t.Fatal(err)
			}
			var gotText, wantText bytes.Buffer
			if err := renderPayload(&gotText, got, tc.request); err != nil {
				t.Fatal(err)
			}
			if err := renderPayload(&wantText, want, tc.request); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotText.Bytes(), wantText.Bytes()) {
				t.Fatalf("rendered response differs\ngot: %s\nwant: %s", &gotText, &wantText)
			}
			// Legacy explain/tests append their Files inventory while iterating maps.
			// Compare that existing unordered field as a multiset; all other
			// payload fields and the rendered answer remain byte-exact.
			if tc.method == "explain" || tc.method == "tests" {
				canonical := func(raw json.RawMessage) json.RawMessage {
					var result Result
					if err := json.Unmarshal(raw, &result); err != nil {
						t.Fatal(err)
					}
					for i := range result.Entries {
						sort.Strings(result.Entries[i].Files)
					}
					data, err := json.Marshal(result)
					if err != nil {
						t.Fatal(err)
					}
					return data
				}
				got, want = canonical(got), canonical(want)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("indexed response differs\ngot: %s\nwant: %s", got, want)
			}
		})
	}
}
