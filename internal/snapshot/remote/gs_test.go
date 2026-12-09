package remote

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGSRoundTrip(t *testing.T) {
	fake := newFakeGCS(t)
	s := openGSAt(t, fake, fake.URL, "")
	exerciseStore(t, s)
	if fake.multipart < 1 {
		t.Fatal("small object was not a single multipart upload")
	}
	if fake.sessionData != 0 {
		t.Fatalf("small object used %d resumable chunks", fake.sessionData)
	}
}

func TestGSPutErrorDoesNotPublish(t *testing.T) {
	fake := newFakeGCS(t)
	s := openGSAt(t, fake, fake.URL, "")
	err := s.Put(t.Context(), "bad.txt", io.MultiReader(strings.NewReader("abc"), errReader{}), -1)
	if err == nil {
		t.Fatal("expected put to fail")
	}
	if _, statErr := s.Stat(t.Context(), "bad.txt"); !errors.Is(statErr, ErrNotFound) {
		t.Fatalf("partial object visible: %v", statErr)
	}
}

func TestGSEmulatorHostWithoutScheme(t *testing.T) {
	fake := newFakeGCS(t)
	host := strings.TrimPrefix(fake.URL, "http://")
	s := openGSAt(t, fake, host, "")
	ctx := t.Context()
	if err := s.Put(ctx, "bare.txt", strings.NewReader("bare-host"), 9); err != nil {
		t.Fatal(err)
	}
	if readObject(t, s, "bare.txt") != "bare-host" {
		t.Fatal("emulator host without a scheme did not round-trip")
	}
}

