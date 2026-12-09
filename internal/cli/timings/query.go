package timings

import (
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// queryPhases is the printed order for one rag or where search.
var queryPhases = [...]string{"rpc", "embed", "hnsw", "keyword", "rerank"}

// Enabled reports whether rag or where should print phase timings.
// The line stays off unless the command was started with --verbose or
// CODEEAGLE_TIMINGS=1, so the default command output does not change.
func Enabled(verbose bool) bool {
	return verbose || os.Getenv("CODEEAGLE_TIMINGS") == "1"
}

// QueryReport is one rag or where search. Durations are integer nanoseconds.
// Missing phases are zero. TotalNS is wall time, including work outside the
// named phases.
type QueryReport struct {
	PhasesNS map[string]int64
	TotalNS  int64
	phases   []string
}

// QueryRecorder tracks one rag or where search. A nil recorder disables
// measurement, so the default path allocates nothing and prints nothing.
// It is used only by the goroutine running the search.
type QueryRecorder struct {
	phases  []string
	now     func() time.Time
	started time.Time
	phaseAt time.Time
	active  string
	elapsed map[string]int64
}

// NewSymbol records symbol-command work separately from the rag/where phases.
func NewSymbol() *QueryRecorder {
	r := NewQuery()
	r.phases = []string{"prepare", "acquire", "resolve", "render"}
	r.elapsed = make(map[string]int64, len(r.phases))
	return r
}

// NewQuery starts measuring total wall time for one search.
func NewQuery() *QueryRecorder {
	r := &QueryRecorder{now: time.Now, elapsed: make(map[string]int64, len(queryPhases))}
	r.started = r.now()
	for _, phase := range queryPhases {
		r.elapsed[phase] = 0
	}
	return r
}

// Start ends the previous phase and starts the named phase. An empty name
// ends measurement of phases.
func (r *QueryRecorder) Start(phase string) {
	if r == nil {
		return
	}
	now := r.now()
	if r.active != "" {
		r.elapsed[r.active] += now.Sub(r.phaseAt).Nanoseconds()
	}
	r.active, r.phaseAt = phase, now
}

// Finish ends the active phase and returns the completed report.
func (r *QueryRecorder) Finish() QueryReport {
	if r == nil {
		return QueryReport{}
	}
	r.Start("")
	return QueryReport{PhasesNS: r.elapsed, TotalNS: r.now().Sub(r.started).Nanoseconds(), phases: r.phases}
}

// Line renders one timings line in integer milliseconds, truncated toward zero:
// rpc=0ms embed=12ms hnsw=3ms keyword=1ms rerank=4ms total=25ms
func (r QueryReport) Line() string {
	var b strings.Builder
	b.Grow(64)
	phases := r.phases
	if len(phases) == 0 {
		phases = queryPhases[:]
	}
	for i, phase := range phases {
		if i > 0 {
			b.WriteByte(' ')
		}
		writeMS(&b, phase, r.PhasesNS[phase])
	}
	b.WriteByte(' ')
	writeMS(&b, "total", r.TotalNS)
	return b.String()
}

func writeMS(b *strings.Builder, name string, ns int64) {
	b.WriteString(name)
	b.WriteByte('=')
	b.WriteString(strconv.FormatInt(ns/int64(time.Millisecond), 10))
	b.WriteString("ms")
}

// WriteLine writes Line and a trailing newline when Enabled.
// Otherwise it writes nothing, including when w is nil.
func WriteLine(w io.Writer, verbose bool, report QueryReport) error {
	if !Enabled(verbose) || w == nil {
		return nil
	}
	_, err := io.WriteString(w, report.Line()+"\n")
	return err
}
