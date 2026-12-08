package daemon

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLayerProtocolFieldsAreOptional(t *testing.T) {
	var request Request
	if err := json.Unmarshal([]byte(`{"version":1,"operation":"query"}`), &request); err != nil {
		t.Fatal(err)
	}
	if request.Branch != "" || request.Version != Version {
		t.Fatalf("old request changed: %+v", request)
	}
	encoded, err := json.Marshal(Response{Version: Version})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `"branch"`) || strings.Contains(string(encoded), `"publishing"`) {
		t.Fatalf("new fields became required: %s", encoded)
	}
	// An old decoder ignores the additive fields; the base protocol stays v1.
	var old struct {
		Version int
		View    string
	}
	if err := json.Unmarshal([]byte(`{"version":1,"view":"root","branch":"feature","publishing":true}`), &old); err != nil || old.Version != Version || old.View != "root" {
		t.Fatalf("old decoder %+v %v", old, err)
	}
}
