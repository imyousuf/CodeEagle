package search

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestSymbolHitJSON(t *testing.T) {
	for _, tc := range []struct {
		name string
		hit  SymbolHit
		want string
	}{
		{"legacy", SymbolHit{ID: "id", Name: "Run", Type: "function", FilePath: "run.go", Line: 7, Resolved: true}, `{"id":"id","name":"Run","type":"function","file_path":"run.go","line":7,"resolved":true}`},
		{"empty", SymbolHit{}, `{"id":"","name":"","type":""}`},
		{"empty lines", SymbolHit{Lines: []int{}}, `{"id":"","name":"","type":""}`},
		{"optional", SymbolHit{Text: "Run()", Lines: []int{7, 9}, Via: "lexical", Confidence: "static"}, `{"id":"","name":"","type":"","text":"Run()","lines":[7,9],"via":"lexical","confidence":"static"}`},
		{"typed", SymbolHit{Confidence: "typed"}, `{"id":"","name":"","type":"","confidence":"typed"}`},
		{"dispatch", SymbolHit{Confidence: "dispatch"}, `{"id":"","name":"","type":"","confidence":"dispatch"}`},
		{"low", SymbolHit{Confidence: "low"}, `{"id":"","name":"","type":"","confidence":"low"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.hit)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != tc.want {
				t.Fatalf("got %s, want %s", data, tc.want)
			}
			if tc.name == "empty lines" {
				return
			}
			var decoded SymbolHit
			if err := json.Unmarshal(data, &decoded); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded, tc.hit) {
				t.Fatalf("round trip: got %+v, want %+v", decoded, tc.hit)
			}
		})
	}
}
