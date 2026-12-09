// Package parsecache stores immutable, branch-independent parser artifacts in
// the caller's Badger database. It neither opens nor owns a database handle.
package parsecache

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/dgraph-io/badger/v4"

	"github.com/imyousuf/CodeEagle/internal/parser"
	"github.com/imyousuf/CodeEagle/pkg/kit/graph"
)

// Key identifies one parser/configuration's output for a path and file version.
// ParserVersion must include the parser identity (e.g. go/v1), not just v1.
// Blob is a Git OID for committed content, or a content digest for dirty input.
type Key struct{ RepositoryID, ParserVersion, ConfigHash, Path, Blob string }

func (k Key) Bytes() ([]byte, error) {
	parts := []string{k.RepositoryID, k.ParserVersion, k.ConfigHash, k.Path, k.Blob}
	for _, s := range parts {
		if s == "" || strings.ContainsRune(s, 0) {
			return nil, errors.New("parse cache key components must be nonempty and contain no NUL")
		}
	}
	return []byte("pc\x00" + strings.Join(parts, "\x00") + "\x00"), nil
}

// Binding preserves parser evidence even if graph linking later clears the
// corresponding mutable node property. Kind names the parser property/type.
type Binding struct {
	Name, FilePath, NodeID, Kind         string
	Line, Col                            int
	Qual, QualKind, ImportPath, RecvType string
}
type Entry struct {
	FilePath   string
	Language   parser.Language
	Nodes      []*graph.Node
	Edges      []*graph.Edge // local edges, not materialized cross-file resolutions
	References []Binding
	Symbols    []Binding
	Tokens     map[string][]string // node ID -> sorted unique searchable tokens
}

// The value version is independent of the caller's parser version. Gob keeps
// arbitrary filename/string bytes lossless, including non-UTF8 Git paths.
var valueMagic = []byte{'P', 'C', 2}
var legacyMagic = []byte{'P', 'C', 1}

func encode(entry *Entry, path string) ([]byte, error) {
	if entry == nil {
		return nil, errors.New("parse cache loader returned nil entry")
	}
	copy := *entry
	if copy.FilePath == "" {
		copy.FilePath = path
	}
	if copy.FilePath != path {
		return nil, errors.New("parse cache entry path does not match key")
	}
	var b bytes.Buffer
	b.Write(valueMagic)
	if err := gob.NewEncoder(&b).Encode(&copy); err != nil {
		return nil, fmt.Errorf("encode parse cache: %w", err)
	}
	return b.Bytes(), nil
}
func decode(data []byte) (*Entry, error) {
	if !bytes.HasPrefix(data, valueMagic) && !bytes.HasPrefix(data, legacyMagic) {
		return nil, errors.New("unsupported parse cache value format")
	}
	var entry Entry
	if err := gob.NewDecoder(bytes.NewReader(data[len(valueMagic):])).Decode(&entry); err != nil {
		return nil, fmt.Errorf("decode parse cache: %w", err)
	}
	return &entry, nil
}

type flight struct {
	done chan struct{}
	data []byte
	err  error
}
type Cache struct {
	db      *badger.DB
	mu      sync.Mutex
	flights map[string]*flight
}

func New(db *badger.DB) *Cache { return &Cache{db: db, flights: map[string]*flight{}} }

type readTransactionKey struct{}
type readTransaction struct {
	db  *badger.DB
	txn *badger.Txn
}

// WithReadTransaction shares the owner's snapshot with artifact lookups. The
// owner must supply a transaction from db and keep it alive until reads finish.
// A cache for a different database ignores this context value.
func WithReadTransaction(ctx context.Context, db *badger.DB, txn *badger.Txn) context.Context {
	return context.WithValue(ctx, readTransactionKey{}, readTransaction{db, txn})
}

