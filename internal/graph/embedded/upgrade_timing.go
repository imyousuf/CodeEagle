package embedded

import (
	"fmt"
	"os"
	"time"
)

func upgradeTiming(phase string) func() {
	if os.Getenv("CODEEAGLE_TIMINGS") != "1" {
		return func() {}
	}
	start := time.Now()
	return func() { fmt.Fprintf(os.Stderr, "search upgrade phase=%s elapsed=%s\n", phase, time.Since(start)) }
}
