// Package summaries implements model-free freshness decisions and the bounded
// background refresh lane. Only Refresh may call a model.
package summaries

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/queue"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/llm"
)

type Store interface {
	graph.Store
	Generation(context.Context) (uint64, error)
}

func Record(n *graph.Node) *indexer.SummaryRecord {
	var r indexer.SummaryRecord
	if n == nil || json.Unmarshal([]byte(n.Properties["summary_record"]), &r) != nil {
		return nil
	}
	return &r
}
func card(n *graph.Node) (indexer.PackageCard, error) {
	var c indexer.PackageCard
	err := json.Unmarshal([]byte(n.Properties["package_card"]), &c)
	return c, err
}
func jsonText(v any) string { b, _ := json.Marshal(v); return string(b) }

// Publish preserves the old LLM version while publishing the current card in
// one UpdateNode. previous survives a parser replacing the package node.
func Publish(ctx context.Context, s graph.Store, q *queue.Store, scope, model string, n, previous *graph.Node, c indexer.PackageCard, now time.Time, enabled, force bool, cfg config.SummaryConfig) error {
	old := Record(previous)
	if old == nil {
		old = Record(n)
	}
	props := maps.Clone(n.Properties)
	if props == nil {
		props = map[string]string{}
	}
	delete(props, "summary_owner") // this node is now the canonical owner
	if previous != nil {
		for _, k := range []string{"summary_record", "summary_text", "summary_version", "summary_surface_digest", "summary_body_digest", "prompt_version", "model", "generated_at", "stale_since"} {
			if v := previous.Properties[k]; v != "" {
				props[k] = v
			}
		}
	}
	d := indexer.DecideSummary(c, old, indexer.SummaryPromptVersion, model, now)
	props["package_card"] = jsonText(c)
	props["surface_digest"] = c.SurfaceDigest()
	props["body_digest"] = c.BodyDigest()
	props["stale"] = strconv.FormatBool(d.Stale)
	props["surface_delta"] = jsonText(d.Delta)
	if d.Stale {
		if props["stale_since"] == "" {
			props["stale_since"] = now.UTC().Format(time.RFC3339Nano)
		}
	} else {
		delete(props, "stale_since")
	}
	copy := *n
	copy.Properties = props
	if !maps.Equal(n.Properties, props) {
		if err := s.UpdateNode(ctx, &copy); err != nil {
			return err
		}
	}
	if q == nil {
		return nil
	}
	_, err := q.UpdateSummaries(scope, func(state *queue.SummaryState) error {
		if p, ok := state.Pending[n.ID]; ok && p.Force && !force && p.Surface == c.SurfaceDigest() {
			return nil
		}
		if !enabled || (!d.Queue && !force) {
			delete(state.Pending, n.ID)
			return nil
		}
		policy := cfg.Defaults()
		due := now.Add(time.Duration(policy.SettleSeconds) * time.Second)
		if old != nil && !force {
			due = maxTime(due, old.GeneratedAt.Add(time.Duration(policy.DebounceMinutes)*time.Minute))
		}
		priority := max(1, d.Delta.Size())
		if d.LowPriority {
			priority = 0
		}
		if p, ok := state.Pending[n.ID]; ok && p.Surface == c.SurfaceDigest() && p.Force == force {
			due = p.Due
		}
		state.Pending[n.ID] = queue.SummaryPending{NodeID: n.ID, Surface: c.SurfaceDigest(), Package: n.Package, Due: due, Priority: priority, Force: force}
		return nil
	})
	return err
}
func maxTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return b
	}
	return a
}

// Reserve is committed before contacting a provider. Failed/uncertain calls
// retain their reservation. Rolling-hour calls and UTC daily spend survive restarts.
func Reserve(state *queue.SummaryState, cfg config.SummaryConfig, now time.Time) (time.Time, bool) {
	cfg = cfg.Defaults()
	calls := state.Calls[:0]
	for _, t := range state.Calls {
		if t.After(now.Add(-time.Hour)) {
			calls = append(calls, t)
		}
	}
	state.Calls = calls
	day := now.UTC().Format("2006-01-02")
	if state.Day != day {
		state.Day = day
		state.Spent = 0
	}
	if cfg.CallsPerHour < 1 || cfg.DailyBudgetUSD <= 0 || math.IsNaN(cfg.DailyBudgetUSD) || math.IsInf(cfg.DailyBudgetUSD, 0) || math.IsNaN(cfg.ReservedPerCallUSD) || math.IsInf(cfg.ReservedPerCallUSD, 0) || cfg.ReservedPerCallUSD <= 0 || cfg.SettleSeconds < 0 || cfg.DebounceMinutes < 0 {
		return now.Add(time.Hour), false
	}
	if len(calls) >= cfg.CallsPerHour {
		return calls[0].Add(time.Hour), false
	}
	if state.Spent+cfg.ReservedPerCallUSD > cfg.DailyBudgetUSD+1e-9 {
		utc := now.UTC()
		return time.Date(utc.Year(), utc.Month(), utc.Day()+1, 0, 0, 0, 0, time.UTC), false
	}
	state.Calls = append(state.Calls, now)
	state.Spent += cfg.ReservedPerCallUSD
	return time.Time{}, true
}

