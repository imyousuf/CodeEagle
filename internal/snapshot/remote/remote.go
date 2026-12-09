// Package remote stores index snapshots in Google Cloud Storage, Amazon S3
// (including S3-compatible endpoints), or on the local filesystem.
//
// Open selects the backend from the URL scheme. Objects are streamed: a Put
// never buffers a whole snapshot. Snapshots are several gigabytes, so the
// cloud backends upload large objects as GCS resumable chunks or S3 multipart
// parts. Credentials are read by the provider SDKs and are never written to
// logs or to returned errors.
package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// uploadChunk is the GCS resumable chunk and the S3 part size. It is a
// multiple of 256 KiB, which GCS requires, and above S3's 5 MiB minimum part
// size. One chunk is the most of an object a backend holds at once.
const uploadChunk = 8 << 20

// ErrNotFound is returned by Get, Stat, and Delete when the key does not exist.
var ErrNotFound = errors.New("remote: object not found")

// errSize is returned when a reader does not yield the size passed to Put.
var errSize = errors.New("remote: object size does not match the reader")

// Info is metadata for one object. Key is relative to the store root.
type Info struct {
	Key          string
	Size         int64
	LastModified time.Time
}

// Store is a streaming object store rooted at one bucket prefix or directory.
// Keys are relative and use forward slashes. A key never contains a node id
// or an absolute path; the URL passed to Open supplies the root.
type Store interface {
	// Put writes key from r. size is the exact number of bytes, or -1 when the
	// length is not known. A size that does not match the reader is an error
	// and leaves no object.
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	// Get opens key. The caller closes the body. A missing key is ErrNotFound.
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// Stat returns metadata for key. A missing key is ErrNotFound.
	Stat(ctx context.Context, key string) (Info, error)
	// List returns objects whose key begins with prefix, ordered by key.
	// An empty prefix lists the whole store.
	List(ctx context.Context, prefix string) ([]Info, error)
	// Delete removes key. A missing key is ErrNotFound.
	Delete(ctx context.Context, key string) error
	// Close releases network clients. The file backend's Close is a no-op.
	Close() error
}

// Open returns the store addressed by rawURL.
//
//	gs://bucket/prefix     Google Cloud Storage, Application Default Credentials.
//	                       STORAGE_EMULATOR_HOST redirects the client at an emulator
//	                       and skips credentials.
//	s3://bucket/prefix     AWS SDK default chain (env, profile, then instance role).
//	                       AWS_ENDPOINT_URL_S3, or else AWS_ENDPOINT_URL, selects an
//	                       S3-compatible endpoint and forces path-style addressing.
//	file:///absolute/path  local directory, or file://localhost/absolute/path.
//	/abs or rel/path       local directory. A relative path is made absolute.
//
// Any other scheme fails with an error that names the supported ones.
func Open(ctx context.Context, rawURL string) (Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	loc, err := parseLocation(rawURL)
	if err != nil {
		return nil, err
	}
	switch loc.scheme {
	case "file":
		return openFile(loc.path)
	case "gs":
		return openGS(ctx, loc.bucket, loc.prefix)
	case "s3":
		return openS3(ctx, loc.bucket, loc.prefix)
	default:
		return nil, unsupported(loc.scheme)
	}
}

func unsupported(scheme string) error {
	return fmt.Errorf("remote: unsupported scheme %q (supported: gs://, s3://, file://, or a plain path)", scheme)
}

type location struct {
	scheme string
	bucket string
	prefix string
	path   string
}

func parseLocation(raw string) (location, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return location{}, errors.New("remote: empty URL")
	}
	if !strings.Contains(raw, "://") {
		abs, err := filepath.Abs(raw)
		if err != nil {
			return location{}, fmt.Errorf("remote: path: %w", err)
		}
		return location{scheme: "file", path: abs}, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return location{}, fmt.Errorf("remote: parse URL: %w", err)
	}
	switch scheme := strings.ToLower(u.Scheme); scheme {
	case "file":
		return parseFileURL(u)
	case "gs", "s3":
		if u.Host == "" {
			return location{}, fmt.Errorf("remote: %s URL missing bucket", scheme)
		}
		prefix := strings.Trim(u.EscapedPath(), "/")
		if prefix != "" {
			prefix, err = url.PathUnescape(prefix)
			if err != nil {
				return location{}, fmt.Errorf("remote: %s prefix: %w", scheme, err)
			}
			if err := validateRel(prefix, false); err != nil {
				return location{}, err
			}
		}
		return location{scheme: scheme, bucket: u.Host, prefix: prefix}, nil
	default:
		return location{}, unsupported(scheme)
	}
}

