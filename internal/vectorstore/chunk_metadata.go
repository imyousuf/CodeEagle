package vectorstore

import (
	"bytes"
	"encoding/json"
	"github.com/dgraph-io/badger/v4"
	kit "github.com/imyousuf/CodeEagle/pkg/kit/vectorstore"
	"strings"
)

func metadataKey(key string) []byte {
	cut := strings.LastIndexByte(key, ':')
	if cut < 0 {
		return []byte(prefixChunkMeta + key)
	}
	return []byte(prefixChunkMeta + key[:cut] + "\x00" + key[cut+1:])
}

func (b *BadgerPersistence) MissingMetadata(cursor string, limit int) ([]string, string, error) {
	var keys []string
	var next string
	err := b.db.View(func(txn *badger.Txn) error {
		prefix := []byte(prefixChunk)
		start := []byte(prefixChunk + cursor)
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()
		inspected := 0
		for it.Seek(start); it.ValidForPrefix(prefix); it.Next() {
			if cursor != "" && bytes.Equal(it.Item().Key(), start) {
				continue
			}
			if inspected == limit {
				break
			}
			inspected++
			key := strings.TrimPrefix(string(it.Item().Key()), prefixChunk)
			next = key
			if _, err := txn.Get(metadataKey(key)); err == badger.ErrKeyNotFound {
				keys = append(keys, key)
			} else if err != nil {
				return err
			}
		}
		if !it.ValidForPrefix(prefix) {
			next = ""
		}
		return nil
	})
	return keys, next, err
}
func (b *BadgerPersistence) SetChunkMetadata(key string, m kit.ChunkMetadata) (bool, error) {
	written := false
	err := b.db.Update(func(txn *badger.Txn) error {
		if _, err := txn.Get([]byte(prefixChunk + key)); err == badger.ErrKeyNotFound {
			return nil
		} else if err != nil {
			return err
		}
		cut := strings.LastIndexByte(key, ':')
		if cut < 0 {
			return nil
		}
		item, err := txn.Get([]byte(prefixText + key[:cut]))
		if err == badger.ErrKeyNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		hash, err := item.ValueCopy(nil)
		if err != nil {
			return err
		}
		if string(hash) != m.TextHash {
			return nil
		}
		data, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if err = txn.Set(metadataKey(key), data); err != nil {
			return err
		}
		written = true
		return nil
	})
	return written, err
}

func putChunkMetadata(txn *badger.Txn, key string, c ChunkEntry) error {
	if c.TextHash == "" {
		return nil
	}
	b, err := json.Marshal(kit.ChunkMetadata{FilePath: c.FilePath, TextHash: c.TextHash})
	if err != nil {
		return err
	}
	return txn.Set(metadataKey(key), b)
}
func (b *BadgerPersistence) EachChunkMetadata(fn func(string, kit.ChunkMetadata)) error {
	return b.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		prefix := []byte(prefixChunkMeta)
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			var m kit.ChunkMetadata
			if err := it.Item().Value(func(v []byte) error { return json.Unmarshal(v, &m) }); err != nil {
				return err
			}
			key := string(it.Item().Key()[len(prefix):])
			cut := strings.LastIndexByte(key, 0)
			if cut < 0 {
				continue
			}
			fn(key[:cut]+":"+key[cut+1:], m)
		}
		return nil
	})
}
