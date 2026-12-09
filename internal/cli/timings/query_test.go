package timings

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestQueryLineFormat(t *testing.T) {
	report := QueryReport{
		PhasesNS: map[string]int64{
			"rpc":     int64(time.Millisecond + 500*time.Microsecond), // 1ms
			"embed":   int64(12 * time.Millisecond),
			"hnsw":    int64(time.Millisecond - time.Nanosecond), // 0ms
			"keyword": int64(2 * time.Millisecond),
			"rerank":  int64(3*time.Millisecond + 500*time.Microsecond), // 3ms
			"other":   int64(9 * time.Millisecond),                      // not printed
		},
		TotalNS: int64(20 * time.Millisecond),
	}
	const want = "rpc=1ms embed=12ms hnsw=0ms keyword=2ms rerank=3ms total=20ms"
	got := report.Line()
	if got != want {
		t.Fatalf("Line() = %q, want %q", got, want)
	}
	if strings.Contains(got, "\n") {
		t.Fatalf("Line() has a newline: %q", got)
	}

	var zero QueryReport
	const allZero = "rpc=0ms embed=0ms hnsw=0ms keyword=0ms rerank=0ms total=0ms"
	if got := zero.Line(); got != allZero {
		t.Fatalf("zero Line() = %q, want %q", got, allZero)
	}

	twoSeconds := QueryReport{TotalNS: int64(2 * time.Second)}
	if got := twoSeconds.Line(); !strings.HasSuffix(got, "total=2000ms") {
		t.Fatalf("second-scale total = %q", got)
	}
}

func TestSymbolRecorderPhases(t *testing.T) {
	r := NewSymbol()
	now := time.Unix(0, 0)
	r.now = func() time.Time { return now }
	r.started = now
	for _, phase := range []string{"prepare", "acquire", "resolve", "render"} {
		r.Start(phase)
		now = now.Add(2 * time.Millisecond)
	}
	if got := r.Finish().Line(); got != "prepare=2ms acquire=2ms resolve=2ms render=2ms total=8ms" {
		t.Fatal(got)
	}
}

func TestQueryLineOnlyWithFlagOrEnv(t *testing.T) {
	report := QueryReport{
		PhasesNS: map[string]int64{
			"rpc":     int64(4 * time.Millisecond),
			"embed":   int64(5 * time.Millisecond),
			"hnsw":    int64(6 * time.Millisecond),
			"keyword": int64(7 * time.Millisecond),
			"rerank":  int64(8 * time.Millisecond),
		},
		TotalNS: int64(30 * time.Millisecond),
	}
	const want = "rpc=4ms embed=5ms hnsw=6ms keyword=7ms rerank=8ms total=30ms\n"

	t.Run("default", func(t *testing.T) {
		t.Setenv("CODEEAGLE_TIMINGS", "")
		if Enabled(false) {
			t.Fatal("Enabled(false) with empty env")
		}
		var out bytes.Buffer
		if err := WriteLine(&out, false, report); err != nil {
			t.Fatal(err)
		}
		if out.Len() != 0 {
			t.Fatalf("wrote %q without flag or env", out.String())
		}
		if err := WriteLine(nil, false, report); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("other env values", func(t *testing.T) {
		for _, value := range []string{"0", "true", "TRUE", "yes"} {
			t.Setenv("CODEEAGLE_TIMINGS", value)
			if Enabled(false) {
				t.Fatalf("CODEEAGLE_TIMINGS=%q enabled timings", value)
			}
			var out bytes.Buffer
			if err := WriteLine(&out, false, report); err != nil {
				t.Fatal(err)
			}
			if out.Len() != 0 {
				t.Fatalf("CODEEAGLE_TIMINGS=%q wrote %q", value, out.String())
			}
		}
	})

	t.Run("verbose flag", func(t *testing.T) {
		t.Setenv("CODEEAGLE_TIMINGS", "")
		if !Enabled(true) {
			t.Fatal("verbose did not enable timings")
		}
		var out bytes.Buffer
		if err := WriteLine(&out, true, report); err != nil {
			t.Fatal(err)
		}
		if out.String() != want {
			t.Fatalf("verbose line = %q, want %q", out.String(), want)
		}
	})

	t.Run("env", func(t *testing.T) {
		t.Setenv("CODEEAGLE_TIMINGS", "1")
		if !Enabled(false) {
			t.Fatal("CODEEAGLE_TIMINGS=1 did not enable timings")
		}
		var out bytes.Buffer
		if err := WriteLine(&out, false, report); err != nil {
			t.Fatal(err)
		}
		if out.String() != want {
			t.Fatalf("env line = %q, want %q", out.String(), want)
		}
		out.Reset()
		if err := WriteLine(&out, true, report); err != nil {
			t.Fatal(err)
		}
		if out.String() != want {
			t.Fatalf("flag and env wrote %q, want one line", out.String())
		}
	})
}

func TestQueryRecorderPhases(t *testing.T) {
	r := NewQuery()
	now := time.Unix(0, 0)
	r.now = func() time.Time { return now }
	r.started = now
	r.Start("rpc")
	now = now.Add(4 * time.Millisecond)
	r.Start("embed")
	now = now.Add(1500 * time.Microsecond)
	r.Start("hnsw")
	now = now.Add(2 * time.Millisecond)
	r.Start("keyword")
	now = now.Add(3 * time.Millisecond)
	r.Start("rerank")
	now = now.Add(5 * time.Millisecond)
	r.Start("")
	// Time after the last phase still counts toward total.
	now = now.Add(time.Millisecond)
	report := r.Finish()
	if report.TotalNS != int64(16*time.Millisecond+500*time.Microsecond) {
		t.Fatalf("total = %d", report.TotalNS)
	}
	for phase, want := range map[string]int64{
		"rpc":     int64(4 * time.Millisecond),
		"embed":   int64(1500 * time.Microsecond),
		"hnsw":    int64(2 * time.Millisecond),
		"keyword": int64(3 * time.Millisecond),
		"rerank":  int64(5 * time.Millisecond),
	} {
		if got := report.PhasesNS[phase]; got != want {
			t.Errorf("%s: got %d, want %d", phase, got, want)
		}
	}
	const wantLine = "rpc=4ms embed=1ms hnsw=2ms keyword=3ms rerank=5ms total=16ms"
	if got := report.Line(); got != wantLine {
		t.Fatalf("Line() = %q, want %q", got, wantLine)
	}

	var disabled *QueryRecorder
	disabled.Start("rpc")
	if got := disabled.Finish(); got.TotalNS != 0 || got.PhasesNS != nil {
		t.Fatalf("nil recorder produced %+v", got)
	}
}
