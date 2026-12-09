package daemon

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

func TestBackgroundCorporaMergeAndRoundTrip(t *testing.T) {
	encode := func(w BackgroundWork) json.RawMessage {
		b, e := json.Marshal(w)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	legacy := encode(BackgroundWork{Root: "repo", Paths: []string{"old.go"}})
	merged, err := MergeBackground(legacy, encode(BackgroundWork{Root: "docs", Scope: "default", Paths: []string{"guide.md"}}))
	if err != nil {
		t.Fatal(err)
	}
	merged, err = MergeBackground(merged, encode(BackgroundWork{Root: "repo", Paths: []string{"new.go"}, Full: true}))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(JobState{Background: merged})
	var state JobState
	if err := json.Unmarshal(b, &state); err != nil {
		t.Fatal(err)
	}
	var work BackgroundWork
	if err := json.Unmarshal(state.Background, &work); err != nil {
		t.Fatal(err)
	}
	items := work.Corpora()
	if len(items) != 2 {
		t.Fatalf("items: %+v", items)
	}
	if !reflect.DeepEqual(items[0].Paths, []string{"old.go", "new.go"}) || !items[0].Full || items[1].Scope != "default" {
		t.Fatalf("merge: %+v", items)
	}
}

func TestRunBackgroundCorporaRunsFeatureAndDocs(t *testing.T) {
	work := BackgroundWork{Items: []BackgroundWork{{Root: "repo", Scope: "feature", Paths: []string{"branch.go"}}, {Root: "docs", Scope: "default", Paths: []string{"guide.md"}}}}
	b, _ := json.Marshal(work)
	seen := map[string][]string{}
	_, err := RunBackgroundCorpora(context.Background(), JobState{Background: b}, func(_ context.Context, j JobState) (BackgroundResult, error) {
		var item BackgroundWork
		if err := json.Unmarshal(j.Background, &item); err != nil {
			return BackgroundResult{}, err
		}
		seen[item.Root+":"+item.Scope] = item.Paths
		return BackgroundResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(seen, map[string][]string{"repo:feature": {"branch.go"}, "docs:default": {"guide.md"}}) {
		t.Fatalf("lost work: %+v", seen)
	}
}

func TestRetirementContinuationPreservesPendingEmbeddings(t *testing.T) {
	for _, combined := range []bool{false, true} {
		items := []BackgroundWork{{Scope: "@retirement", RetirementOnly: true}}
		if combined {
			items = append(items, BackgroundWork{Root: "repo", Scope: "main"})
		}
		payload, _ := json.Marshal(BackgroundWork{Items: items})
		result, err := RunBackgroundCorpora(context.Background(), JobState{Background: payload, PendingIDs: []string{"old"}}, func(_ context.Context, job JobState) (BackgroundResult, error) {
			var work BackgroundWork
			if err := json.Unmarshal(job.Background, &work); err != nil {
				return BackgroundResult{}, err
			}
			if work.RetirementOnly {
				return BackgroundResult{}, nil
			}
			return BackgroundResult{PendingIDs: []string{"new"}}, nil
		})
		want := []string{"old"}
		if combined {
			want = []string{"new"}
		}
		if err != nil || !reflect.DeepEqual(result.PendingIDs, want) {
			t.Fatalf("combined=%t: %+v, %v", combined, result, err)
		}
	}
}
