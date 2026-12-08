package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// JobState is restartable intent. Revisions describe whole jobs, not the
// graph's per-publication generations. Background work is acknowledged only
// after it succeeds; replay is deliberately at least once.
type JobState struct {
	View                                                          string
	Request                                                       Request
	Requested, Completed, BackgroundRevision, BackgroundCompleted uint64
	Background                                                    json.RawMessage
	Output                                                        json.RawMessage
	PendingEmbeddings                                             int
	PendingIDs                                                    []string
	FileErrors                                                    []FileError
	BackgroundFailures                                            int
	BackgroundError                                               string
	BackgroundRetryAt                                             time.Time
	Error                                                         string
	Failed                                                        uint64
}
type JobResult struct {
	Background        json.RawMessage
	Output            json.RawMessage
	PendingEmbeddings int
	PendingIDs        []string
	FileErrors        []FileError
}

type BackgroundWork struct {
	// Items is an envelope for independent corpora. Empty preserves the
	// persisted single-root format used by earlier daemons.
	Items          []BackgroundWork `json:",omitempty"`
	Scope          string           `json:",omitempty"`
	Roots          []string         `json:",omitempty"`
	SummariesOnly  bool
	RetirementOnly bool `json:",omitempty"`
	Root           string
	Full           bool
	Paths          []string
	Meetings       bool
}

type BackgroundResult struct {
	PendingIDs   []string
	RetryAt      time.Time
	Continuation json.RawMessage
}

func unionStrings(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, values := range [][]string{a, b} {
		for _, value := range values {
			if !seen[value] {
				seen[value] = true
				out = append(out, value)
			}
		}
	}
	return out
}

func mergeBackground(old, next json.RawMessage) (json.RawMessage, error) {
	return MergeBackground(old, next)
}

func (w BackgroundWork) Corpora() []BackgroundWork {
	if len(w.Items) == 0 {
		return []BackgroundWork{w}
	}
	var out []BackgroundWork
	for _, item := range w.Items {
		out = append(out, item.Corpora()...)
	}
	return out
}

// MergeBackground preserves independent root/scope work across coalesced saves.
func MergeBackground(old, next json.RawMessage) (json.RawMessage, error) {
	if len(old) == 0 {
		return next, nil
	}
	if len(next) == 0 {
		return old, nil
	}
	var a, b BackgroundWork
	if err := json.Unmarshal(old, &a); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(next, &b); err != nil {
		return nil, err
	}
	items := a.Corpora()
	for _, item := range b.Corpora() {
		found := false
		for i := range items {
			if items[i].Root == item.Root && items[i].Scope == item.Scope {
				item.Paths = unionStrings(items[i].Paths, item.Paths)
				item.Roots = unionStrings(items[i].Roots, item.Roots)
				item.Full = item.Full || items[i].Full
				item.SummariesOnly = item.SummariesOnly && items[i].SummariesOnly
				items[i] = item
				found = true
				break
			}
		}
		if !found {
			items = append(items, item)
		}
	}
	if len(items) == 1 {
		return json.Marshal(items[0])
	}
	return json.Marshal(BackgroundWork{Items: items})
}

// RunBackgroundCorpora dispatches every corpus even when another has no work
// (for example, vectors on a feature branch). Continuations retain their scope.
func RunBackgroundCorpora(ctx context.Context, job JobState, run func(context.Context, JobState) (BackgroundResult, error)) (BackgroundResult, error) {
	var work BackgroundWork
	if err := json.Unmarshal(job.Background, &work); err != nil {
		return BackgroundResult{}, err
	}
	var result BackgroundResult
	retirementOnly := true
	for _, item := range work.Corpora() {
		retirementOnly = retirementOnly && item.RetirementOnly
		if err := ctx.Err(); err != nil {
			return result, err
		}
		part := job
		var err error
		part.Background, err = json.Marshal(item)
		if err != nil {
			return result, err
		}
		r, err := run(ctx, part)
		if err != nil {
			return result, err
		}
		result.PendingIDs = unionStrings(result.PendingIDs, r.PendingIDs)
		result.Continuation, err = MergeBackground(result.Continuation, r.Continuation)
		if err != nil {
			return result, err
		}
		if !r.RetryAt.IsZero() && (result.RetryAt.IsZero() || r.RetryAt.Before(result.RetryAt)) {
			result.RetryAt = r.RetryAt
		}
	}
	if retirementOnly {
		// A cleanup continuation does not reconcile embeddings. Preserve the
		// count last reported by the corpus work that preceded it.
		result.PendingIDs = job.PendingIDs
	}
	return result, nil
}

func backgroundBackoff(failures int) time.Duration {
	delay := time.Second
	for i := 1; i < failures && delay < 10*time.Minute; i++ {
		delay *= 2
	}
	return min(delay, 10*time.Minute)
}

type JobPersistence interface {
	LoadJobs(context.Context) (map[string]JobState, error)
	SaveJob(context.Context, JobState) error
}
type Scheduler struct {
	mu               sync.Mutex
	states           map[string]JobState
	due              map[string]time.Time
	store            JobPersistence
	code             func(context.Context, Request) (JobResult, error)
	background       func(context.Context, JobState) (BackgroundResult, error)
	ctx              context.Context
	cancel           context.CancelFunc
	changed          chan struct{}
	wg               sync.WaitGroup
	settle           time.Duration
	backgroundView   string
	backgroundCancel context.CancelFunc
}

