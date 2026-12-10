package vectorstore

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"github.com/coder/hnsw"
	"github.com/dgraph-io/badger/v4"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// SnapshotMain rebuilds only the rooted HNSW labels, so cached worktree or
// meeting vectors cannot enter a main-only archive. No model calls are made.
func (b *BadgerPersistence) SnapshotMain(ctx context.Context, namespace string, nodes map[string]bool, visit func([]byte, []byte) error, index func(io.Reader, int64) error) error {
	var keys []string
	accept := func(k string) bool {
		switch {
		case strings.HasPrefix(k, prefixChunk):
			key := strings.TrimPrefix(k, prefixChunk)
			cut := strings.LastIndexByte(key, ':')
			if cut >= 0 && nodes[key[:cut]] {
				keys = append(keys, key)
				return true
			}
		case strings.HasPrefix(k, prefixText):
			return nodes[strings.TrimPrefix(k, prefixText)]
		case strings.HasPrefix(k, prefixChunkMeta):
			key := strings.TrimPrefix(k, prefixChunkMeta)
			id, _, _ := strings.Cut(key, "\x00")
			return nodes[id]
		}
		return false
	}
	if e := b.Backup(ctx, namespace, accept, visit); e != nil {
		return e
	}
	in, e := b.OpenIndex()
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	defer in.Close()
	source := hnsw.NewGraph[string]()
	source.Distance = hnsw.CosineDistance
	if e = source.Import(bufio.NewReader(in)); e != nil {
		return fmt.Errorf("read HNSW snapshot: %w", e)
	}
	// Preserve topology (and avoid a rebuild) when the saved HNSW already
	// contains exactly the rooted main chunks.
	complete := len(keys) == source.Len()
	for _, key := range keys {
		if _, ok := source.Lookup(key); !ok {
			complete = false
			break
		}
	}
	if complete {
		if file, ok := in.(*os.File); ok {
			info, e := file.Stat()
			if e != nil {
				return e
			}
			if _, e = file.Seek(0, io.SeekStart); e != nil {
				return e
			}
			return index(file, info.Size())
		}
	}
	selected := hnsw.NewGraph[string]()
	selected.M = 16
	selected.EfSearch = 40
	selected.Distance = hnsw.CosineDistance
	for _, key := range keys {
		if e = ctx.Err(); e != nil {
			return e
		}
		if v, ok := source.Lookup(key); ok {
			selected.Add(hnsw.MakeNode(key, v))
		}
	}
	out, e := os.CreateTemp("", "codeeagle-hnsw-*")
	if e != nil {
		return e
	}
	defer out.Close()
	defer os.Remove(out.Name())
	if e = selected.Export(out); e != nil {
		return e
	}
	size, e := out.Seek(0, io.SeekCurrent)
	if e != nil {
		return e
	}
	if _, e = out.Seek(0, io.SeekStart); e != nil {
		return e
	}
	return index(out, size)
}

func (vs *VectorStore) SnapshotMain(ctx context.Context, namespace string, nodes map[string]bool, visit func([]byte, []byte) error, index func(io.Reader, int64) error) error {
	if vs == nil || vs.persistence == nil {
		return nil
	}
	return vs.persistence.SnapshotMain(ctx, namespace, nodes, visit, index)
}

type atomicIndex struct {
	file   *os.File
	target string
	failed error
}

func newAtomicIndex(path string) (io.WriteCloser, error) {
	f, e := os.CreateTemp(filepath.Dir(path), ".vec-index-*")
	if e != nil {
		return nil, e
	}
	return &atomicIndex{file: f, target: path}, nil
}
func (w *atomicIndex) Write(b []byte) (int, error) {
	n, e := w.file.Write(b)
	if e != nil {
		w.failed = e
	}
	return n, e
}
func (w *atomicIndex) Close() error {
	defer os.Remove(w.file.Name())
	if w.failed != nil {
		w.file.Close()
		return w.failed
	}
	if e := w.file.Sync(); e != nil {
		w.file.Close()
		return e
	}
	if e := w.file.Close(); e != nil {
		return e
	}
	if e := os.Rename(w.file.Name(), w.target); e != nil {
		return e
	}
	dir, e := os.Open(filepath.Dir(w.target))
	if e != nil {
		return e
	}
	defer dir.Close()
	return dir.Sync()
}

// Backup copies a quiescent vector persistence. The owner must pause its
// background vector lane (or hold the direct database lease) for this call.
// Only metadata for the main namespace is included. Chunk/cache entries are
// validated against main's node IDs by the caller's accept predicate.
func (b *BadgerPersistence) Backup(ctx context.Context, namespace string, accept func(string) bool, visit func([]byte, []byte) error) error {
	return b.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			item := it.Item()
			k := string(item.Key())
			if !accept(k) && k != prefixMeta+namespace {
				continue
			}
			if e := item.Value(func(v []byte) error { return visit(item.Key(), v) }); e != nil {
				return e
			}
		}
		return nil
	})
}
func (vs *VectorStore) Backup(ctx context.Context, namespace string, accept func(string) bool, visit func([]byte, []byte) error, index func(io.Reader) error) error {
	if vs == nil || vs.persistence == nil {
		return nil
	}
	if err := vs.persistence.Backup(ctx, namespace, accept, visit); err != nil {
		return err
	}
	f, err := vs.persistence.OpenIndex()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	return index(f)
}

func (b *BadgerPersistence) Restore(ctx context.Context, read func(func([]byte, []byte) error) error) error {
	wb := b.db.NewWriteBatch()
	defer wb.Cancel()
	if e := read(func(k, v []byte) error {
		if e := ctx.Err(); e != nil {
			return e
		}
		return wb.Set(k, v)
	}); e != nil {
		return e
	}
	return wb.Flush()
}
