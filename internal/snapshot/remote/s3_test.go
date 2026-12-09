package remote

import (
	"crypto/md5"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestS3RoundTrip(t *testing.T) {
	fake := newFakeS3(t)
	s := openS3At(t, fake.URL, "")
	exerciseStore(t, s)
	if fake.putObjects < 1 {
		t.Fatal("small object was not a single PutObject")
	}
	if fake.partUploads != 0 {
		t.Fatalf("small object used %d multipart parts", fake.partUploads)
	}
	for _, raw := range fake.requests {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(raw)
		}
		if !strings.HasPrefix(u.Path, "/snap-bucket") {
			t.Fatalf("request was not path-style: %s", raw)
		}
		if strings.HasPrefix(u.Host, "snap-bucket.") {
			t.Fatalf("bucket was placed in the host: %s", raw)
		}
		if strings.Contains(raw, "aws-chunked") {
			t.Fatalf("aws-chunked request: %s", raw)
		}
	}
}

func TestS3EndpointURLS3Wins(t *testing.T) {
	primary := newFakeS3(t)
	other := newFakeS3(t)
	isolateAWS(t)
	t.Setenv("AWS_ENDPOINT_URL", other.URL)
	t.Setenv("AWS_ENDPOINT_URL_S3", primary.URL)
	ctx := t.Context()
	s, err := Open(ctx, "s3://snap-bucket/pre")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Put(ctx, "only.txt", strings.NewReader("on-s3"), 5); err != nil {
		t.Fatalf("put: %v\nprimary %v\nother %v", err, primary.requests, other.requests)
	}
	if len(other.requests) != 0 {
		t.Fatalf("AWS_ENDPOINT_URL received traffic that belongs to AWS_ENDPOINT_URL_S3: %v", other.requests)
	}
	if len(primary.requests) == 0 {
		t.Fatal("AWS_ENDPOINT_URL_S3 received no traffic")
	}
	if readObject(t, s, "only.txt") != "on-s3" {
		t.Fatal("object missing on the S3-specific endpoint")
	}
}

func TestS3PrefixHidesOtherKeys(t *testing.T) {
	fake := newFakeS3(t)
	ctx := t.Context()
	a := openS3At(t, fake.URL, "s3://snap-bucket/snaps/repo")
	b := openS3At(t, fake.URL, "s3://snap-bucket/other")
	if err := a.Put(ctx, "m.txt", strings.NewReader("mine"), 4); err != nil {
		t.Fatal(err)
	}
	if err := b.Put(ctx, "m.txt", strings.NewReader("theirs"), 6); err != nil {
		t.Fatal(err)
	}
	got := readObject(t, a, "m.txt")
	if got != "mine" {
		t.Fatalf("prefix read %q", got)
	}
	listed, err := a.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Key != "m.txt" || listed[0].Size != 4 {
		t.Fatalf("list leaked keys: %+v", listed)
	}
}

func TestS3ErrorDoesNotContainSecret(t *testing.T) {
	const leak = "supersecret-do-not-leak-0123456789"
	fake := newFakeS3(t)
	fake.failPut = true
	fake.failBody = leak
	isolateAWS(t)
	t.Setenv("AWS_SECRET_ACCESS_KEY", leak)
	t.Setenv("AWS_ENDPOINT_URL", fake.URL)
	s, err := Open(t.Context(), "s3://snap-bucket/pre")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	err = s.Put(t.Context(), "x.txt", strings.NewReader("abc"), 3)
	if err == nil {
		t.Fatal("expected put to fail")
	}
	if strings.Contains(err.Error(), leak) {
		t.Fatalf("credential leaked in error: %v", err)
	}
}

func TestS3RequiresRegionWithoutEndpoint(t *testing.T) {
	isolateAWS(t)
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	_, err := Open(t.Context(), "s3://snap-bucket/pre")
	if err == nil || !strings.Contains(err.Error(), "region") {
		t.Fatalf("got %v", err)
	}
}

