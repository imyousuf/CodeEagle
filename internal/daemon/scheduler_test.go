package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSummaryContinuationIsPersistedWithoutFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p := &testJobs{states: map[string]JobState{}}
	due := time.Now().Add(700 * time.Millisecond)
	first := make(chan struct{}, 1)
	scheduler, err := NewScheduler(ctx, p, func(context.Context, Request) (JobResult, error) {
		raw, _ := json.Marshal(BackgroundWork{Root: "view"})
		return JobResult{Background: raw}, nil
	}, func(context.Context, JobState) (BackgroundResult, error) {
		first <- struct{}{}
		raw, _ := json.Marshal(BackgroundWork{Root: "view", SummariesOnly: true})
		return BackgroundResult{RetryAt: due, Continuation: raw}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer scheduler.Close()
	revision, err := scheduler.Submit(ctx, "view", Request{})
	if err != nil {
		t.Fatal(err)
	}
	if err := scheduler.Wait(ctx, "view", revision); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		jobs, _ := p.LoadJobs(ctx)
		if jobs["view"].BackgroundRetryAt.Equal(due) {
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	scheduler.Close()
	jobs, _ := p.LoadJobs(ctx)
	state := jobs["view"]
	if state.BackgroundFailures != 0 || state.BackgroundCompleted == revision || !state.BackgroundRetryAt.Equal(due) {
		t.Fatalf("continuation was lost: %+v", state)
	}
	ran := make(chan JobState, 1)
	restarted, err := NewScheduler(ctx, p, func(context.Context, Request) (JobResult, error) {
		t.Error("completed code job replayed")
		return JobResult{}, nil
	}, func(_ context.Context, j JobState) (BackgroundResult, error) {
		ran <- j
		return BackgroundResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	select {
	case j := <-ran:
		var work BackgroundWork
		if json.Unmarshal(j.Background, &work) != nil || !work.SummariesOnly || time.Now().Before(due) {
			t.Fatalf("bad continuation %+v", j)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

type testJobs struct {
	mu     sync.Mutex
	states map[string]JobState
}

func TestFailedJobDoesNotCompleteAndRetriesAfterRestart(t *testing.T) {
	p := &testJobs{states: map[string]JobState{}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := NewScheduler(ctx, p, func(context.Context, Request) (JobResult, error) { return JobResult{}, errors.New("store failed") }, func(context.Context, JobState) (BackgroundResult, error) { return BackgroundResult{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	revision, err := s.Submit(ctx, "view", Request{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Wait(ctx, "view", revision); err == nil {
		t.Fatal("failed job claimed completion")
	}
	s.Close()
	jobs, _ := p.LoadJobs(ctx)
	if jobs["view"].Completed != 0 {
		t.Fatal("failed job advanced completion")
	}
	recovered, err := NewScheduler(ctx, p, func(context.Context, Request) (JobResult, error) { return JobResult{}, nil }, func(context.Context, JobState) (BackgroundResult, error) { return BackgroundResult{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	if err := recovered.Wait(ctx, "view", revision); err != nil {
		t.Fatal(err)
	}
}

func (p *testJobs) LoadJobs(context.Context) (map[string]JobState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]JobState{}
	for k, v := range p.states {
		out[k] = v
	}
	return out, nil
}
func (p *testJobs) SaveJob(_ context.Context, j JobState) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.states[j.View] = j
	return nil
}
func TestSchedulerCoalescesAndReplaysBackground(t *testing.T) {
	p := &testJobs{states: map[string]JobState{}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var calls atomic.Int32
	entered := make(chan struct{}, 1)
	code := func(context.Context, Request) (JobResult, error) {
		calls.Add(1)
		return JobResult{Background: json.RawMessage(`{"pending":true}`), PendingEmbeddings: 2}, nil
	}
	s, err := NewScheduler(ctx, p, code, func(ctx context.Context, _ JobState) (BackgroundResult, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return BackgroundResult{}, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.Submit(ctx, "view", Request{Paths: []string{"old"}})
	if err != nil {
		t.Fatal(err)
	}
	revision, err := s.Submit(ctx, "view", Request{Paths: []string{"new"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Wait(ctx, "view", revision); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("saves not coalesced: %d", calls.Load())
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	revision, err = s.Submit(ctx, "view", Request{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Wait(ctx, "view", revision); err != nil {
		t.Fatalf("background blocked code lane: %v", err)
	}
	s.Close()
	replayed := make(chan struct{}, 1)
	resumed, err := NewScheduler(ctx, p, code, func(context.Context, JobState) (BackgroundResult, error) {
		replayed <- struct{}{}
		return BackgroundResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	select {
	case <-replayed:
	case <-ctx.Done():
		t.Fatal("background not replayed")
	}
}
