package queue

import (
	"context"
	"encoding/json"
	"github.com/imyousuf/CodeEagle/internal/docs"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"testing"
	"time"
)

func TestModelJobsSelectableByTypeAndScope(t *testing.T) {
	s := openTestStore(t)
	for _, job := range []*Job{
		{Type: JobServiceSummary, Scope: "main", Package: "svc", ContentHash: "summary-main"},
		{Type: JobServiceSummary, Scope: "other", Package: "svc", ContentHash: "summary-other"},
		{Type: JobLLMLink, Scope: "main", ContentHash: "link-main"},
	} {
		if err := s.Enqueue(job); err != nil {
			t.Fatal(err)
		}
	}
	jobs, err := s.DequeueMatching(10, []JobType{JobServiceSummary}, func(j *Job) bool { return j.Scope == "main" })
	if err != nil || len(jobs) != 1 || jobs[0].Package != "svc" {
		t.Fatalf("selected jobs: %v %v", jobs, err)
	}
	if err := s.Complete(jobs[0].ID, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeCompletedTypes(JobDocExtract, JobImageDescribe); err != nil {
		t.Fatal(err)
	}
	if job, err := s.GetJob(jobs[0].ID); err != nil || job.Status != StatusDone {
		t.Fatalf("model completion ledger purged: %v %v", job, err)
	}
}

func TestDocumentWorkerLeavesModelJobsPending(t *testing.T) {
	pool, s := newWorkerTestPool(t)
	pool.Register(JobDocExtract, &mockHandler{fn: func(context.Context, *Job) (json.RawMessage, error) { return nil, nil }})
	for _, kind := range []JobType{JobDocExtract, JobServiceSummary, JobLLMLink} {
		if err := s.Enqueue(&Job{Type: kind, ContentHash: string(kind)}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pool.Run(ctx)
	if ctx.Err() != nil {
		t.Fatal("worker waited for unrelated pending model jobs")
	}
	for _, kind := range []JobType{JobServiceSummary, JobLLMLink} {
		pending, _, failed := s.CountByType(kind)
		if pending != 1 || failed != 0 {
			t.Fatalf("%s pending=%d failed=%d", kind, pending, failed)
		}
	}
}

func TestExtractionDoesNotPublishOverNewContent(t *testing.T) {
	store := newMockStore()
	job := &Job{ContentHash: "old", FilePaths: []string{"note.txt"}}
	if err := store.AddNode(context.Background(), &graph.Node{ID: "doc", Type: graph.NodeDocument, FilePath: "note.txt", DocComment: "new source", Properties: map[string]string{"content_hash": "new"}}); err != nil {
		t.Fatal(err)
	}
	h := NewDocExtractHandler(nil, nil, store, nil)
	h.updateNodes(context.Background(), job, &docs.ExtractionResult{Summary: "old summary"})
	if store.nodes["doc"].DocComment != "new source" {
		t.Fatal("delayed enrichment overwrote newer content")
	}
}