func TestGSPrefixHidesOtherKeys(t *testing.T) {
	fake := newFakeGCS(t)
	ctx := t.Context()
	a := openGSAt(t, fake, fake.URL, "gs://snap/snaps/repo")
	b := openGSAt(t, fake, fake.URL, "gs://snap/other")
	if err := a.Put(ctx, "m.txt", strings.NewReader("mine"), 4); err != nil {
		t.Fatal(err)
	}
	if err := b.Put(ctx, "m.txt", strings.NewReader("theirs"), 6); err != nil {
		t.Fatal(err)
	}
	if got := readObject(t, a, "m.txt"); got != "mine" {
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

func openGSAt(t *testing.T, fake *fakeGCS, emulatorHost, raw string) Store {
	t.Helper()
	if raw == "" {
		raw = "gs://snap/pre"
	}
	// The storage client reads STORAGE_EMULATOR_HOST when the client is
	// constructed and then skips Application Default Credentials.
	t.Setenv("STORAGE_EMULATOR_HOST", emulatorHost)
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("https_proxy", "")
	s, err := Open(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// fakeGCS is an in-process Cloud Storage emulator. Objects live on disk.
// The Go client uploads with uploadType=multipart when the body fits in one
// chunk, and uploadType=resumable otherwise. Resumable chunk posts send
// X-GUploader-No-308, so an unfinished chunk must be HTTP 200 with
// X-Http-Status-Code-Override: 308. A real 308 is treated as a protocol error.
type fakeGCS struct {
	URL         string
	dir         string
	mu          sync.Mutex
	objs        map[string]*gcsObj
	uploads     map[string]*gcsUpload
	requests    []string
	multipart   int
	sessionData int
	nextID      int
}

type gcsObj struct {
	path    string
	size    int64
	updated time.Time
}

type gcsUpload struct {
	bucket string
	name   string
	path   string
	file   *os.File
	next   int64
}

func newFakeGCS(t *testing.T) *fakeGCS {
	t.Helper()
	f := &fakeGCS{
		dir:     t.TempDir(),
		objs:    map[string]*gcsObj{},
		uploads: map[string]*gcsUpload{},
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		if t.Failed() {
			f.mu.Lock()
			log := strings.Join(f.requests, "\n")
			var keys []string
			for k := range f.objs {
				keys = append(keys, k)
			}
			f.mu.Unlock()
			t.Logf("gcs objects: %q", keys)
			t.Logf("gcs requests:\n%s", log)
		}
	})
	f.URL = srv.URL
	return f
}

func (f *fakeGCS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	line := r.Method + " " + r.URL.RequestURI()
	if cr := r.Header.Get("Content-Range"); cr != "" {
		line += " " + cr
	}
	f.mu.Lock()
	f.requests = append(f.requests, line)
	f.mu.Unlock()

	escaped := r.URL.EscapedPath()
	if id, ok := strings.CutPrefix(strings.TrimPrefix(escaped, "/"), "upload/session/"); ok {
		f.session(w, r, id)
		return
	}
	if uploadType := r.URL.Query().Get("uploadType"); uploadType != "" {
		_, bucket, _ := splitGCSObject(escaped)
		switch uploadType {
		case "multipart":
			f.multipartUpload(w, r, bucket)
		case "resumable":
			f.beginResumable(w, r, bucket)
		default:
			writeGCSErr(w, http.StatusBadRequest, "unsupported uploadType "+uploadType)
		}
		return
	}
	kind, bucket, object := splitGCSObject(escaped)
	switch kind {
	case "object":
		f.jsonObject(w, r, bucket, object)
	case "list":
		f.list(w, r, bucket)
	case "xml":
		f.xmlObject(w, r, bucket, object)
	default:
		writeGCSErr(w, http.StatusNotFound, "no route for "+escaped)
	}
}

// splitGCSObject classifies a path from the JSON API or the XML API.
// JSON object names escape '/' as %2F; XML reads do the same via RawPath.
func splitGCSObject(escaped string) (kind, bucket, object string) {
	p := strings.TrimPrefix(escaped, "/")
	if strings.HasPrefix(p, "upload/session/") {
		return "session", "", strings.TrimPrefix(p, "upload/session/")
	}
	rest := strings.TrimPrefix(p, "upload/")
	rest = strings.TrimPrefix(rest, "storage/v1/")
	if loc := strings.Index(rest, "b/"); loc >= 0 && (loc == 0 || strings.Contains(rest[:loc], "storage")) {
		rest = rest[loc+2:]
		bkt, tail, found := strings.Cut(rest, "/")
		bkt, _ = url.PathUnescape(bkt)
		if !found {
			return "list", bkt, ""
		}
		if tail == "o" {
			return "list", bkt, ""
		}
		obj, ok := strings.CutPrefix(tail, "o/")
		if ok {
			obj, _ = url.PathUnescape(obj)
			return "object", bkt, obj
		}
		return "list", bkt, ""
	}
	bkt, obj, found := strings.Cut(p, "/")
	if !found {
		return "xml", bkt, ""
	}
	bkt, _ = url.PathUnescape(bkt)
	obj, _ = url.PathUnescape(obj)
	return "xml", bkt, obj
}

func (f *fakeGCS) objKey(bucket, name string) string { return bucket + "\x00" + name }

func (f *fakeGCS) multipartUpload(w http.ResponseWriter, r *http.Request, bucket string) {
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") || params["boundary"] == "" {
		writeGCSErr(w, http.StatusBadRequest, "expected multipart upload")
		return
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	meta, err := mr.NextPart()
	if err != nil {
		writeGCSErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var doc struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(meta, 1<<20)).Decode(&doc); err != nil && err != io.EOF {
		writeGCSErr(w, http.StatusBadRequest, err.Error())
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		name = doc.Name
	}
	part, err := mr.NextPart()
	if err != nil {
		writeGCSErr(w, http.StatusBadRequest, err.Error())
		return
	}
	path, size, _, err := streamToFile(f.dir, part)
	if err != nil {
		writeGCSErr(w, http.StatusBadRequest, err.Error())
		return
	}
	f.mu.Lock()
	f.objs[f.objKey(bucket, name)] = &gcsObj{path: path, size: size, updated: time.Now().UTC()}
	f.multipart++
	f.mu.Unlock()
	writeGCSObject(w, http.StatusOK, bucket, name, size)
}

func (f *fakeGCS) beginResumable(w http.ResponseWriter, r *http.Request, bucket string) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeGCSErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var doc struct {
		Name string `json:"name"`
	}
	if len(body) > 0 {
		_ = json.Unmarshal(body, &doc)
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		name = doc.Name
	}
	fh, err := os.CreateTemp(f.dir, "upload-*")
	if err != nil {
		writeGCSErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	f.mu.Lock()
	f.nextID++
	id := strconv.Itoa(f.nextID)
	f.uploads[id] = &gcsUpload{bucket: bucket, name: name, path: fh.Name(), file: fh}
	f.mu.Unlock()
	w.Header().Set("Location", "http://"+r.Host+"/upload/session/"+id)
	w.WriteHeader(http.StatusOK)
}

func (f *fakeGCS) session(w http.ResponseWriter, r *http.Request, id string) {
	start, end, total, final, empty, err := parseContentRange(r.Header.Get("Content-Range"))
	if err != nil {
		writeGCSErr(w, http.StatusBadRequest, err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	up := f.uploads[id]
	if up == nil {
		writeGCSErr(w, http.StatusNotFound, "upload session not found")
		return
	}
	if !empty {
		if start != up.next {
			writeGCSErr(w, http.StatusBadRequest, "content-range is not contiguous")
			return
		}
		want := end - start + 1
		if _, err := up.file.Seek(start, io.SeekStart); err != nil {
			writeGCSErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		n, err := io.Copy(up.file, io.LimitReader(r.Body, want))
		if err != nil {
			writeGCSErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if n != want {
			writeGCSErr(w, http.StatusBadRequest, "short chunk")
			return
		}
		up.next = end + 1
		f.sessionData++
	}
	if !final {
		// Unfinished chunk. The client sent X-GUploader-No-308 and rejects a real 308.
		w.Header().Set("X-Http-Status-Code-Override", "308")
		w.Header().Set("Range", "bytes=0-"+strconv.FormatInt(up.next-1, 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	if up.next != total {
		writeGCSErr(w, http.StatusBadRequest, "uploaded bytes do not match the object size")
		return
	}
	if err := up.file.Close(); err != nil {
		writeGCSErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	f.objs[f.objKey(up.bucket, up.name)] = &gcsObj{path: up.path, size: total, updated: time.Now().UTC()}
	delete(f.uploads, id)
	writeGCSObject(w, http.StatusOK, up.bucket, up.name, total)
}

func parseContentRange(h string) (start, end, total int64, final, empty bool, err error) {
	h = strings.TrimSpace(strings.TrimPrefix(h, "bytes "))
	if h == "" {
		return 0, 0, 0, false, false, errBadRange
	}
	if strings.HasPrefix(h, "*/") {
		total, err = strconv.ParseInt(strings.TrimPrefix(h, "*/"), 10, 64)
		return 0, -1, total, true, true, err
	}
	span, size, ok := strings.Cut(h, "/")
	if !ok {
		return 0, 0, 0, false, false, errBadRange
	}
	a, b, ok := strings.Cut(span, "-")
	if !ok {
		return 0, 0, 0, false, false, errBadRange
	}
	start, err = strconv.ParseInt(a, 10, 64)
	if err != nil {
		return 0, 0, 0, false, false, err
	}
	end, err = strconv.ParseInt(b, 10, 64)
	if err != nil {
		return 0, 0, 0, false, false, err
	}
	if size == "*" {
		return start, end, 0, false, false, nil
	}
	total, err = strconv.ParseInt(size, 10, 64)
	return start, end, total, true, false, err
}

var errBadRange = errString("bad content-range")

type errString string

func (e errString) Error() string { return string(e) }

func (f *fakeGCS) jsonObject(w http.ResponseWriter, r *http.Request, bucket, object string) {
	if r.URL.Query().Get("alt") == "media" && r.Method == http.MethodGet {
		f.xmlObject(w, r, bucket, object)
		return
	}
	f.mu.Lock()
	obj := f.objs[f.objKey(bucket, object)]
	f.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		if obj == nil {
			writeGCSErr(w, http.StatusNotFound, "No such object: "+object)
			return
		}
		writeGCSObject(w, http.StatusOK, bucket, object, obj.size)
	case http.MethodDelete:
		if obj == nil {
			writeGCSErr(w, http.StatusNotFound, "No such object: "+object)
			return
		}
		f.mu.Lock()
		delete(f.objs, f.objKey(bucket, object))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		writeGCSErr(w, http.StatusBadRequest, "unsupported "+r.Method)
	}
}

func (f *fakeGCS) list(w http.ResponseWriter, r *http.Request, bucket string) {
	if r.Method != http.MethodGet {
		writeGCSErr(w, http.StatusBadRequest, "unsupported "+r.Method)
		return
	}
	prefix := r.URL.Query().Get("prefix")
	f.mu.Lock()
	var items []gcsItem
	for k, obj := range f.objs {
		bkt, name, _ := strings.Cut(k, "\x00")
		if bkt != bucket || !strings.HasPrefix(name, prefix) {
			continue
		}
		items = append(items, gcsItem{bucket: bkt, name: name, size: obj.size, updated: obj.updated})
	}
	f.mu.Unlock()
	out := make([]gcsObjectJSON, 0, len(items))
	for _, it := range items {
		out = append(out, objectJSON(it.bucket, it.name, it.size, it.updated))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Kind  string          `json:"kind"`
		Items []gcsObjectJSON `json:"items,omitempty"`
	}{Kind: "storage#objects", Items: out})
}

type gcsItem struct {
	bucket, name string
	size         int64
	updated      time.Time
}

func (f *fakeGCS) xmlObject(w http.ResponseWriter, r *http.Request, bucket, object string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeGCSErr(w, http.StatusBadRequest, "unsupported "+r.Method)
		return
	}
	f.mu.Lock()
	obj := f.objs[f.objKey(bucket, object)]
	f.mu.Unlock()
	if obj == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(obj.size, 10))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	fh, err := os.Open(obj.path)
	if err != nil {
		return
	}
	defer fh.Close()
	_, _ = io.Copy(w, fh)
}

type gcsObjectJSON struct {
	Kind           string `json:"kind"`
	Name           string `json:"name"`
	Bucket         string `json:"bucket"`
	Generation     string `json:"generation"`
	Metageneration string `json:"metageneration"`
	Size           string `json:"size"`
	Updated        string `json:"updated"`
}

func objectJSON(bucket, name string, size int64, updated time.Time) gcsObjectJSON {
	if updated.IsZero() {
		updated = time.Now().UTC()
	}
	return gcsObjectJSON{
		Kind:           "storage#object",
		Name:           name,
		Bucket:         bucket,
		Generation:     "1",
		Metageneration: "1",
		Size:           strconv.FormatInt(size, 10),
		Updated:        updated.UTC().Format(time.RFC3339),
	}
}

func writeGCSObject(w http.ResponseWriter, code int, bucket, name string, size int64) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(objectJSON(bucket, name, size, time.Now().UTC()))
}

func writeGCSErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": msg,
			"errors": []map[string]string{{
				"message": msg,
				"domain":  "global",
				"reason":  "notFound",
			}},
		},
	})
}
