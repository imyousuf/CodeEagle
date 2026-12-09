package daemon

import (
	"encoding/json"
	"time"
)

const Version = 1
const MaxMessageBytes = 32 << 20

type Request struct {
	Version      int             `json:"version"`
	Operation    string          `json:"operation"`
	RepositoryID string          `json:"repository_id,omitempty"`
	ViewRoot     string          `json:"view_root,omitempty"`
	Branch       string          `json:"branch,omitempty"`
	Paths        []string        `json:"paths,omitempty"`
	Generation   uint64          `json:"generation,omitempty"`
	Revision     uint64          `json:"revision,omitempty"`
	Fresh        bool            `json:"fresh,omitempty"`
	Full         bool            `json:"full,omitempty"`
	Payload      json.RawMessage `json:"payload,omitempty"`
}
type Response struct {
	VectorSearchExhausted      bool            `json:"vector_search_exhausted,omitempty"`
	StaleSummaries             int             `json:"stale_summaries,omitempty"`
	SummaryStalenessP95Seconds float64         `json:"summary_staleness_p95_seconds,omitempty"`
	Version                    int             `json:"version"`
	View                       string          `json:"view,omitempty"`
	Branch                     string          `json:"branch,omitempty"`
	Publishing                 bool            `json:"publishing,omitempty"`
	Generation                 uint64          `json:"generation"`
	Revision                   uint64          `json:"revision,omitempty"`
	CompletedRevision          uint64          `json:"completed_revision"`
	RequestedRevision          uint64          `json:"requested_revision"`
	PendingEmbeddings          int             `json:"pending_embeddings"`
	BackgroundFailures         int             `json:"background_failures"`
	BackgroundError            string          `json:"background_error,omitempty"`
	BackgroundRetryAt          time.Time       `json:"background_retry_at,omitempty"`
	FileErrorCount             int             `json:"file_error_count"`
	FileErrors                 []FileError     `json:"file_errors,omitempty"`
	Payload                    json.RawMessage `json:"payload,omitempty"`
	Error                      string          `json:"error,omitempty"`
}

type FileError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// Generation identifies the graph snapshot's publications. Revision identifies
// a whole code job; wait consumes Revision, never a graph publication counter.
// PendingEmbeddings counts queued embeddable-node checks, including cache hits.
