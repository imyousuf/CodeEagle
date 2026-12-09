// Package report computes paired differences, resampling questions rather than
// individual repetitions so repeated measurements do not inflate confidence.
package report

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/imyousuf/CodeEagle/tools/agenteval/grade"
)

type Difference struct {
	QID    string  `json:"qid"`
	Group  string  `json:"group"`
	Arm    string  `json:"arm"`
	Metric string  `json:"metric"`
	A      float64 `json:"a"`
	B      float64 `json:"b"`
	Delta  float64 `json:"delta"`
	Reps   int     `json:"reps"`
}
type Interval struct {
	Arm    string  `json:"arm"`
	Group  string  `json:"group"`
	Metric string  `json:"metric"`
	N      int     `json:"questions"`
	Mean   float64 `json:"mean_difference"`
	Low    float64 `json:"ci95_low"`
	High   float64 `json:"ci95_high"`
}
type Report struct {
	Differences []Difference `json:"paired_questions"`
	Intervals   []Interval   `json:"bootstrap"`
	Excluded    []string     `json:"excluded"`
}

func Group(s string) string {
	switch s {
	case "callers", "impact", "implementors", "tests", "definition-lookup", "definition":
		return "relations"
	case "where-handled", "cross-service-flow":
		return "where/flow"
	case "config":
		return "config"
	case "package-overview":
		return "overview"
	}
	return s
}
func metrics(r grade.Result) map[string]float64 {
	calls, chars := 0, 0
	for _, n := range r.Record.ToolCalls {
		calls += n
	}
	for _, n := range r.Record.ToolOutputChars {
		chars += n
	}
	answered := 0.0
	if r.Answered {
		answered = 1
	}
	return map[string]float64{"score": r.Score, "answered": answered, "required_file_recall": r.RequiredFileRecall, "hallucinated_citations": float64(len(r.HallucinatedCitations)), "turns": float64(r.Record.NumTurns), "tool_calls": float64(calls), "tool_output_chars": float64(chars), "input_tokens": float64(r.Record.InputTokens), "cache_creation_tokens": float64(r.Record.CacheCreationTokens), "cache_read_tokens": float64(r.Record.CacheReadTokens), "output_tokens": float64(r.Record.OutputTokens), "total_tokens": float64(r.Record.InputTokens + r.Record.CacheCreationTokens + r.Record.CacheReadTokens + r.Record.OutputTokens), "duration_ms": float64(r.Record.DurationMS), "wall_duration_ms": float64(r.Record.WallDurationMS), "cost_usd": r.Record.Cost}
}
func Bootstrap(values []float64, samples int, seed int64) (mean, low, high float64) {
	if len(values) == 0 || samples < 1 {
		return math.NaN(), math.NaN(), math.NaN()
	}
	for _, v := range values {
		mean += v
	}
	mean /= float64(len(values))
	rng := rand.New(rand.NewSource(seed))
	draws := make([]float64, samples)
	for i := range draws {
		for range values {
			draws[i] += values[rng.Intn(len(values))]
		}
		draws[i] /= float64(len(values))
	}
	sort.Float64s(draws)
	return mean, draws[int(.025*float64(samples-1))], draws[int(.975*float64(samples-1))]
}
func Build(rows []grade.Result, samples int, seed int64) (Report, error) {
	out := Report{}
	if len(rows) == 0 || samples < 1 {
		return out, fmt.Errorf("report requires observations and bootstrap samples")
	}
	byQ := map[string]map[string]map[int]grade.Result{}
	arms := map[string]bool{}
	for _, r := range rows {
		q := r.Record.QID
		a := r.Record.Arm
		if byQ[q] == nil {
			byQ[q] = map[string]map[int]grade.Result{}
		}
		if byQ[q][a] == nil {
			byQ[q][a] = map[int]grade.Result{}
		}
		if _, ok := byQ[q][a][r.Record.Rep]; ok {
			return out, fmt.Errorf("duplicate observation %s/%s/%d", q, a, r.Record.Rep)
		}
		byQ[q][a][r.Record.Rep] = r
		if a != "A" {
			arms[a] = true
		}
	}
	qs := sortedKeys(byQ)
	as := sortedKeys(arms)
	series := map[string][]float64{}
	meta := map[string]Interval{}
	for _, q := range qs {
		for _, arm := range as {
			a, b := byQ[q]["A"], byQ[q][arm]
			valid := len(a) > 0 && len(a) == len(b)
			group := ""
			for rep, x := range a {
				y, ok := b[rep]
				if !ok || x.Error != "" || y.Error != "" || x.Record.Error != "" || y.Record.Error != "" || x.Record.CacheMode != y.Record.CacheMode || x.Record.Category != y.Record.Category || x.Record.RunID != y.Record.RunID || x.Record.Model != y.Record.Model || x.Record.CCVersion != y.Record.CCVersion || x.Record.CECommit != y.Record.CECommit || string(x.Record.IndexGeneration) != string(y.Record.IndexGeneration) || x.Record.Repo != y.Record.Repo {
					valid = false
				}
				group = Group(x.Record.Category)
			}
			if !valid {
				out.Excluded = append(out.Excluded, q+"/"+arm+": missing, failed, or unmatched repetitions")
				continue
			}
			av, bv := map[string]float64{}, map[string]float64{}
			for rep, x := range a {
				for k, v := range metrics(x) {
					av[k] += v / float64(len(a))
				}
				for k, v := range metrics(b[rep]) {
					bv[k] += v / float64(len(b))
				}
			}
			for _, metric := range sortedKeys(av) {
				d := Difference{q, group, arm, metric, av[metric], bv[metric], bv[metric] - av[metric], len(a)}
				out.Differences = append(out.Differences, d)
				for _, g := range []string{group, "all"} {
					key := arm + "|" + g + "|" + metric
					series[key] = append(series[key], d.Delta)
					meta[key] = Interval{Arm: arm, Group: g, Metric: metric}
				}
			}
		}
	}
	for _, k := range sortedKeys(series) {
		v := meta[k]
		v.N = len(series[k])
		v.Mean, v.Low, v.High = Bootstrap(series[k], samples, seed)
		out.Intervals = append(out.Intervals, v)
	}
	return out, nil
}
func sortedKeys[V any](m map[string]V) []string {
	a := make([]string, 0, len(m))
	for k := range m {
		a = append(a, k)
	}
	sort.Strings(a)
	return a
}
func Write(dir string, r Report) error {
	b, e := json.MarshalIndent(r, "", "  ")
	if e != nil {
		return e
	}
	if e = os.WriteFile(filepath.Join(dir, "report.json"), b, 0600); e != nil {
		return e
	}
	var s strings.Builder
	s.WriteString("# Paired agent evaluation\n\nDifferences are B minus A, after averaging matched repetitions within each question. Bootstrap percentile 95% CIs resample questions. Negative effort differences favor B; positive correctness differences favor B. Single-question intervals do not estimate population uncertainty. Failed or incomplete pairs are listed below and must not be treated as evidence of superiority.\n\n| Arm | Group | Metric | Questions | Difference | 95% CI |\n|---|---|---|---:|---:|---|\n")
	for _, v := range r.Intervals {
		fmt.Fprintf(&s, "| %s | %s | %s | %d | %.4f | [%.4f, %.4f] |\n", v.Arm, v.Group, v.Metric, v.N, v.Mean, v.Low, v.High)
	}
	s.WriteString("\nExcluded pairs:\n")
	for _, v := range r.Excluded {
		fmt.Fprintf(&s, "- %s\n", v)
	}
	return os.WriteFile(filepath.Join(dir, "report.md"), []byte(s.String()), 0600)
}