func openS3At(t *testing.T, endpoint, raw string) Store {
	t.Helper()
	isolateAWS(t)
	t.Setenv("AWS_ENDPOINT_URL", endpoint)
	if raw == "" {
		raw = "s3://snap-bucket/pre"
	}
	s, err := Open(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func isolateAWS(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"config", "credentials"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAIOSFODNN7EXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")
	t.Setenv("AWS_SESSION_TOKEN", "session-token-example-value")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_DEFAULT_REGION", "us-east-1")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ENDPOINT_URL", "")
	t.Setenv("AWS_ENDPOINT_URL_S3", "")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
}

// fakeS3 is an in-process path-style S3 that stores objects on disk.
type fakeS3 struct {
	URL         string
	dir         string
	mu          sync.Mutex
	objs        map[string]*s3Obj
	uploads     map[string]*s3Upload
	requests    []string
	putObjects  int
	partUploads int
	failPut     bool
	failBody    string
	nextID      int
}

type s3Obj struct {
	path string
	size int64
	mod  time.Time
	etag string
}

type s3Upload struct {
	bucket string
	key    string
	parts  map[int]string
}

func newFakeS3(t *testing.T) *fakeS3 {
	t.Helper()
	f := &fakeS3{
		dir:     t.TempDir(),
		objs:    map[string]*s3Obj{},
		uploads: map[string]*s3Upload{},
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("s3 requests:\n%s", strings.Join(f.requests, "\n"))
		}
	})
	f.URL = srv.URL
	return f
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.URL.String())
	f.mu.Unlock()
	if enc := r.Header.Get("Content-Encoding"); strings.Contains(enc, "aws-chunked") || strings.Contains(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING") {
		http.Error(w, "streaming payload encoding is not accepted", http.StatusBadRequest)
		return
	}
	bucket, key := splitS3Path(r.URL.EscapedPath())
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.createMultipart(w, r, bucket, key)
	case r.Method == http.MethodPut && q.Get("uploadId") != "" && q.Get("partNumber") != "":
		f.uploadPart(w, r, bucket, key, q.Get("uploadId"), q.Get("partNumber"))
	case r.Method == http.MethodPost && q.Get("uploadId") != "":
		f.completeMultipart(w, r, bucket, key, q.Get("uploadId"))
	case r.Method == http.MethodDelete && q.Get("uploadId") != "":
		f.abortMultipart(w, bucket, key, q.Get("uploadId"))
	case r.Method == http.MethodGet && q.Get("list-type") == "2":
		f.list(w, r, bucket)
	case r.Method == http.MethodPut:
		f.putObject(w, r, bucket, key)
	case r.Method == http.MethodGet:
		f.getObject(w, r, bucket, key, false)
	case r.Method == http.MethodHead:
		f.getObject(w, r, bucket, key, true)
	case r.Method == http.MethodDelete:
		f.deleteObject(w, bucket, key)
	default:
		http.Error(w, "unsupported "+r.Method+" "+r.URL.RequestURI(), http.StatusBadRequest)
	}
}

func splitS3Path(escaped string) (bucket, key string) {
	p := strings.TrimPrefix(escaped, "/")
	b, rest, _ := strings.Cut(p, "/")
	bucket, _ = url.PathUnescape(b)
	key, _ = url.PathUnescape(rest)
	return bucket, key
}

func (f *fakeS3) objKey(bucket, key string) string { return bucket + "\x00" + key }

func (f *fakeS3) putObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	if f.failPut {
		writeS3Error(w, http.StatusInternalServerError, "InternalError", f.failBody)
		return
	}
	path, size, sum, err := streamToFile(f.dir, r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	etag := fmt.Sprintf("\"%x\"", sum)
	f.mu.Lock()
	f.objs[f.objKey(bucket, key)] = &s3Obj{path: path, size: size, mod: time.Now().UTC(), etag: etag}
	f.putObjects++
	f.mu.Unlock()
	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
}

func (f *fakeS3) getObject(w http.ResponseWriter, r *http.Request, bucket, key string, head bool) {
	f.mu.Lock()
	obj := f.objs[f.objKey(bucket, key)]
	f.mu.Unlock()
	if obj == nil {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(obj.size, 10))
	w.Header().Set("ETag", obj.etag)
	w.Header().Set("Last-Modified", obj.mod.Format(http.TimeFormat))
	w.WriteHeader(http.StatusOK)
	if head {
		return
	}
	fh, err := os.Open(obj.path)
	if err != nil {
		return
	}
	defer fh.Close()
	_, _ = io.Copy(w, fh)
}

func (f *fakeS3) deleteObject(w http.ResponseWriter, bucket, key string) {
	f.mu.Lock()
	delete(f.objs, f.objKey(bucket, key))
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeS3) list(w http.ResponseWriter, r *http.Request, bucket string) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	maxKeys := 1000
	if v := q.Get("max-keys"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxKeys = n
		}
	}
	token := q.Get("continuation-token")
	f.mu.Lock()
	var keys []string
	for k, obj := range f.objs {
		b, key, _ := strings.Cut(k, "\x00")
		if b != bucket || !strings.HasPrefix(key, prefix) {
			continue
		}
		_ = obj
		keys = append(keys, key)
	}
	sort.Strings(keys)
	f.mu.Unlock()
	start := 0
	if token != "" {
		n, _ := strconv.Atoi(token)
		start = n
	}
	end := start + maxKeys
	trunc := false
	if end < len(keys) {
		trunc = true
	} else {
		end = len(keys)
	}
	type item struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
		StorageClass string `xml:"StorageClass"`
	}
	var contents []item
	f.mu.Lock()
	for _, key := range keys[start:end] {
		obj := f.objs[f.objKey(bucket, key)]
		contents = append(contents, item{
			Key:          key,
			LastModified: obj.mod.Format("2006-01-02T15:04:05.000Z"),
			ETag:         obj.etag,
			Size:         obj.size,
			StorageClass: "STANDARD",
		})
	}
	f.mu.Unlock()
	resp := struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		Xmlns                 string   `xml:"xmlns,attr"`
		Name                  string   `xml:"Name"`
		Prefix                string   `xml:"Prefix"`
		KeyCount              int      `xml:"KeyCount"`
		MaxKeys               int      `xml:"MaxKeys"`
		IsTruncated           bool     `xml:"IsTruncated"`
		NextContinuationToken string   `xml:"NextContinuationToken,omitempty"`
		Contents              []item   `xml:"Contents"`
	}{
		Xmlns:       "http://s3.amazonaws.com/doc/2006-03-01/",
		Name:        bucket,
		Prefix:      prefix,
		KeyCount:    len(contents),
		MaxKeys:     maxKeys,
		IsTruncated: trunc,
		Contents:    contents,
	}
	if trunc {
		resp.NextContinuationToken = strconv.Itoa(end)
	}
	writeXML(w, http.StatusOK, resp)
}

