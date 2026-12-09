package timings

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestPhaseWallTimes(t *testing.T) {
	r := New()
	now := time.Unix(0, 0)
	r.now = func() time.Time { return now }
	r.started = now
	r.Start("index")
	now = now.Add(3 * time.Second)
	r.Start("summarize")
	now = now.Add(2 * time.Second)
	r.Start("linker")
	now = now.Add(time.Second)
	report := r.Finish(false)
	if report.TotalNS != int64(6*time.Second) || report.Success {
		t.Fatalf("unexpected report: %+v", report)
	}
	for phase, want := range map[string]int64{"index": int64(3 * time.Second), "summarize": int64(2 * time.Second), "linker": int64(time.Second), "vectors": 0} {
		if got := report.PhasesNS[phase]; got != want {
			t.Errorf("%s: got %d, want %d", phase, got, want)
		}
	}
	var out bytes.Buffer
	if err := report.WriteJSON(&out); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("want one JSON line: %q", out.String())
	}
	var decoded Report
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Event != "sync_timings" || len(decoded.PhasesNS) != 8 {
		t.Fatalf("unexpected JSON: %s", out.String())
	}
	lines := strings.Split(strings.TrimSpace(report.Table()), "\n")
	if len(lines) != 9 {
		t.Fatalf("want header and eight phases: %q", report.Table())
	}
	for i, phase := range []string{"index", "summarize", "linker", "enrichment", "vectors", "relations", "cleanup", "stats"} {
		if !strings.HasPrefix(lines[i+1], phase+" ") {
			t.Errorf("phase %d missing or out of order: %q", i, lines[i+1])
		}
	}
}

func TestUnreachedPhasesAndDisabledRecorder(t *testing.T) {
	report := New().Finish(false)
	for phase, duration := range report.PhasesNS {
		if duration != 0 {
			t.Errorf("unreached %s took %d", phase, duration)
		}
	}
	var disabled *Recorder
	disabled.Start("index") // default sync must not need an allocated recorder
}
