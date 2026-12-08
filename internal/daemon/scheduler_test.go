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