func NewScheduler(parent context.Context, p JobPersistence, code func(context.Context, Request) (JobResult, error), background func(context.Context, JobState) (BackgroundResult, error)) (*Scheduler, error) {
	states, err := p.LoadJobs(parent)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	s := &Scheduler{states: states, due: map[string]time.Time{}, store: p, code: code, background: background, ctx: ctx, cancel: cancel, changed: make(chan struct{}), settle: 300 * time.Millisecond}
	for key, state := range states {
		state.Failed = 0
		state.Error = ""
		states[key] = state
	}
	s.wg.Add(2)
	go s.run(false)
	go s.run(true)
	return s, nil
}
func (s *Scheduler) signal() { close(s.changed); s.changed = make(chan struct{}) }
func (s *Scheduler) Submit(ctx context.Context, view string, r Request) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	state, exists := s.states[view]
	if !exists && len(s.states) >= 4096 {
		return 0, errors.New("view queue capacity reached")
	}
	state.View = view
	if state.Requested > state.Completed {
		r.Full = r.Full || state.Request.Full
		r.Paths = unionStrings(state.Request.Paths, r.Paths)
	}
	state.Request = r
	state.Requested++
	state.Error = ""
	state.Failed = 0
	if err := s.store.SaveJob(ctx, state); err != nil {
		return 0, err
	}
	s.states[view] = state
	if (s.backgroundView == view || s.backgroundView == view+"#meetings") && s.backgroundCancel != nil {
		s.backgroundCancel()
	}
	s.due[view] = time.Now().Add(s.settle)
	s.signal()
	return state.Requested, nil
}
func (s *Scheduler) Wait(ctx context.Context, view string, revision uint64) error {
	for {
		s.mu.Lock()
		state, ok := s.states[view]
		changed := s.changed
		s.mu.Unlock()
		if !ok || revision > state.Requested {
			return errors.New("unknown job revision")
		}
		if state.Completed >= revision {
			return nil
		}
		if state.Failed >= revision {
			return fmt.Errorf("index job failed: %s", state.Error)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-changed:
		}
	}
}
func (s *Scheduler) Close() { s.cancel(); s.wg.Wait() }
func (s *Scheduler) run(background bool) {
	defer s.wg.Done()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
		s.mu.Lock()
		var job JobState
		found := false
		for key, state := range s.states {
			ready := state.Requested > state.Completed && state.Failed < state.Requested && !time.Now().Before(s.due[key])
			if background {
				ready = state.BackgroundRevision > state.BackgroundCompleted && len(state.Background) > 0 && state.Completed >= state.Requested && !time.Now().Before(state.BackgroundRetryAt)
			}
			if ready {
				job = state
				found = true
				break
			}
		}
		jobCtx, cancel := context.WithCancel(s.ctx)
		if found && background {
			s.backgroundView = job.View
			s.backgroundCancel = cancel
		}
		s.mu.Unlock()
		if !found {
			cancel()
			continue
		}
		var result JobResult
		var backgroundResult BackgroundResult
		err := func() (err error) {
			defer func() {
				if recover() != nil {
					err = errors.New("scheduled job panicked")
				}
			}()
			if background {
				backgroundResult, err = s.background(jobCtx, job)
				return err
			}
			result, err = s.code(s.ctx, job.Request)
			return err
		}()
		superseded := jobCtx.Err() != nil
		cancel()
		if s.ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		state := s.states[job.View]
		if background {
			s.backgroundView = ""
			s.backgroundCancel = nil
			if err == nil && !backgroundResult.RetryAt.IsZero() && state.BackgroundRevision == job.BackgroundRevision {
				state.BackgroundFailures = 0
				state.BackgroundError = ""
				state.BackgroundRetryAt = backgroundResult.RetryAt
				state.PendingIDs = backgroundResult.PendingIDs
				state.PendingEmbeddings = len(state.PendingIDs)
				if state.BackgroundRevision == job.BackgroundRevision && len(backgroundResult.Continuation) > 0 {
					state.Background = backgroundResult.Continuation
				}
			} else if err == nil {
				state.BackgroundFailures = 0
				state.BackgroundError = ""
				state.BackgroundRetryAt = time.Time{}
				state.BackgroundCompleted = job.BackgroundRevision
				if state.BackgroundRevision == job.BackgroundRevision {
					state.PendingIDs = backgroundResult.PendingIDs
					state.PendingEmbeddings = len(state.PendingIDs)
					// A bounded backfill is successful. Keep its paths for the
					// next code job, without immediately scheduling another call.
					if state.PendingEmbeddings == 0 {
						state.Background = nil
					}
				}
			} else if !superseded {
				state.BackgroundFailures++
				state.BackgroundError = err.Error()
				state.BackgroundRetryAt = time.Now().Add(backgroundBackoff(state.BackgroundFailures))
			}
		} else if err != nil {
			state.Failed = job.Requested
			state.Error = err.Error()
		} else {
			state.Completed = job.Requested
			state.Output = result.Output
			state.FileErrors = result.FileErrors
			if len(result.Background) > 0 {
				merged, mergeErr := mergeBackground(state.Background, result.Background)
				if mergeErr != nil {
					// Preserve the old durable intent and fail this job rather
					// than silently losing paths from an unreadable payload.
					state.Completed = s.states[job.View].Completed
					state.Failed = job.Requested
					state.Error = mergeErr.Error()
				} else {
					state.Background = merged
					state.BackgroundRetryAt = time.Time{}
					state.BackgroundRevision = job.Requested
					if len(result.PendingIDs) > 0 {
						state.PendingIDs = unionStrings(state.PendingIDs, result.PendingIDs)
						state.PendingEmbeddings = len(state.PendingIDs)
					} else {
						state.PendingEmbeddings += result.PendingEmbeddings
					}
				}
			}
		}
		if saveErr := s.store.SaveJob(s.ctx, state); saveErr == nil {
			s.states[job.View] = state
			s.signal()
		}
		s.mu.Unlock()
	}
}
