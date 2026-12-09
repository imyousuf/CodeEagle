package cli

import (
	"runtime/debug"
	"testing"
)

func TestSyncMemoryLimit(t *testing.T) {
	original := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(original)
	for _, tc := range []struct {
		name, env     string
		initial, want int64
	}{
		{"default", "", 8 << 30, 4 << 30},
		{"lower", "", 2 << 30, 2 << 30},
		{"environment", "8GiB", 8 << 30, 8 << 30},
		{"environment-off", "off", 8 << 30, 8 << 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOMEMLIMIT", tc.env)
			debug.SetMemoryLimit(tc.initial)
			release := acquireSyncMemoryLimit()
			nested := acquireSyncMemoryLimit()
			if got := debug.SetMemoryLimit(-1); got != tc.want {
				t.Errorf("limit %d, want %d", got, tc.want)
			}
			release()
			if got := debug.SetMemoryLimit(-1); got != tc.want {
				t.Errorf("restored with active sync: %d", got)
			}
			nested()
			if got := debug.SetMemoryLimit(-1); got != tc.initial {
				t.Errorf("did not restore limit: %d", got)
			}
		})
	}
	t.Setenv("GOMEMLIMIT", "")
	debug.SetMemoryLimit(8 << 30)
	release := acquireSyncMemoryLimit()
	debug.SetMemoryLimit(1 << 30)
	release()
	if got := debug.SetMemoryLimit(-1); got != 1<<30 {
		t.Fatal("overrode application limit")
	}
}
