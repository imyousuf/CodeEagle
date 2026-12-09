package agent

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config uses a deliberately small flat YAML subset: scalar key/value pairs.
// Unknown keys fail closed rather than silently dropping budget settings.
type Config struct {
	Model, Version, Effort string
	Concurrency, Retries   int
	MaxPerRun, MaxTotal    float64
	Seed                   int64
}

func LoadConfig(path string) (Config, error) {
	c := Config{}
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSpace(strings.SplitN(s.Text(), "#", 2)[0])
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return c, fmt.Errorf("invalid config line %q", line)
		}
		v = strings.Trim(strings.TrimSpace(v), "\"'")
		switch strings.TrimSpace(k) {
		case "model":
			c.Model = v
		case "cc_version":
			c.Version = v
		case "effort":
			c.Effort = v
		case "concurrency":
			c.Concurrency, err = strconv.Atoi(v)
		case "rate_limit_retries":
			c.Retries, err = strconv.Atoi(v)
		case "max_usd_per_run":
			c.MaxPerRun, err = strconv.ParseFloat(v, 64)
		case "max_usd_total":
			c.MaxTotal, err = strconv.ParseFloat(v, 64)
		case "seed":
			c.Seed, err = strconv.ParseInt(v, 10, 64)
		default:
			return c, fmt.Errorf("unknown eval setting %q", k)
		}
		if err != nil {
			return c, err
		}
	}
	if err := s.Err(); err != nil {
		return c, err
	}
	if c.Model == "" || c.Model == "sonnet" || c.Model == "opus" || c.Version == "" || c.Effort == "" || c.Retries < 0 || c.Retries > 8 {
		return c, fmt.Errorf("require pinned model, version, effort and retries 0..8")
	}
	if _, err := NewPool(c.Concurrency, c.MaxPerRun, c.MaxTotal); err != nil {
		return c, err
	}
	return c, nil
}
