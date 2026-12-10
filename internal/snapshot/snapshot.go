// Package snapshot publishes verified, versioned main-index archives.
package snapshot

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/internal/snapshot/remote"
	"github.com/klauspost/compress/zstd"
)

type Embedding struct {
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	Dimensions int    `json:"dimensions"`
}
type Manifest struct {
	Warnings         []string                   `json:"warnings,omitempty"`
	Format           int                        `json:"format"`
	RepositoryID     string                     `json:"repository_id"`
	IdentitySource   string                     `json:"identity_source"`
	Commit           string                     `json:"commit"`
	Branch           string                     `json:"branch"`
	CodeEagleVersion string                     `json:"codeeagle_version"`
	ParserVersions   map[parser.Language]string `json:"parser_versions"`
	Embedding        Embedding                  `json:"embedding"`
	Created          time.Time                  `json:"created"`
	Archive          string                     `json:"archive"`
	SHA256           string                     `json:"sha256"`
	CompressedBytes  int64                      `json:"compressed_bytes"`
	Sizes            map[string]int64           `json:"sizes"`
}
type counter struct{ n int64 }

func (c *counter) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }

func WriteEntry(w *tar.Writer, name string, b []byte) error {
	if e := w.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(b)), Typeflag: tar.TypeReg}); e != nil {
		return e
	}
	_, e := w.Write(b)
	return e
}

// Export streams tar -> zstd -> checksum -> Store.Put. latest is changed only
// after both the archive and its manifest have been published successfully.
func Export(ctx context.Context, store remote.Store, seed Manifest, keep int, write func(context.Context, *tar.Writer) (Manifest, error)) (Manifest, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if keep < 1 {
		return Manifest{}, fmt.Errorf("keep must be positive")
	}
	var nonce [8]byte
	if _, e := rand.Read(nonce[:]); e != nil {
		return Manifest{}, e
	}
	created := time.Now().UTC()
	base := seed.RepositoryID + "/snapshots/" + created.Format("20060102T150405.000000000Z") + "-" + hex.EncodeToString(nonce[:])
	pr, pw := io.Pipe()
	defer pr.Close()
	hash := sha256.New()
	count := &counter{}
	type result struct {
		m Manifest
		e error
	}
	done := make(chan result, 1)
	go func() {
		zw, e := zstd.NewWriter(io.MultiWriter(pw, hash, count), zstd.WithEncoderConcurrency(1))
		if e != nil {
			pw.CloseWithError(e)
			done <- result{e: e}
			return
		}
		tw := tar.NewWriter(zw)
		m, e := write(ctx, tw)
		if e == nil {
			e = tw.Close()
		}
		ze := zw.Close()
		if e == nil {
			e = ze
		}
		pw.CloseWithError(e)
		done <- result{m, e}
	}()
	err := store.Put(ctx, base+".tar.zst", pr, -1)
	if err != nil {
		cancel()
	}
	pr.CloseWithError(err)
	r := <-done
	if err != nil {
		return Manifest{}, err
	}
	if r.e != nil {
		return Manifest{}, r.e
	}
	m := r.m
	m.Format = 1
	m.Created = created
	m.Archive = base + ".tar.zst"
	m.SHA256 = hex.EncodeToString(hash.Sum(nil))
	m.CompressedBytes = count.n
	if m.RepositoryID != seed.RepositoryID || m.Commit == "" || m.Branch == "" {
		return Manifest{}, fmt.Errorf("incomplete snapshot metadata")
	}
	b, e := json.MarshalIndent(m, "", "  ")
	if e != nil {
		return Manifest{}, e
	}
	if e = store.Put(ctx, base+".json", strings.NewReader(string(b)), int64(len(b))); e != nil {
		return Manifest{}, e
	}
	latest, _ := json.Marshal(struct {
		Manifest string `json:"manifest"`
	}{base + ".json"})
	if e = store.Put(ctx, seed.RepositoryID+"/latest.json", strings.NewReader(string(latest)), int64(len(latest))); e != nil {
		return Manifest{}, e
	}
	objects, e := store.List(ctx, seed.RepositoryID+"/snapshots/")
	if e != nil {
		return m, e
	}
	var manifests []string
	for _, o := range objects {
		if strings.HasSuffix(o.Key, ".json") {
			manifests = append(manifests, o.Key)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(manifests)))
	for i, key := range manifests {
		if i < keep || key == base+".json" {
			continue
		}
		if e = store.Delete(ctx, strings.TrimSuffix(key, ".json")+".tar.zst"); e != nil && !errors.Is(e, remote.ErrNotFound) {
			return m, e
		}
		if e = store.Delete(ctx, key); e != nil && !errors.Is(e, remote.ErrNotFound) {
			return m, e
		}
	}
	return m, nil
}