func parseFileURL(u *url.URL) (location, error) {
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return location{}, fmt.Errorf("remote: file URL host %q is not supported (use file:///absolute/path)", u.Host)
	}
	if u.Path == "" {
		return location{}, errors.New("remote: file URL missing path")
	}
	return location{scheme: "file", path: u.Path}, nil
}

// validateRel rejects absolute keys, backslashes, empty segments, and "." / "..".
// A trailing slash is allowed only when the value is a list prefix.
func validateRel(s string, prefix bool) error {
	if s == "" {
		if prefix {
			return nil
		}
		return errors.New("remote: empty object key")
	}
	if strings.HasPrefix(s, "/") || strings.Contains(s, "\\") {
		return fmt.Errorf("remote: key %q must be a relative slash path", s)
	}
	parts := strings.Split(s, "/")
	for i, p := range parts {
		if p == "." || p == ".." {
			return fmt.Errorf("remote: key %q must not contain %q", s, p)
		}
		trailing := prefix && i == len(parts)-1
		if p == "" && !trailing {
			return fmt.Errorf("remote: key %q contains an empty segment", s)
		}
	}
	return nil
}

// objectKey joins the store prefix and a caller key. The result uses slashes
// and cannot escape the prefix.
func objectKey(prefix, key string) (string, error) {
	if err := validateRel(key, false); err != nil {
		return "", err
	}
	if prefix == "" {
		return key, nil
	}
	return prefix + "/" + key, nil
}

// listPrefix joins the store prefix and a caller prefix for a backend listing.
func listPrefix(storePrefix, prefix string) (string, error) {
	if err := validateRel(prefix, true); err != nil {
		return "", err
	}
	switch {
	case storePrefix == "" && prefix == "":
		return "", nil
	case storePrefix == "":
		return prefix, nil
	case prefix == "":
		return storePrefix + "/", nil
	default:
		return storePrefix + "/" + prefix, nil
	}
}

// stripRoot removes the store prefix from a backend key. ok is false when the
// object lives outside this store.
func stripRoot(full, storePrefix string) (string, bool) {
	if storePrefix == "" {
		return full, full != ""
	}
	head := storePrefix + "/"
	if !strings.HasPrefix(full, head) {
		return "", false
	}
	rel := strings.TrimPrefix(full, head)
	return rel, rel != ""
}

// copyStream copies src to dst until EOF or ctx is cancelled.
// When size is non-negative the reader must yield exactly that many bytes.
func copyStream(ctx context.Context, dst io.Writer, src io.Reader, size int64) (int64, error) {
	src = &sizedReader{r: src, size: size}
	buf := make([]byte, 256<<10)
	var n int64
	for {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		nr, er := src.Read(buf)
		if nr > 0 {
			nw, ew := dst.Write(buf[:nr])
			n += int64(nw)
			if ew != nil {
				return n, ew
			}
			if nw != nr {
				return n, io.ErrShortWrite
			}
		}
		if er == io.EOF {
			return n, nil
		}
		if er != nil {
			return n, er
		}
	}
}

// sizedReader stops a Put from publishing a short or long body. A negative
// size means the length is unknown and the reader is copied through.
type sizedReader struct {
	r    io.Reader
	size int64
	n    int64
	saw  bool
}

func (s *sizedReader) Read(p []byte) (int, error) {
	if s.size < 0 {
		return s.r.Read(p)
	}
	if s.n >= s.size {
		var probe [1]byte
		pn, err := s.r.Read(probe[:])
		if pn > 0 {
			return 0, errSize
		}
		if err == io.EOF || err == nil {
			return 0, io.EOF
		}
		return 0, err
	}
	if int64(len(p)) > s.size-s.n {
		p = p[:s.size-s.n]
	}
	n, err := s.r.Read(p)
	s.n += int64(n)
	s.saw = s.saw || n > 0
	if err == io.EOF && s.n != s.size {
		if n > 0 {
			return n, errSize
		}
		return 0, errSize
	}
	return n, err
}

// secretEnv is scrubbed from errors. Values shorter than 8 characters are
// left alone so a region code or a test flag cannot blank ordinary text.
var secretEnv = []string{
	"AWS_SECRET_ACCESS_KEY",
	"AWS_ACCESS_KEY_ID",
	"AWS_SESSION_TOKEN",
	"AWS_SECURITY_TOKEN",
}

type redactedError struct {
	err error
	msg string
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// redact removes credential values from err. The provider SDKs occasionally
// echo a request or a response body; a compatible endpoint that reflects the
// Authorization material must not be able to surface it through our errors.
func redact(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, key := range secretEnv {
		v := os.Getenv(key)
		if len(v) < 8 {
			continue
		}
		msg = strings.ReplaceAll(msg, v, "[redacted]")
	}
	if msg == err.Error() {
		return err
	}
	return &redactedError{err: err, msg: msg}
}
