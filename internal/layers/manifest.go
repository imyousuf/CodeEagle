// Package layers persists sparse manifests and builds immutable parser indexes.
// Graph masking and cross-file edge resolution are consumers of this package.
package layers

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/imyousuf/CodeEagle/internal/indexer/parsecache"
)

type File struct {
	// Empty identifies legacy entries using Metadata.RepositoryID.
	RepositoryID                    string
	Blob, ParserVersion, ConfigHash string
	Deleted                         bool
}
type Metadata struct {
	Scope, RepositoryID, BaseCommit, HeadCommit string
	ParentScope                                 string
	ConfigHash                                  string
	PathPrefix, PreviousPrefix                  string
	PrefixChanged                               bool
	// RetryPaths is a JSON array so metadata remains comparable for view caches.
	RetryPaths  string
	Generation  uint64
	Partitioned bool
}
type Manifest struct {
	Metadata
	Files map[string]File
}

// Backend uses the owning graph store's snapshot and publication paths. The
// cache is shared by all builders using this backend; it owns no DB handle.
type Backend interface {
	Read(context.Context, func(*badger.Txn) error) error
	Update(context.Context, string, func(*badger.Txn) error) error
	// Apply writes a transaction without bumping the scope generation or
	// retiring a layer. Chunked manifest publication uses it so readers keep
	// the previous generation until the flip.
	Apply(context.Context, func(*badger.Txn) error) error
	Cache() *parsecache.Cache
}
type Store struct{ backend Backend }

func NewStore(b Backend) *Store { return &Store{backend: b} }

var ErrGeneration = errors.New("layer generation changed")

// errReverted means a chunked publication was undone and the previous manifest
// is visible again. Callers that were publishing turn it into ErrGeneration.
// Callers that only resume treat it as a finished cleanup.
var errReverted = errors.New("layer publication reverted")

func validScope(scope string) error {
	if scope == "" || strings.ContainsAny(scope, ":\x00") {
		return errors.New("layer scope must be nonempty and colon/NUL-free")
	}
	return nil
}
func prefix(scope string) []byte  { return []byte("m\x00" + scope + "\x00") }
func metaKey(scope string) []byte { return []byte("lm\x00" + scope + "\x00") }
func encode(v any) ([]byte, error) {
	var b bytes.Buffer
	err := gob.NewEncoder(&b).Encode(v)
	return b.Bytes(), err
}
func decode(data []byte, v any) error { return gob.NewDecoder(bytes.NewReader(data)).Decode(v) }
func metadata(txn *badger.Txn, scope string) (Metadata, error) {
	m := Metadata{Scope: scope}
	item, err := txn.Get(metaKey(scope))
	if errors.Is(err, badger.ErrKeyNotFound) {
		return m, nil
	}
	if err != nil {
		return m, err
	}
	err = item.Value(func(b []byte) error { return decode(b, &m) })
	return m, err
}
func (s *Store) Metadata(ctx context.Context, scope string) (Metadata, error) {
	if err := validScope(scope); err != nil {
		return Metadata{}, err
	}
	var m Metadata
	err := s.backend.Read(ctx, func(txn *badger.Txn) error { var err error; m, err = metadata(txn, scope); return err })
	return m, err
}
func (s *Store) Load(ctx context.Context, scope string) (Manifest, error) {
	m := Manifest{Files: map[string]File{}}
	if err := validScope(scope); err != nil {
		return m, err
	}
	err := s.backend.Read(ctx, func(txn *badger.Txn) error {
		var err error
		m.Metadata, err = metadata(txn, scope)
		if err != nil {
			return err
		}
		p, err := visiblePrefix(txn, scope)
		if err != nil {
			return err
		}
		opts := badger.DefaultIteratorOptions
		opts.Prefix = p
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek(p); it.ValidForPrefix(p); it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var f File
			if err := it.Item().Value(func(b []byte) error { return decode(b, &f) }); err != nil {
				return err
			}
			m.Files[string(it.Item().Key()[len(p):])] = f
		}
		return nil
	})
	return m, err
}
func CacheKey(m Metadata, path string, f File) parsecache.Key {
	return parsecache.Key{RepositoryID: FileRepository(m, f), ParserVersion: f.ParserVersion, ConfigHash: f.ConfigHash, Path: path, Blob: f.Blob}
}