// Refresh runs in the background. guard serializes the final re-read/check and
// UpdateNode with code publication, but is never held across the model call.
// create is lazy, so a capped/debounced/fresh job constructs no provider.
func Refresh(ctx context.Context, s Store, q *queue.Store, scope, model, only string, policy config.SummaryConfig, now func() time.Time, guard func() func(), create func() (llm.Client, error)) (time.Time, error) {
	state, err := q.UpdateSummaries(scope, nil)
	if err != nil {
		return time.Time{}, err
	}
	pending := make([]queue.SummaryPending, 0, len(state.Pending))
	for _, p := range state.Pending {
		if only == "" || only == p.NodeID {
			pending = append(pending, p)
		}
	}
	sort.Slice(pending, func(i, j int) bool {
		a, b := pending[i], pending[j]
		pa := a.Priority * int(1+min(state.Hits[a.Package], 100000))
		pb := b.Priority * int(1+min(state.Hits[b.Package], 100000))
		if pa != pb {
			return pa > pb
		}
		return a.NodeID < b.NodeID
	})
	var next time.Time
	deferDue := func(t time.Time) {
		if next.IsZero() || t.Before(next) {
			next = t
		}
	}
	for _, p := range pending {
		if err := ctx.Err(); err != nil {
			return next, err
		}
		at := now()
		if !p.Force && at.Before(p.Due) {
			deferDue(p.Due)
			continue
		}
		n, err := s.GetNode(ctx, p.NodeID)
		if err != nil {
			_, e := q.UpdateSummaries(scope, func(st *queue.SummaryState) error { delete(st.Pending, p.NodeID); return nil })
			if e != nil {
				return next, e
			}
			continue
		}
		c, err := card(n)
		if err != nil {
			return next, err
		}
		body := n.Properties["body_digest"]
		d := indexer.DecideSummary(c, Record(n), indexer.SummaryPromptVersion, model, at)
		if !d.Queue && !p.Force {
			_, err = q.UpdateSummaries(scope, func(st *queue.SummaryState) error { delete(st.Pending, p.NodeID); return nil })
			if err != nil {
				return next, err
			}
			continue
		}
		if c.SurfaceDigest() != p.Surface {
			continue
		}
		allowed := false
		// The reservation ledger is shared across scopes in this queue DB:
		// renaming a default branch must not reset the project's spending cap.
		_, err = q.UpdateSummaries("", func(st *queue.SummaryState) error {
			if !p.Force {
				due := st.LastAttempts[p.NodeID].Add(time.Duration(policy.Defaults().DebounceMinutes) * time.Minute)
				if at.Before(due) {
					deferDue(due)
					return nil
				}
			}
			due, ok := Reserve(st, policy, at)
			allowed = ok
			if ok {
				st.LastAttempts[p.NodeID] = at
			}
			if !ok {
				deferDue(due)
			}
			return nil
		})
		if err != nil {
			return next, err
		}
		if !allowed {
			continue
		}
		startGeneration, err := s.Generation(ctx)
		if err != nil {
			return next, err
		}
		client, err := create()
		if err != nil {
			return next, err
		}
		response, callErr := client.Chat(ctx, "Summarize this package's purpose and public responsibilities concisely. Use only its deterministic package card.", []llm.Message{{Role: llm.RoleUser, Content: jsonText(c)}})
		closeErr := client.Close()
		if callErr != nil {
			return next, callErr
		}
		if closeErr != nil {
			return next, closeErr
		}
		if response == nil {
			return next, fmt.Errorf("empty summary response")
		}
		if err := ctx.Err(); err != nil {
			return next, err
		}
		published := false
		unlock := guard()
		err = func() error {
			current, err := s.GetNode(ctx, n.ID)
			if err != nil {
				return err
			}
			generation, err := s.Generation(ctx)
			if err != nil {
				return err
			}
			if generation != startGeneration || current.Properties["surface_digest"] != p.Surface || current.Properties["body_digest"] != body {
				return nil
			}
			generated := now().UTC()
			r := indexer.SummaryRecord{Card: c, Text: response.Content, SurfaceDigest: p.Surface, BodyDigest: body, PromptVersion: indexer.SummaryPromptVersion, Model: model, GeneratedAt: generated, Version: fmt.Sprintf("%d", generated.UnixNano())}
			props := maps.Clone(current.Properties)
			props["summary_record"] = jsonText(r)
			props["summary_text"] = r.Text
			props["summary_version"] = r.Version
			props["summary_surface_digest"] = r.SurfaceDigest
			props["summary_body_digest"] = r.BodyDigest
			props["prompt_version"] = r.PromptVersion
			props["model"] = r.Model
			props["generated_at"] = generated.Format(time.RFC3339Nano)
			props["stale"] = "false"
			delete(props, "stale_since")
			props["surface_delta"] = jsonText(indexer.SurfaceDelta{})
			published = true
			copy := *current
			copy.Properties = props
			if err := s.UpdateNode(ctx, &copy); err != nil {
				return err
			}
			_, err = q.UpdateSummaries(scope, func(st *queue.SummaryState) error {
				if st.Pending[n.ID].Surface == p.Surface {
					delete(st.Pending, n.ID)
				}
				return nil
			})
			return err
		}()
		unlock()
		if !published && err == nil {
			deferDue(now().Add(time.Duration(policy.Defaults().SettleSeconds) * time.Second))
		}
		if err != nil {
			return next, err
		}
	}
	return next, nil
}

type Status struct {
	Stale                  int     `json:"stale"`
	StalenessAgeP95Seconds float64 `json:"staleness_age_p95_seconds"`
}

func Counts(nodes []*graph.Node, now time.Time) Status {
	var ages []float64
	for _, n := range nodes {
		if n.Properties["stale"] == "true" && n.Properties["summary_text"] != "" {
			t, e := time.Parse(time.RFC3339Nano, n.Properties["stale_since"])
			if e == nil {
				ages = append(ages, max(0, now.Sub(t).Seconds()))
			}
		}
	}
	sort.Float64s(ages)
	r := Status{Stale: len(ages)}
	if len(ages) > 0 {
		r.StalenessAgeP95Seconds = ages[(len(ages)*95+99)/100-1]
	}
	return r
}
