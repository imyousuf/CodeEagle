package ollama

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/imyousuf/CodeEagle/pkg/kit/embedding"
)

func TestKeepAliveRequests(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opts   []Option
		suffix string
	}{
		{name: "default"},
		{"positive", []Option{WithKeepAlive(5 * time.Minute)}, `,"keep_alive":"5m0s"`},
		{"zero", []Option{WithKeepAlive(0)}, `,"keep_alive":"0s"`},
		{"negative", []Option{WithKeepAlive(-time.Second)}, `,"keep_alive":"-1s"`},
		{"last wins", []Option{WithKeepAlive(time.Minute), WithKeepAlive(0)}, `,"keep_alive":"0s"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bodies := make(chan string, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/embed" || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				body, _ := io.ReadAll(r.Body)
				bodies <- string(body)
				io.WriteString(w, `{"embeddings":[[1]]}`)
			}))
			defer server.Close()
			p, err := New(embedding.Config{OllamaBaseURL: server.URL, Model: "test"}, tc.opts...)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := p.Embed(context.Background(), []string{"doc"}); err != nil {
				t.Fatal(err)
			}
			if _, err := p.EmbedQuery(context.Background(), "query"); err != nil {
				t.Fatal(err)
			}
			if err := WarmUp(context.Background(), p); err != nil {
				t.Fatal(err)
			}
			for _, input := range []string{`["search_document: doc"]`, `["search_query: query"]`, `[]`} {
				want := `{"model":"test","input":` + input + tc.suffix + `}`
				if got := <-bodies; got != want {
					t.Errorf("got %s, want %s", got, want)
				}
			}
		})
	}
}

func TestWarmUpErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"server error", "model unavailable", http.StatusServiceUnavailable},
		{"invalid JSON", "invalid", http.StatusOK},
		{"empty embeddings", `{"embeddings":[]}`, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.status); io.WriteString(w, tc.body) }))
			defer server.Close()
			p, _ := New(embedding.Config{OllamaBaseURL: server.URL})
			err := WarmUp(context.Background(), p)
			if (err == nil) != (tc.name == "empty embeddings") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
	if err := WarmUp(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil provider")
	}
	p, _ := New(embedding.Config{}, WithHTTPClient(&http.Client{Transport: warmUpTransport{}}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := WarmUp(ctx, p); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context cancellation", err)
	}
}

type warmUpTransport struct{}

func (warmUpTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, r.Context().Err()
}