func FileRepository(m Metadata, f File) string {
	if f.RepositoryID != "" {
		return f.RepositoryID
	}
	return m.RepositoryID
}

// Replace publishes the entire manifest atomically, or leaves it unchanged.
// expected=0 creates a layer. A manifest that fits in one transaction is
// unchanged. A larger one is journaled and applied in chunks; readers keep
// seeing the previous manifest until the metadata flip. No materialized graph
// nodes or graph indexes are written.
func (s *Store) Replace(ctx context.Context, m Manifest, expected uint64) (Manifest, error) {
	if err := validScope(m.Scope); err != nil {
		return Manifest{}, err
	}
	if m.RepositoryID == "" || strings.ContainsRune(m.RepositoryID, 0) {
		return Manifest{}, errors.New("invalid repository identity")
	}
	values := map[string][]byte{}
	type cacheCheck struct {
		path string
		key  []byte
	}
	checks := make([]cacheCheck, 0, len(m.Files))
	for path, f := range m.Files {
		if path == "" || strings.ContainsRune(path, 0) {
			return Manifest{}, errors.New("invalid manifest path")
		}
		if f.Deleted {
			if f.Blob != "" || f.ParserVersion != "" || f.ConfigHash != "" {
				return Manifest{}, errors.New("tombstone carries cache identity")
			}
		} else {
			keyBytes, err := CacheKey(m.Metadata, path, f).Bytes()
			if err != nil {
				return Manifest{}, err
			}
			checks = append(checks, cacheCheck{path: path, key: keyBytes})
		}
		value, err := encode(f)
		if err != nil {
			return Manifest{}, err
		}
		values[path] = value
	}
	if len(checks) > 0 {
		if err := s.backend.Read(ctx, func(txn *badger.Txn) error {
			for _, check := range checks {
				if err := ctx.Err(); err != nil {
					return err
				}
				if _, err := txn.Get(check.key); errors.Is(err, badger.ErrKeyNotFound) {
					return fmt.Errorf("missing parse artifact for %q", check.path)
				} else if err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return Manifest{}, err
		}
	}
	prior, resumed, err := s.settle(ctx, m.Scope)
	if err != nil {
		return Manifest{}, err
	}
	if resumed && !prior.CheckRepo && prior.Expected == expected {
		current, err := s.Load(ctx, m.Scope)
		if err != nil {
			return Manifest{}, err
		}
		if manifestSame(current, Manifest{Metadata: m.Metadata, Files: m.Files}) {
			return current, nil
		}
		expected = current.Generation
	}
	var published Metadata
	err = s.publish(ctx, m.Scope, false, "", expected, publishOpts{}, func(txn *badger.Txn) ([]layerOp, []layerKV, error) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		old, err := metadata(txn, m.Scope)
		if err != nil {
			return nil, nil, err
		}
		if old.Generation != expected {
			return nil, nil, ErrGeneration
		}
		// Once a scope uses repository partitions, whole-scope replacement
		// would erase unrelated repositories. Use ReplaceRepository instead.
		itRepo := txn.NewIterator(badger.DefaultIteratorOptions)
		pRepo := []byte("lr\x00" + m.Scope + "\x00")
		itRepo.Seek(pRepo)
		partitioned := itRepo.ValidForPrefix(pRepo)
		itRepo.Close()
		if old.Partitioned || partitioned {
			return nil, nil, errors.New("partitioned manifest requires ReplaceRepository")
		}
		if old.Generation > 0 && old.RepositoryID != m.RepositoryID {
			return nil, nil, errors.New("layer belongs to another repository")
		}
		if old.Generation == ^uint64(0) {
			return nil, nil, errors.New("layer generation overflow")
		}
		live, err := readLiveFiles(ctx, txn, m.Scope)
		if err != nil {
			return nil, nil, err
		}
		published = m.Metadata
		published.Generation = old.Generation + 1
		data, err := encode(published)
		if err != nil {
			return nil, nil, err
		}
		return fileOps(live, values), []layerKV{{Key: metaKey(m.Scope), Val: data}}, nil
	})
	if err != nil {
		return Manifest{}, err
	}
	// Return an independent value, so callers cannot mutate a published builder.
	out := Manifest{Metadata: published, Files: map[string]File{}}
	for p, f := range m.Files {
		out.Files[p] = f
	}
	return out, nil
}

// A chunked publication keeps the previous manifest readable. Prepare writes
// an immutable journal and a backup without touching live keys. Apply copies
// the journal onto live keys; readers follow the backup while that phase is
// set. The metadata flip and the phase change to cleanup are one transaction,
// so a generation is never paired with a partial file set. An incomplete
// prepare is discarded on resume, matching main's journal. An apply or cleanup
// phase resumes. A flip that loses its generation check restores the backup
// onto live keys before readers leave the backup, then reports ErrGeneration.
type layerKV struct {
	Key, Val []byte
	Del      bool
}
type layerOp struct {
	Path string
	Del  bool
	Val  []byte
}
type layerPublication struct {
	Phase       string
	Next, Total int
	Expected    uint64
	CheckRepo   bool
	RepoID      string
	Sets        []layerKV
	// VerifyUse and VerifyChildren recheck lifecycle facts at the flip.
	// ExpectUsed is the LastUsed observed when the publication was planned.
	VerifyUse, VerifyChildren bool
	ExpectUsed                time.Time
	Reverted                  bool
	// RevertStage is "clear" while live keys are removed, then "copy".
	RevertStage string
}
type publishOpts struct {
	VerifyUse, VerifyChildren bool
	ExpectUsed                time.Time
}

func layerPubKey(scope string) []byte  { return []byte("lp\x00" + scope + "\x00") }
func backupPrefix(scope string) []byte { return []byte("lb\x00" + scope + "\x00") }
func opPrefix(scope string) []byte     { return []byte("lo\x00" + scope + "\x00") }
func layerOpKey(scope string, i int) []byte {
	return []byte(fmt.Sprintf("lo\x00%s\x00%012d", scope, i))
}
func gcDeferKey(scope string) []byte {
	// gc.SweepParseCache defers while any publication\x00 key exists. The
	// extra NUL keeps this distinct from main's publication\x00<scope>\x00.
	return []byte("publication\x00\x00layer\x00" + scope + "\x00")
}

var manifestHook struct {
	sync.Mutex
	fn func(scope string, next, total int) error
}

// SetManifestChunkHook observes each committed apply chunk that is not the
// last. Tests use it to crash between chunks. The returned function restores
// the previous hook.
func SetManifestChunkHook(fn func(scope string, next, total int) error) func() {
	manifestHook.Lock()
	prev := manifestHook.fn
	manifestHook.fn = fn
	manifestHook.Unlock()
	return func() {
		manifestHook.Lock()
		manifestHook.fn = prev
		manifestHook.Unlock()
	}
}

func callManifestHook(scope string, next, total int) error {
	manifestHook.Lock()
	fn := manifestHook.fn
	manifestHook.Unlock()
	if fn == nil || next >= total {
		return nil
	}
	return fn(scope, next, total)
}

func manifestSame(got, want Manifest) bool {
	a, b := got.Metadata, want.Metadata
	a.Generation, b.Generation = 0, 0
	if a != b || len(got.Files) != len(want.Files) {
		return false
	}
	for p, f := range want.Files {
		if got.Files[p] != f {
			return false
		}
	}
	return true
}

func visiblePrefix(txn *badger.Txn, scope string) ([]byte, error) {
	st, err := publicationIn(txn, scope)
	if err != nil {
		return nil, err
	}
	if st != nil && (st.Phase == "apply" || st.Phase == "revert") {
		return backupPrefix(scope), nil
	}
	return prefix(scope), nil
}

func publicationIn(txn *badger.Txn, scope string) (*layerPublication, error) {
	item, err := txn.Get(layerPubKey(scope))
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st layerPublication
	err = item.Value(func(b []byte) error { return decode(b, &st) })
	return &st, err
}

func putPublication(txn *badger.Txn, scope string, st layerPublication) error {
	data, err := encode(st)
	if err != nil {
		return err
	}
	return txn.Set(layerPubKey(scope), data)
}

func writeKVs(txn *badger.Txn, sets []layerKV) error {
	for _, kv := range sets {
		var err error
		if kv.Del {
			err = txn.Delete(kv.Key)
		} else {
			err = txn.Set(kv.Key, kv.Val)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func fileOps(old, next map[string][]byte) []layerOp {
	paths := make([]string, 0, len(old)+len(next))
	seen := map[string]struct{}{}
	for p := range old {
		seen[p] = struct{}{}
		paths = append(paths, p)
	}
	for p := range next {
		if _, ok := seen[p]; !ok {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	var ops []layerOp
	for _, p := range paths {
		nv, hasNew := next[p]
		ov, hasOld := old[p]
		if hasNew && hasOld && bytes.Equal(nv, ov) {
			continue
		}
		if !hasNew {
			ops = append(ops, layerOp{Path: p, Del: true})
			continue
		}
		ops = append(ops, layerOp{Path: p, Val: append([]byte(nil), nv...)})
	}
	return ops
}

func readLiveFiles(ctx context.Context, txn *badger.Txn, scope string) (map[string][]byte, error) {
	out := map[string][]byte{}
	p := prefix(scope)
	opts := badger.DefaultIteratorOptions
	opts.Prefix = p
	it := txn.NewIterator(opts)
	defer it.Close()
	for it.Seek(p); it.ValidForPrefix(p); it.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		val, err := it.Item().ValueCopy(nil)
		if err != nil {
			return nil, err
		}
		out[string(it.Item().Key()[len(p):])] = val
	}
	return out, nil
}

func applyLiveOps(txn *badger.Txn, scope string, ops []layerOp) error {
	for _, op := range ops {
		key := append(prefix(scope), []byte(op.Path)...)
		var err error
		if op.Del {
			err = txn.Delete(key)
		} else {
			err = txn.Set(key, op.Val)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) readPublication(ctx context.Context, scope string) (*layerPublication, error) {
	var st *layerPublication
	err := s.backend.Read(ctx, func(txn *badger.Txn) error {
		var err error
		st, err = publicationIn(txn, scope)
		return err
	})
	return st, err
}

// Resume finishes every interrupted layer publication. An incomplete prepare
// is dropped and the previous manifest stays in place. Apply and cleanup
// continue from the durable cursor.
func (s *Store) Resume(ctx context.Context) error {
	var scopes []string
	err := s.backend.Read(ctx, func(txn *badger.Txn) error {
		p := []byte("lp\x00")
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek(p); it.ValidForPrefix(p); it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := string(it.Item().Key())
			scopes = append(scopes, strings.TrimSuffix(strings.TrimPrefix(key, "lp\x00"), "\x00"))
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, scope := range scopes {
		if _, _, err := s.settle(ctx, scope); err != nil {
			return err
		}
	}
	return nil
}

// settle completes or discards the scope's publication. resumed is true when
// an apply/cleanup phase was driven to the flip, so the caller's expected
// generation may now be stale.
func (s *Store) settle(ctx context.Context, scope string) (layerPublication, bool, error) {
	st, err := s.readPublication(ctx, scope)
	if err != nil || st == nil {
		return layerPublication{}, false, err
	}
	if st.Phase == "prepare" {
		return *st, false, s.abortPublication(ctx, scope)
	}
	if err := s.drivePublication(ctx, scope); err != nil {
		if errors.Is(err, errReverted) {
			return layerPublication{}, false, nil
		}
		return *st, false, err
	}
	return *st, true, nil
}

func (s *Store) publish(ctx context.Context, scope string, checkRepo bool, repo string, expected uint64, opt publishOpts, build func(*badger.Txn) ([]layerOp, []layerKV, error)) error {
	var ops []layerOp
	var sets []layerKV
	err := s.backend.Update(ctx, scope, func(txn *badger.Txn) error {
		var err error
		ops, sets, err = build(txn)
		if err != nil {
			return err
		}
		if err := applyLiveOps(txn, scope, ops); err != nil {
			return err
		}
		return writeKVs(txn, sets)
	})
	if !errors.Is(err, badger.ErrTxnTooBig) {
		return err
	}
	return s.publishChunked(ctx, scope, layerPublication{
		Phase: "prepare", Expected: expected, CheckRepo: checkRepo, RepoID: repo, Sets: sets,
		VerifyUse: opt.VerifyUse, VerifyChildren: opt.VerifyChildren, ExpectUsed: opt.ExpectUsed,
	}, ops)
}

func (s *Store) publishChunked(ctx context.Context, scope string, st layerPublication, ops []layerOp) error {
	var live map[string][]byte
	err := s.backend.Read(ctx, func(txn *badger.Txn) error {
		var err error
		live, err = readLiveFiles(ctx, txn, scope)
		return err
	})
	if err != nil {
		return err
	}
	st.Total = len(ops)
	if err := s.backend.Apply(ctx, func(txn *badger.Txn) error {
		if err := putPublication(txn, scope, st); err != nil {
			return err
		}
		return txn.Set(gcDeferKey(scope), []byte{1})
	}); err != nil {
		return err
	}
	paths := make([]string, 0, len(live))
	for p := range live {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	if err := s.writeBackup(ctx, scope, paths, live); err != nil {
		return err
	}
	if err := s.writeOps(ctx, scope, ops); err != nil {
		return err
	}
	if err := s.backend.Apply(ctx, func(txn *badger.Txn) error {
		cur, err := publicationIn(txn, scope)
		if err != nil || cur == nil {
			return err
		}
		cur.Phase = "apply"
		cur.Next = 0
		cur.Total = len(ops)
		return putPublication(txn, scope, *cur)
	}); err != nil {
		return err
	}
	err = s.drivePublication(ctx, scope)
	if errors.Is(err, errReverted) {
		return ErrGeneration
	}
	return err
}

func (s *Store) writeBackup(ctx context.Context, scope string, paths []string, live map[string][]byte) error {
	return s.writeBounded(ctx, len(paths), func(txn *badger.Txn, start, budget int) (int, error) {
		n := 0
		for start+n < len(paths) && (budget <= 0 || n < budget) {
			p := paths[start+n]
			if err := txn.Set(append(backupPrefix(scope), []byte(p)...), live[p]); err != nil {
				if errors.Is(err, badger.ErrTxnTooBig) && n > 0 {
					break
				}
				return n, err
			}
			n++
		}
		if n == 0 {
			return 0, badger.ErrTxnTooBig
		}
		return n, nil
	})
}

func (s *Store) writeOps(ctx context.Context, scope string, ops []layerOp) error {
	return s.writeBounded(ctx, len(ops), func(txn *badger.Txn, start, budget int) (int, error) {
		n := 0
		for start+n < len(ops) && (budget <= 0 || n < budget) {
			data, err := encode(ops[start+n])
			if err != nil {
				return n, err
			}
			if err := txn.Set(layerOpKey(scope, start+n), data); err != nil {
				if errors.Is(err, badger.ErrTxnTooBig) && n > 0 {
					break
				}
				return n, err
			}
			n++
		}
		if n == 0 && start < len(ops) {
			return 0, badger.ErrTxnTooBig
		}
		return n, nil
	})
}

// writeBounded commits as many items as fit. A cursor is not stored: these
// rows belong to prepare, which resume discards unless the apply phase was
// reached.
func (s *Store) writeBounded(ctx context.Context, total int, write func(*badger.Txn, int, int) (int, error)) error {
	start := 0
	budget := 0
	for start < total {
		if err := ctx.Err(); err != nil {
			return err
		}
		var wrote int
		err := s.backend.Apply(ctx, func(txn *badger.Txn) error {
			n, err := write(txn, start, budget)
			wrote = n
			return err
		})
		if errors.Is(err, badger.ErrTxnTooBig) && wrote > 1 {
			budget = wrote / 2
			continue
		}
		if err != nil {
			return err
		}
		if wrote == 0 {
			return badger.ErrTxnTooBig
		}
		start += wrote
		budget = 0
	}
	return nil
}

func (s *Store) markRevert(ctx context.Context, scope string) error {
	return s.backend.Apply(ctx, func(txn *badger.Txn) error {
		st, err := publicationIn(txn, scope)
		if err != nil || st == nil || st.Phase != "apply" {
			return err
		}
		st.Phase = "revert"
		st.Reverted = true
		st.RevertStage = "clear"
		st.Next = 0
		st.Total = 0
		return putPublication(txn, scope, *st)
	})
}

// revertChunk restores the backed-up manifest. Live keys may already contain a
// partial apply; readers stay on the backup until every live key matches it.
func (s *Store) revertChunk(ctx context.Context, scope string) error {
	st, err := s.readPublication(ctx, scope)
	if err != nil || st == nil || st.Phase != "revert" {
		return err
	}
	if st.RevertStage == "copy" {
		return s.copyBackupChunk(ctx, scope)
	}
	if err := s.deletePrefix(ctx, prefix(scope)); err != nil {
		return err
	}
	return s.backend.Apply(ctx, func(txn *badger.Txn) error {
		st, err := publicationIn(txn, scope)
		if err != nil || st == nil || st.Phase != "revert" {
			return err
		}
		p := backupPrefix(scope)
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		opts.Prefix = p
		it := txn.NewIterator(opts)
		total := 0
		for it.Seek(p); it.ValidForPrefix(p); it.Next() {
			if err := ctx.Err(); err != nil {
				it.Close()
				return err
			}
			total++
		}
		it.Close()
		st.RevertStage = "copy"
		st.Next = 0
		st.Total = total
		return putPublication(txn, scope, *st)
	})
}

func (s *Store) copyBackupChunk(ctx context.Context, scope string) error {
	budget := 0
	for {
		var wrote int
		err := s.backend.Apply(ctx, func(txn *badger.Txn) error {
			st, err := publicationIn(txn, scope)
			if err != nil || st == nil || st.Phase != "revert" || st.RevertStage != "copy" {
				return err
			}
			if st.Next >= st.Total {
				st.Phase = "cleanup"
				return putPublication(txn, scope, *st)
			}
			p := backupPrefix(scope)
			opts := badger.DefaultIteratorOptions
			opts.Prefix = p
			it := txn.NewIterator(opts)
			limit := budget
			if limit <= 0 {
				limit = 128
			}
			type pair struct {
				rel string
				val []byte
			}
			var batch []pair
			i := 0
			for it.Seek(p); it.ValidForPrefix(p) && len(batch) < limit; it.Next() {
				if i < st.Next {
					i++
					continue
				}
				val, err := it.Item().ValueCopy(nil)
				if err != nil {
					it.Close()
					return err
				}
				batch = append(batch, pair{rel: string(it.Item().Key()[len(p):]), val: val})
			}
			it.Close()
			n := 0
			for _, item := range batch {
				if err := txn.Set(append(prefix(scope), []byte(item.rel)...), item.val); err != nil {
					if errors.Is(err, badger.ErrTxnTooBig) && n > 0 {
						break
					}
					return err
				}
				n++
			}
			wrote = n
			if n == 0 && st.Next < st.Total {
				return badger.ErrTxnTooBig
			}
			st.Next += n
			if st.Next >= st.Total {
				st.Phase = "cleanup"
			}
			return putPublication(txn, scope, *st)
		})
		if errors.Is(err, badger.ErrTxnTooBig) && wrote > 1 {
			budget = wrote / 2
			continue
		}
		return err
	}
}

func (s *Store) drivePublication(ctx context.Context, scope string) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		st, err := s.readPublication(ctx, scope)
		if err != nil || st == nil {
			return err
		}
		switch st.Phase {
		case "prepare":
			return errors.New("layer publication is incomplete")
		case "cleanup":
			reverted := st.Reverted
			if err := s.cleanupPublication(ctx, scope); err != nil {
				return err
			}
			if reverted {
				return errReverted
			}
			return nil
		case "revert":
			beforeStage, beforeNext := st.RevertStage, st.Next
			if err := s.revertChunk(ctx, scope); err != nil {
				return err
			}
			st, err = s.readPublication(ctx, scope)
			if err != nil || st == nil {
				return err
			}
			if st.Phase == "revert" && st.RevertStage == beforeStage && st.Next == beforeNext {
				return errors.New("layer publication made no progress")
			}
		case "apply":
			if st.Next >= st.Total {
				err := s.flipPublication(ctx, scope)
				if errors.Is(err, ErrGeneration) {
					if err := s.markRevert(ctx, scope); err != nil {
						return err
					}
					continue
				}
				if err != nil {
					return err
				}
				continue
			}
			before := st.Next
			if err := s.applyChunk(ctx, scope); err != nil {
				return err
			}
			st, err = s.readPublication(ctx, scope)
			if err != nil || st == nil {
				return err
			}
			if st.Next <= before {
				return errors.New("layer publication made no progress")
			}
			if err := callManifestHook(scope, st.Next, st.Total); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown layer publication phase %q", st.Phase)
		}
	}
}

func (s *Store) applyChunk(ctx context.Context, scope string) error {
	budget := 0
	for {
		var wrote int
		err := s.backend.Apply(ctx, func(txn *badger.Txn) error {
			st, err := publicationIn(txn, scope)
			if err != nil || st == nil {
				return err
			}
			if st.Phase != "apply" {
				return nil
			}
			next := st.Next
			n := 0
			for next < st.Total && (budget <= 0 || n < budget) {
				item, err := txn.Get(layerOpKey(scope, next))
				if err != nil {
					return err
				}
				var op layerOp
				if err := item.Value(func(b []byte) error { return decode(b, &op) }); err != nil {
					return err
				}
				key := append(prefix(scope), []byte(op.Path)...)
				var werr error
				if op.Del {
					werr = txn.Delete(key)
				} else {
					werr = txn.Set(key, op.Val)
				}
				if errors.Is(werr, badger.ErrTxnTooBig) && n > 0 {
					break
				}
				if werr != nil {
					return werr
				}
				next++
				n++
			}
			wrote = n
			if n == 0 && st.Next < st.Total {
				return badger.ErrTxnTooBig
			}
			st.Next = next
			return putPublication(txn, scope, *st)
		})
		if errors.Is(err, badger.ErrTxnTooBig) && wrote > 1 {
			budget = wrote / 2
			continue
		}
		return err
	}
}

func (s *Store) flipPublication(ctx context.Context, scope string) error {
	return s.backend.Update(ctx, scope, func(txn *badger.Txn) error {
		st, err := publicationIn(txn, scope)
		if err != nil || st == nil {
			return err
		}
		if st.Phase != "apply" || st.Next != st.Total {
			return errors.New("layer publication is not ready")
		}
		if st.VerifyChildren {
			if err := childBlocks(ctx, txn, st.RepoID, scope); err != nil {
				return err
			}
		}
		if st.CheckRepo {
			state, err := repositoryState(txn, scope, st.RepoID)
			if err != nil {
				return err
			}
			if state.Generation != st.Expected {
				return ErrGeneration
			}
			if st.VerifyUse && !state.LastUsed.Equal(st.ExpectUsed) {
				return ErrGeneration
			}
		} else {
			old, err := metadata(txn, scope)
			if err != nil {
				return err
			}
			if old.Generation != st.Expected {
				return ErrGeneration
			}
		}
		if err := writeKVs(txn, st.Sets); err != nil {
			return err
		}
		if err := txn.Delete(gcDeferKey(scope)); err != nil {
			return err
		}
		st.Phase = "cleanup"
		return putPublication(txn, scope, *st)
	})
}

func (s *Store) cleanupPublication(ctx context.Context, scope string) error {
	if err := s.deletePrefix(ctx, backupPrefix(scope)); err != nil {
		return err
	}
	if err := s.deletePrefix(ctx, opPrefix(scope)); err != nil {
		return err
	}
	return s.backend.Apply(ctx, func(txn *badger.Txn) error {
		if err := txn.Delete(layerPubKey(scope)); err != nil {
			return err
		}
		return txn.Delete(gcDeferKey(scope))
	})
}

func (s *Store) abortPublication(ctx context.Context, scope string) error {
	if err := s.deletePrefix(ctx, backupPrefix(scope)); err != nil {
		return err
	}
	if err := s.deletePrefix(ctx, opPrefix(scope)); err != nil {
		return err
	}
	return s.backend.Apply(ctx, func(txn *badger.Txn) error {
		if err := txn.Delete(layerPubKey(scope)); err != nil {
			return err
		}
		return txn.Delete(gcDeferKey(scope))
	})
}

func (s *Store) deletePrefix(ctx context.Context, p []byte) error {
	budget := 128
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var n int
		err := s.backend.Apply(ctx, func(txn *badger.Txn) error {
			opts := badger.DefaultIteratorOptions
			opts.PrefetchValues = false
			opts.Prefix = p
			it := txn.NewIterator(opts)
			var keys [][]byte
			for it.Seek(p); it.ValidForPrefix(p) && len(keys) < budget; it.Next() {
				keys = append(keys, it.Item().KeyCopy(nil))
			}
			it.Close()
			for _, key := range keys {
				if err := txn.Delete(key); err != nil {
					return err
				}
			}
			n = len(keys)
			return nil
		})
		if errors.Is(err, badger.ErrTxnTooBig) && budget > 1 {
			budget /= 2
			continue
		}
		if err != nil || n == 0 {
			return err
		}
	}
}
