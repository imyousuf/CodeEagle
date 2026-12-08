package daemon

import "encoding/json"

const Version = 1
const MaxMessageBytes = 32 << 20

type Request struct {
	Version      int             `json:"version"`
	Operation    string          `json:"operation"`
	RepositoryID string          `json:"repository_id,omitempty"`
	ViewRoot     string          `json:"view_root,omitempty"`
	Paths        []string        `json:"paths,omitempty"`
	Generation   uint64          `json:"generation,omitempty"`
	Payload      json.RawMessage `json:"payload,omitempty"`
}
type Response struct {
	Version           int             `json:"version"`
	View              string          `json:"view,omitempty"`
	Generation        uint64          `json:"generation"`
	PendingEmbeddings int             `json:"pending_embeddings"`
	Payload           json.RawMessage `json:"payload,omitempty"`
	Error             string          `json:"error,omitempty"`
}

// Generation and PendingEmbeddings are reserved for p2-snapshot; zero does not
// imply freshness. Version negotiation fails closed rather than falling back.
