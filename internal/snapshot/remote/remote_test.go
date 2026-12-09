package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenRejectsUnknownSchemes(t *testing.T) {
	ctx := context.Background()
	for _, raw := range []string{"", "http://bucket/key", "https://example.com/a", "ftp://bucket/key", "mem://bucket"} {
		_, err := Open(ctx, raw)
		if err == nil {
			t.Fatalf("Open(%q) succeeded", raw)
		}
		msg := err.Error()
		if raw != "" && !strings.Contains(msg, "gs://") {
			t.Fatalf("Open(%q) error %q does not name the supported schemes", raw, msg)
		}
		for _, word := range []string{"s3://", "file://"} {
			if raw != "" && !strings.Contains(msg, word) {
				t.Fatalf("Open(%q) error %q does not mention %s", raw, msg, word)
			}
		}
	}
}

func TestOpenRejectsBadLocations(t *testing.T) {
	ctx := context.Background()
	cases := []string{
		"gs://",
		"gs:///object",
		"s3://",
		"gs://bucket/../x",
		"s3://bucket/a/../../b",
		"file://",
		"file://other.example/tmp/snap",
	}
	for _, raw := range cases {
		if _, err := Open(ctx, raw); err == nil {
			t.Fatalf("Open(%q) succeeded", raw)
		}
	}
}

func TestOpenPlainPathAndFileURL(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	plain := filepath.Join(dir, "plain")
	s, err := Open(ctx, plain)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, "a.txt", strings.NewReader("plain"), 5); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	fileURL := (&url.URL{Scheme: "file", Path: plain}).String()
	s, err = Open(ctx, fileURL)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := readObject(t, s, "a.txt")
	if got != "plain" {
		t.Fatalf("file URL read %q", got)
	}

	local := (&url.URL{Scheme: "file", Host: "localhost", Path: plain}).String()
	s2, err := Open(ctx, local)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if readObject(t, s2, "a.txt") != "plain" {
		t.Fatal("localhost file URL did not see the same directory")
	}

	sub := t.TempDir()
	t.Chdir(sub)
	rel, err := Open(ctx, "relstore")
	if err != nil {
		t.Fatal(err)
	}
	defer rel.Close()
	if err := rel.Put(ctx, "b.txt", strings.NewReader("rel"), 3); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(sub, "relstore", "b.txt")); err != nil {
		t.Fatal(err)
	}
}

func TestRedactStripsSecrets(t *testing.T) {
	const leak = "supersecret-do-not-leak-0123456789"
	t.Setenv("AWS_SECRET_ACCESS_KEY", leak)
	t.Setenv("AWS_SESSION_TOKEN", "session-token-value-0123456789")
	err := redact(fmt.Errorf("s3: status 500 body %s token %s", leak, "session-token-value-0123456789"))
	if strings.Contains(err.Error(), leak) || strings.Contains(err.Error(), "session-token-value-0123456789") {
		t.Fatalf("credential leaked: %v", err)
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("redaction marker missing: %v", err)
	}
	var inner interface{ Unwrap() error }
	if !errors.As(err, &inner) {
		t.Fatal("redacted error does not unwrap")
	}
}

func TestSizedReader(t *testing.T) {
	r := &sizedReader{r: strings.NewReader("hello"), size: 5}
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "hello" {
		t.Fatalf("exact: %q %v", got, err)
	}
	short := &sizedReader{r: strings.NewReader("hi"), size: 5}
	if _, err := io.ReadAll(short); !errors.Is(err, errSize) {
		t.Fatalf("short: %v", err)
	}
	long := &sizedReader{r: strings.NewReader("hello!"), size: 5}
	if _, err := io.ReadAll(long); !errors.Is(err, errSize) {
		t.Fatalf("long: %v", err)
	}
}

func readObject(t *testing.T, s Store, key string) string {
	t.Helper()
	rc, err := s.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, rc); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}
