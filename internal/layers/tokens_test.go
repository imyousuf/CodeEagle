package layers

import (
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"reflect"
	"testing"
)

func TestEachSearchToken(t *testing.T) {
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"", nil},
		{"HTTPServer.parse2JSON", []string{"http", "server", "parse2", "json"}},
		{"src/auth_handler.go: UserID", []string{"src", "auth", "handler", "go", "user", "id"}},
		{"ÉcoleÜber 日本語", []string{"école", "über", "日本語"}},
		{"creating cached settings", []string{"creating", "cached", "settings"}},
	} {
		var got []string
		EachSearchToken(tc.text, func(s string) { got = append(got, s) })
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: got %v, want %v", tc.text, got, tc.want)
		}
	}
}

func TestSearchLookupFields(t *testing.T) {
	n := &graph.Node{Name: "ServeRequest", QualifiedName: "api.ServeRequest", FilePath: "routes/cache.go", DocComment: "rebuilding", Signature: "(Settings) error", Properties: map[string]string{"unresolved_calls": "Initialize,Flush", "http_method": "POST"}}
	values := SearchLookupValues(n)
	for kind, want := range map[string]string{"where-word": "settings", "where-stem": "rebuild", "where-syn": "rebuild", "where-name": "ServeRequest", "where-canon": "serverequest", "where-call": "Initialize"} {
		found := false
		for _, got := range values[kind] {
			found = found || got == want
		}
		if !found {
			t.Errorf("%s lacks %s: %v", kind, want, values[kind])
		}
	}
}