func Choose(ctx context.Context, store remote.Store, repo, commit string, ancestor func(string) bool) (Manifest, error) {
	objects, e := store.List(ctx, repo+"/snapshots/")
	if e != nil {
		return Manifest{}, e
	}
	var ms []Manifest
	for _, o := range objects {
		if !strings.HasSuffix(o.Key, ".json") {
			continue
		}
		r, e := store.Get(ctx, o.Key)
		if e != nil {
			return Manifest{}, e
		}
		var m Manifest
		e = json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(&m)
		r.Close()
		if e != nil {
			return Manifest{}, e
		}
		if m.Format != 1 || m.RepositoryID != repo || !strings.HasPrefix(m.Archive, repo+"/snapshots/") {
			return Manifest{}, fmt.Errorf("invalid snapshot manifest %s", o.Key)
		}
		ms = append(ms, m)
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].Created.After(ms[j].Created) })
	if len(ms) == 0 {
		return Manifest{}, fmt.Errorf("no snapshots for repository %s", repo)
	}
	if commit != "" {
		var matches []Manifest
		for _, m := range ms {
			if m.Commit == commit || strings.HasPrefix(m.Commit, commit) {
				matches = append(matches, m)
			}
		}
		if len(matches) == 0 {
			return Manifest{}, fmt.Errorf("no snapshot for commit %s", commit)
		}
		for _, m := range matches {
			if m.Commit != matches[0].Commit {
				return Manifest{}, fmt.Errorf("ambiguous snapshot commit")
			}
		}
		return matches[0], nil
	}
	for _, m := range ms {
		if ancestor(m.Commit) {
			return m, nil
		}
	}
	return ms[0], nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(b []byte) (int, error) {
	if e := r.ctx.Err(); e != nil {
		return 0, e
	}
	return r.r.Read(b)
}

// Download verifies the entire compressed object before decoding it. Temporary
// data is discarded on every error; callers publish restored DBs only on success.
func Download(ctx context.Context, store remote.Store, m Manifest, read func(*tar.Reader) error) error {
	body, e := store.Get(ctx, m.Archive)
	if e != nil {
		return e
	}
	defer body.Close()
	file, e := os.CreateTemp("", "codeeagle-snapshot-*.zst")
	if e != nil {
		return e
	}
	defer os.Remove(file.Name())
	defer file.Close()
	hash := sha256.New()
	n, e := io.Copy(io.MultiWriter(file, hash), contextReader{ctx, body})
	if e != nil {
		return e
	}
	if n != m.CompressedBytes || hex.EncodeToString(hash.Sum(nil)) != m.SHA256 {
		return fmt.Errorf("snapshot sha256/size verification failed")
	}
	if _, e = file.Seek(0, io.SeekStart); e != nil {
		return e
	}
	zr, e := zstd.NewReader(file, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(256<<20))
	if e != nil {
		return e
	}
	defer zr.Close()
	tr := tar.NewReader(contextReader{ctx, zr})
	if e = read(tr); e != nil {
		return e
	}
	_, e = io.Copy(io.Discard, zr)
	return e
}
