package summaries

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/internal/config"
	"github.com/imyousuf/CodeEagle/internal/graph/embedded"
	"github.com/imyousuf/CodeEagle/internal/indexer"
	"github.com/imyousuf/CodeEagle/internal/queue"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
	"github.com/imyousuf/CodeEagle/pkg/llm"
)

type recordingClient struct {
	calls  int
	fail   bool
	during func()
}

func (c *recordingClient) Chat(context.Context, string, []llm.Message) (*llm.Response, error) {
	c.calls++
	if c.during != nil {
		c.during()
	}
	if c.fail {
		return nil, errors.New("provider failed")
	}
	return &llm.Response{Content: "A useful package."}, nil
}
func (*recordingClient) Close() error     { return nil }
func (*recordingClient) Model() string    { return "model" }
func (*recordingClient) Provider() string { return "fake" }

func TestBudgetReservationRollingHourAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue")
	q, err := queue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	policy := config.SummaryConfig{CallsPerHour: 1, DailyBudgetUSD: .2, ReservedPerCallUSD: .1}
	reserve := func(at time.Time, want bool) {
		t.Helper()
		_, err := q.UpdateSummaries("main", func(st *queue.SummaryState) error {
			_, ok := Reserve(st, policy, at)
			if ok != want {
				t.Errorf("reserve at %v=%v", at, ok)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	reserve(now, true)
	reserve(now.Add(time.Minute), false)
	q.Close()
	q, err = queue.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	reserve(now.Add(time.Hour), true)
	reserve(now.Add(2*time.Hour), false)
	reserve(now.Add(24*time.Hour), true)
}

func TestPublishRefreshDebounceAndDigestCheckedSwap(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := embedded.NewBranchStore(filepath.Join(root, "graph"), "main", []string{"main"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	q, err := queue.Open(filepath.Join(root, "queue"))
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	n := &graph.Node{ID: "pkg", Name: "pkg", Package: "pkg", Type: graph.NodePackage, FilePath: "p/p.go"}
	if err := s.AddNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	c := indexer.PackageCard{Signatures: map[string]string{"Run": "func Run()"}, Blobs: []string{"one"}}
	if err := Publish(ctx, s, q, "main", "model", n, nil, c, now, true, false, config.SummaryConfig{}); err != nil {
		t.Fatal(err)
	}
	client := &recordingClient{}
	create := func() (llm.Client, error) { return client, nil }
	guard := func() func() { return func() {} }
	refresh := func() time.Time {
		t.Helper()
		due, e := Refresh(ctx, s, q, "main", "model", "", config.SummaryConfig{}, clock, guard, create)
		if e != nil {
			t.Fatal(e)
		}
		return due
	}
	if refresh().IsZero() || client.calls != 0 {
		t.Fatal("settle made a model call")
	}
	now = now.Add(6 * time.Second)
	refresh()
	got, _ := s.GetNode(ctx, "pkg")
	if client.calls != 1 || got.Properties["stale"] != "false" || Record(got) == nil || Record(got).BodyDigest != c.BodyDigest() {
		t.Fatalf("%+v calls %d", got, client.calls)
	}
	oldVersion := got.Properties["summary_version"]
	c.Blobs = []string{"two"}
	if err := Publish(ctx, s, q, "main", "model", got, got, c, now, true, false, config.SummaryConfig{}); err != nil {
		t.Fatal(err)
	}
	refresh()
	if client.calls != 1 {
		t.Fatal("body-only refresh")
	}
	c.README = "changed docs"
	got, _ = s.GetNode(ctx, "pkg")
	if err := Publish(ctx, s, q, "main", "model", got, got, c, now, true, false, config.SummaryConfig{}); err != nil {
		t.Fatal(err)
	}
	due := refresh()
	if due.Before(now.Add(29*time.Minute)) || client.calls != 1 {
		t.Fatal("debounce ignored")
	}
	now = now.Add(31 * time.Minute)
	client.during = func() {
		current, _ := s.GetNode(ctx, "pkg")
		current.Properties["surface_digest"] = "moved"
		if err := s.UpdateNode(ctx, current); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	got, _ = s.GetNode(ctx, "pkg")
	if got.Properties["summary_version"] != oldVersion || got.Properties["stale"] != "true" {
		t.Fatal("stale model response overwrote code publication")
	}
	st, _ := q.UpdateSummaries("", nil)
	if len(st.Calls) != 2 || st.Spent != .2 {
		t.Fatalf("reservation not charged: %+v", st)
	}
}

func TestFailureKeepsReservationAndPendingIntent(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, _ := embedded.NewBranchStore(filepath.Join(root, "graph"), "main", []string{"main"})
	defer s.Close()
	q, _ := queue.Open(filepath.Join(root, "queue"))
	defer q.Close()
	now := time.Now()
	n := &graph.Node{ID: "p", Type: graph.NodePackage}
	s.AddNode(ctx, n)
	c := indexer.PackageCard{Signatures: map[string]string{}}
	if err := Publish(ctx, s, q, "main", "model", n, nil, c, now, true, true, config.SummaryConfig{}); err != nil {
		t.Fatal(err)
	}
	client := &recordingClient{fail: true}
	_, err := Refresh(ctx, s, q, "main", "model", "", config.SummaryConfig{}, func() time.Time { return now }, func() func() { return func() {} }, func() (llm.Client, error) { return client, nil })
	if err == nil {
		t.Fatal("lost provider error")
	}
	st, _ := q.UpdateSummaries("", nil)
	intent, _ := q.UpdateSummaries("main", nil)
	if st.Spent != .1 || len(intent.Pending) != 1 {
		t.Fatalf("%+v", st)
	}
}

func TestQueryPriorityAndForceStillRespectCap(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, _ := embedded.NewBranchStore(filepath.Join(root, "graph"), "main", []string{"main"})
	defer s.Close()
	q, _ := queue.Open(filepath.Join(root, "queue"))
	defer q.Close()
	now := time.Now()
	policy := config.SummaryConfig{CallsPerHour: 1}
	for _, name := range []string{"a", "b"} {
		n := &graph.Node{ID: name, Name: name, Package: name, Type: graph.NodePackage}
		s.AddNode(ctx, n)
		if err := Publish(ctx, s, q, "main", "model", n, nil, indexer.PackageCard{Signatures: map[string]string{}}, now, true, true, policy); err != nil {
			t.Fatal(err)
		}
	}
	q.UpdateSummaries("main", func(st *queue.SummaryState) error { st.Hits["b"] = 10; return nil })
	client := &recordingClient{}
	due, err := Refresh(ctx, s, q, "main", "model", "", policy, func() time.Time { return now }, func() func() { return func() {} }, func() (llm.Client, error) { return client, nil })
	if err != nil {
		t.Fatal(err)
	}
	a, _ := s.GetNode(ctx, "a")
	b, _ := s.GetNode(ctx, "b")
	if client.calls != 1 || due.IsZero() || a.Properties["summary_text"] != "" || b.Properties["summary_text"] == "" {
		t.Fatalf("priority/cap failed: calls %d a=%+v b=%+v", client.calls, a, b)
	}
}