func (f *fakeS3) createMultipart(w http.ResponseWriter, r *http.Request, bucket, key string) {
	f.mu.Lock()
	f.nextID++
	id := fmt.Sprintf("upload-%d", f.nextID)
	f.uploads[id] = &s3Upload{bucket: bucket, key: key, parts: map[int]string{}}
	f.mu.Unlock()
	writeXML(w, http.StatusOK, struct {
		XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
		Xmlns    string   `xml:"xmlns,attr"`
		Bucket   string   `xml:"Bucket"`
		Key      string   `xml:"Key"`
		UploadId string   `xml:"UploadId"`
	}{
		Xmlns:    "http://s3.amazonaws.com/doc/2006-03-01/",
		Bucket:   bucket,
		Key:      key,
		UploadId: id,
	})
}

func (f *fakeS3) uploadPart(w http.ResponseWriter, r *http.Request, bucket, key, id, num string) {
	partNum, err := strconv.Atoi(num)
	if err != nil {
		http.Error(w, "bad part", http.StatusBadRequest)
		return
	}
	path, _, sum, err := streamToFile(f.dir, r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	etag := fmt.Sprintf("\"%x\"", sum)
	f.mu.Lock()
	up := f.uploads[id]
	if up == nil || up.bucket != bucket || up.key != key {
		f.mu.Unlock()
		writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "upload not found")
		return
	}
	up.parts[partNum] = path
	f.partUploads++
	f.mu.Unlock()
	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
}

func (f *fakeS3) completeMultipart(w http.ResponseWriter, r *http.Request, bucket, key, id string) {
	var req struct {
		Parts []struct {
			PartNumber int    `xml:"PartNumber"`
			ETag       string `xml:"ETag"`
		} `xml:"Part"`
	}
	if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	up := f.uploads[id]
	if up == nil {
		f.mu.Unlock()
		writeS3Error(w, http.StatusNotFound, "NoSuchUpload", "upload not found")
		return
	}
	nums := make([]int, 0, len(up.parts))
	for n := range up.parts {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	out, err := os.CreateTemp(f.dir, "obj-*")
	if err != nil {
		f.mu.Unlock()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h := md5.New()
	var size int64
	for _, n := range nums {
		fh, err := os.Open(up.parts[n])
		if err != nil {
			out.Close()
			f.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		n, err := io.Copy(io.MultiWriter(out, h), fh)
		fh.Close()
		if err != nil {
			out.Close()
			f.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		size += n
	}
	out.Close()
	etag := fmt.Sprintf("\"%x-%d\"", h.Sum(nil), len(nums))
	f.objs[f.objKey(bucket, key)] = &s3Obj{path: out.Name(), size: size, mod: time.Now().UTC(), etag: etag}
	delete(f.uploads, id)
	f.mu.Unlock()
	writeXML(w, http.StatusOK, struct {
		XMLName  xml.Name `xml:"CompleteMultipartUploadResult"`
		Xmlns    string   `xml:"xmlns,attr"`
		Location string   `xml:"Location"`
		Bucket   string   `xml:"Bucket"`
		Key      string   `xml:"Key"`
		ETag     string   `xml:"ETag"`
	}{
		Xmlns:    "http://s3.amazonaws.com/doc/2006-03-01/",
		Location: "http://" + r.Host + "/" + bucket + "/" + key,
		Bucket:   bucket,
		Key:      key,
		ETag:     etag,
	})
}

func (f *fakeS3) abortMultipart(w http.ResponseWriter, bucket, key, id string) {
	f.mu.Lock()
	delete(f.uploads, id)
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func writeS3Error(w http.ResponseWriter, code int, name, msg string) {
	writeXML(w, code, struct {
		XMLName xml.Name `xml:"Error"`
		Code    string   `xml:"Code"`
		Message string   `xml:"Message"`
	}{Code: name, Message: msg})
}

func writeXML(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, xml.Header)
	enc := xml.NewEncoder(w)
	_ = enc.Encode(v)
}

func streamToFile(dir string, r io.Reader) (path string, size int64, sum []byte, err error) {
	fh, err := os.CreateTemp(dir, "part-*")
	if err != nil {
		return "", 0, nil, err
	}
	h := md5.New()
	n, err := io.Copy(io.MultiWriter(fh, h), r)
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(fh.Name())
		return "", 0, nil, err
	}
	return fh.Name(), n, h.Sum(nil), nil
}
