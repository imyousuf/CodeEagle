package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestBackgroundAccumulatesPathsAndFull(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p := &testJobs{states: map[string]JobState{}}
	started := make(chan JobState, 4)
	s, err := NewScheduler(ctx, p, func(_ context.Context, r Request) (JobResult, error) {
		payload, _ := json.Marshal(BackgroundWork{Paths: r.Paths, Full: r.Full})
		return JobResult{Background: payload}, nil
	}, func(ctx context.Context, j JobState) (BackgroundResult, error) {
		started <- j
		<-ctx.Done()
		return BackgroundResult{}, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i, r := range []Request{{Paths: []string{"a.go"}, Full: true}, {Paths: []string{"b.go", "a.go"}}} {
		rev, err := s.Submit(ctx, "view", r)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Wait(ctx, "view", rev); err != nil {
			t.Fatal(err)
		}
		select {
		case j := <-started:
			if i == 1 {
				var work BackgroundWork
				if err := json.Unmarshal(j.Background, &work); err != nil {
					t.Fatal(err)
				}
				if !work.Full || !reflect.DeepEqual(work.Paths, []string{"a.go", "b.go"}) {
					t.Fatalf("lost pending work: %+v", work)
				}
				if j.BackgroundFailures != 0 {
					t.Fatal("supersession counted as provider failure")
				}
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestBackgroundBackoffPersistsAndResets(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	p := &testJobs{states: map[string]JobState{"view": {View: "view", Requested: 1, Completed: 1, BackgroundRevision: 1, Background: json.RawMessage(`{}`)}}}
	type attempt struct {
		at  time.Time
		job JobState
	}
	attempts := make(chan attempt, 4)
	n := 0
	s, err := NewScheduler(ctx, p, nil, func(_ context.Context, job JobState) (BackgroundResult, error) {
		attempts <- attempt{time.Now(), job}
		n++
		if n < 3 {
			return BackgroundResult{}, errors.New("provider unavailable")
		}
		return BackgroundResult{PendingIDs: []string{"later"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var times []time.Time
	for len(times) < 3 {
		select {
		case next := <-attempts:
			if next.job.BackgroundFailures != len(times) {
				t.Fatalf("failure count not retained: %+v", next.job)
			}
			if len(times) > 0 && (next.job.BackgroundError != "provider unavailable" || next.job.BackgroundRetryAt.IsZero()) {
				t.Fatalf("failure diagnostics missing: %+v", next.job)
			}
			times = append(times, next.at)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if times[1].Sub(times[0]) < time.Second || times[2].Sub(times[1]) < 2*time.Second {
		t.Fatalf("backoff did not grow: %v", times)
	}
	for {
		jobs, _ := p.LoadJobs(ctx)
		j := jobs["view"]
		if j.BackgroundCompleted == 1 {
			if j.BackgroundFailures != 0 || j.BackgroundError != "" || !j.BackgroundRetryAt.IsZero() || j.PendingEmbeddings != 1 {
				t.Fatalf("bad completion: %+v", j)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	select {
	case <-attempts:
		t.Fatal("pending embeddings retried as an error")
	case <-time.After(100 * time.Millisecond):
	}
	if backgroundBackoff(1000) != 10*time.Minute {
		t.Fatal("backoff not capped")
	}
}
