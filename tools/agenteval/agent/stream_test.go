package agent

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestRecordedStream(t *testing.T) {
	f, e := os.Open("testdata/session.jsonl")
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	r, e := Parse(f)
	if e != nil {
		t.Fatal(e)
	}
	if !reflect.DeepEqual(r.ToolCalls, map[string]int{"codeeagle": 2, "grep": 1, "glob": 1, "read": 1, "bash_other": 1}) {
		t.Fatalf("calls: %+v", r.ToolCalls)
	}
	if !reflect.DeepEqual(r.ToolOutputChars, map[string]int{"codeeagle": 11, "grep": 7, "glob": 7, "read": 17, "bash_other": 2}) {
		t.Fatalf("chars: %+v", r.ToolOutputChars)
	}
	if r.NumTurns != 3 || r.DurationMS != 1200 || r.Cost != .125 || r.InputTokens != 100 || r.CacheCreationTokens != 200 || r.CacheReadTokens != 300 || r.OutputTokens != 40 {
		t.Fatalf("metrics: %+v", r)
	}
	if !reflect.DeepEqual(r.FilesCited, []string{"internal/http.go"}) || !reflect.DeepEqual(r.SymbolsCited, []string{"Handler"}) {
		t.Fatalf("citations: %+v", r)
	}
}
func TestStreamFailureAndUsageFallback(t *testing.T) {
	raw := `{"type":"assistant","message":{"id":"m","usage":{"input_tokens":5,"output_tokens":1}}}
{"type":"assistant","message":{"id":"m","usage":{"input_tokens":5,"output_tokens":2}}}
{"type":"result","subtype":"error_max_turns","is_error":true,"result":"incomplete"}`
	r, e := Parse(strings.NewReader(raw))
	if e != nil || r.InputTokens != 5 || r.OutputTokens != 2 || r.Error == "" {
		t.Fatalf("%+v %v", r, e)
	}
	for _, s := range []string{`{"type":"assistant"}`, `oops`, raw + "\n" + `{"type":"result"}`} {
		if _, e := Parse(strings.NewReader(s)); e == nil {
			t.Fatalf("accepted %q", s)
		}
	}
}
func TestListsAndBashKinds(t *testing.T) {
	got := AnswerList("FILES:\n- `a.go:2`\n- b.go, a.go:2\nSYMBOLS:\n- Foo\n- Bar", "FILES")
	if !reflect.DeepEqual(got, []string{"a.go", "b.go"}) {
		t.Fatal(got)
	}
	for _, tc := range []struct{ input, want string }{{`{"command":"git grep -n Handler"}`, "grep"}, {`{"command":"rg x; codeeagle sync"}`, "bash_other"}, {`{"command":"/bin/codeeagle callers Foo"}`, "codeeagle"}} {
		if got := toolKind("Bash", []byte(tc.input)); got != tc.want {
			t.Fatal(got)
		}
	}
}