func (c *Cache) read(ctx context.Context, key []byte) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if c.db == nil {
		return nil, false, errors.New("parse cache requires a database")
	}
	var data []byte
	read := func(txn *badger.Txn) error {
		item, err := txn.Get(key)
		if err != nil {
			return err
		}
		data, err = item.ValueCopy(nil)
		return err
	}
	var err error
	if held, ok := ctx.Value(readTransactionKey{}).(readTransaction); ok && held.db == c.db && held.txn != nil {
		err = read(held.txn)
	} else {
		err = c.db.View(read)
	}
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, false, nil
	}
	return data, err == nil, err
}

func (c *Cache) readForParse(ctx context.Context, key []byte) ([]byte, bool, error) {
	data, hit, err := c.read(ctx, key)
	// Read-only snapshots may still reference old Go artifacts. Keep Get
	// lossless, but regenerate Go evidence whenever a parser is available.
	if err == nil && hit && bytes.HasPrefix(data, legacyMagic) {
		entry, e := decode(data)
		if e != nil {
			return nil, false, e
		}
		if entry.Language == parser.LangGo {
			return nil, false, nil
		}
	}
	return data, hit, err
}
func (c *Cache) write(ctx context.Context, key, data []byte) error {
	if c.db == nil {
		return errors.New("parse cache requires a database")
	}
	return c.db.Update(func(txn *badger.Txn) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return txn.Set(key, data)
	})
}
func (c *Cache) Get(ctx context.Context, k Key) (*Entry, bool, error) {
	key, err := k.Bytes()
	if err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if c.db == nil {
		return nil, false, errors.New("parse cache requires a database")
	}
	// Decode within the value callback: gob owns its decoded strings/maps,
	// so keeping a second copy of the encoded artifact is unnecessary.
	var entry *Entry
	read := func(txn *badger.Txn) error {
		item, err := txn.Get(key)
		if err != nil {
			return err
		}
		return item.Value(func(data []byte) error {
			entry, err = decode(data)
			return err
		})
	}
	if held, ok := ctx.Value(readTransactionKey{}).(readTransaction); ok && held.db == c.db && held.txn != nil {
		err = read(held.txn)
	} else {
		err = c.db.View(read)
	}
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, false, nil
	}
	return entry, err == nil, err
}
func (c *Cache) Put(ctx context.Context, k Key, entry *Entry) error {
	key, err := k.Bytes()
	if err != nil {
		return err
	}
	data, err := encode(entry, k.Path)
	if err != nil {
		return err
	}
	return c.write(ctx, key, data)
}

// GetOrParse coalesces concurrent misses on this Cache. Parsing runs outside
// database transactions and locks. Every caller gets its own decoded copy.
// A waiting caller can cancel independently; a failed/canceled leader is not
// cached and waiters may retry. Panics still propagate, but unblock waiters.
func (c *Cache) GetOrParse(ctx context.Context, k Key, parse func(context.Context) (*Entry, error)) (*Entry, bool, error) {
	key, err := k.Bytes()
	if err != nil {
		return nil, false, err
	}
	data, hit, err := c.readForParse(ctx, key)
	if err != nil {
		return nil, false, err
	}
	if hit {
		entry, err := decode(data)
		return entry, err == nil, err
	}
	c.mu.Lock()
	if f := c.flights[string(key)]; f != nil {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-f.done:
			if f.err != nil {
				return nil, false, f.err
			}
			entry, err := decode(f.data)
			return entry, err == nil, err
		}
	}
	f := &flight{done: make(chan struct{}), err: errors.New("parse cache loader aborted")}
	c.flights[string(key)] = f
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.flights, string(key)); close(f.done); c.mu.Unlock() }()
	data, hit, err = c.readForParse(ctx, key)
	if err == nil && !hit {
		if parse == nil {
			err = errors.New("parse cache miss requires a loader")
		} else {
			var entry *Entry
			entry, err = parse(ctx)
			if err == nil {
				err = ctx.Err()
			}
			if err == nil {
				data, err = encode(entry, k.Path)
			}
			if err == nil {
				err = c.write(ctx, key, data)
			}
		}
	}
	f.data, f.err = data, err
	if err != nil {
		return nil, false, err
	}
	entry, err := decode(data)
	return entry, hit, err
}
