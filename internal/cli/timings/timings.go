// Package timings measures wall-time phases of CodeEagle commands.
// Sync phases feed RunSync. Query phases feed rag and where, and a timings
// line is printed only when Enabled is true.
package timings

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

var phases = [...]string{"index", "summarize", "linker", "enrichment", "vectors", "relations", "cleanup", "stats"}

// Recorder tracks one sync invocation. A nil recorder disables measurement.
// It is used only by the goroutine running the sync pipeline.
type Recorder struct {
	now     func() time.Time
	started time.Time
	phaseAt time.Time
	active  string
	elapsed map[string]int64
}

// New starts measuring total wall time, including setup and deferred closes.
func New() *Recorder {
	r := &Recorder{now: time.Now, elapsed: make(map[string]int64, len(phases))}
	r.started = r.now()
	for _, phase := range phases {
		r.elapsed[phase] = 0
	}
	return r
}

// Start ends the previous phase and starts the named phase. An empty name
// ends measurement of phases (for example, before deferred store closes).
func (r *Recorder) Start(phase string) {
	if r == nil {
		return
	}
	now := r.now()
	if r.active != "" {
		r.elapsed[r.active] += now.Sub(r.phaseAt).Nanoseconds()
	}
	r.active, r.phaseAt = phase, now
}

// Report is the JSON-lines schema. Durations are integer nanoseconds;
// unreached phases are zero. Total also includes work outside named phases.
type Report struct {
	Event    string           `json:"event"`
	Success  bool             `json:"success"`
	TotalNS  int64            `json:"total_ns"`
	PhasesNS map[string]int64 `json:"phases_ns"`
}

// Finish ends the active phase and returns the completed report.
func (r *Recorder) Finish(success bool) Report {
	r.Start("")
	return Report{Event: "sync_timings", Success: success, TotalNS: r.now().Sub(r.started).Nanoseconds(), PhasesNS: r.elapsed}
}

// Table renders every phase in pipeline order with a wall-time duration.
func (r Report) Table() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%-12s %s\n", "Phase", "Duration")
	for _, phase := range phases {
		fmt.Fprintf(&b, "%-12s %s\n", phase, time.Duration(r.PhasesNS[phase]))
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// WriteJSON emits exactly one newline-terminated JSON object.
func (r Report) WriteJSON(w io.Writer) error {
	return json.NewEncoder(w).Encode(r)
}
