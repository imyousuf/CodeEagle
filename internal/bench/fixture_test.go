package bench

import (
	"context"
	"net/http"
	"testing"
)

type denyNetwork struct{ t *testing.T }

func (d denyNetwork) RoundTrip(r *http.Request) (*http.Response, error) {
	d.t.Errorf("benchmark fixture attempted network request: %s", r.URL.Host)
	return nil, context.Canceled
}

// A real sync/search smoke test prevents silent provider fallback or swallowed
// sync warnings from making the performance numbers look artificially good.
func TestOfflinePipeline(t *testing.T) {
	old := http.DefaultTransport
	http.DefaultTransport = denyNetwork{t}
	t.Cleanup(func() { http.DefaultTransport = old })
	f := newFixture(t, fixtureOptions(24))
	if err := f.sync(false); err != nil {
		t.Fatal(err)
	}
	s := openSnapshot(t, f)
	if s.vectors.Len() == 0 {
		t.Fatal("fake embedder produced no vectors")
	}
	if err := checkSearch(s); err != nil {
		t.Fatal(err)
	}
}
