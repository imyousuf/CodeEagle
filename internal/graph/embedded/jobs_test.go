package embedded

import (
	"context"
	"github.com/imyousuf/CodeEagle/internal/daemon"
	"testing"
)

func TestJobIntentSurvivesReopen(t *testing.T) {
	path := t.TempDir()
	ctx := context.Background()
	s, err := NewBranchStore(path, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	state := daemon.JobState{View: "/repo/worktree", Request: daemon.Request{ViewRoot: "/repo/worktree", Paths: []string{"a.go"}}, Requested: 3, Completed: 2, BackgroundRevision: 2, PendingEmbeddings: 4}
	if err := s.SaveJob(ctx, state); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewBranchStore(path, "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	jobs, err := reopened.LoadJobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := jobs[state.View]
	if got.Requested != 3 || got.Completed != 2 || got.PendingEmbeddings != 4 || len(got.Request.Paths) != 1 {
		t.Fatalf("lost restart intent: %+v", got)
	}
}
