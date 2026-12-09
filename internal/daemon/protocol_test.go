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

func TestVectorExhaustionFieldIsOptional(t *testing.T) {
	type oldResponse struct {
		Version           int `json:"version"`
		PendingEmbeddings int `json:"pending_embeddings"`
	}
	encoded, err := json.Marshal(Response{Version: Version, PendingEmbeddings: 2, VectorSearchExhausted: true})
	if err != nil {
		t.Fatal(err)
	}
	var old oldResponse
	if err := json.Unmarshal(encoded, &old); err != nil || old.Version != Version || old.PendingEmbeddings != 2 {
		t.Fatalf("old client %+v %v", old, err)
	}
	var current Response
	if err := json.Unmarshal([]byte(`{"version":1,"pending_embeddings":3}`), &current); err != nil || current.VectorSearchExhausted || current.PendingEmbeddings != 3 {
		t.Fatalf("old daemon %+v %v", current, err)
	}
}
