package queue

import "testing"

func TestGlobalLinkRegisteredAndCoalesced(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for range 2 {
		if err := s.QueueGlobalLink("main"); err != nil {
			t.Fatal(err)
		}
	}
	jobs, err := s.DequeueMatching(10, []JobType{JobGlobalLink}, func(j *Job) bool { return j.Scope == "main" })
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs %v %v", jobs, err)
	}
	if err := s.Complete(jobs[0].ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.QueueGlobalLink("main"); err != nil {
		t.Fatal(err)
	}
	jobs, err = s.Dequeue(10)
	if err != nil || len(jobs) != 1 || jobs[0].Type != JobGlobalLink {
		t.Fatalf("registered %v %v", jobs, err)
	}
}
