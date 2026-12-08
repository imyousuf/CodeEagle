package queue

import (
	"encoding/json"
	"errors"
	"github.com/dgraph-io/badger/v4"
	"time"
)

type SummaryPending struct {
	NodeID, Surface string
	Package         string
	Due             time.Time
	Priority        int
	Force           bool
}
type SummaryState struct {
	Pending      map[string]SummaryPending
	Hits         map[string]uint64
	LastAttempts map[string]time.Time
	Calls        []time.Time
	Day          string
	Spent        float64
}

// SummaryPolicy is a tiny control record; reading it never loads pending jobs.
func (s *Store) SummaryPolicy(scope string) (string, error) {
	var value string
	err := s.db.View(func(txn *badger.Txn) error {
		item, e := txn.Get([]byte("summary-policy\x00" + scope + "\x00"))
		if errors.Is(e, badger.ErrKeyNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		return item.Value(func(b []byte) error { value = string(b); return nil })
	})
	return value, err
}
func (s *Store) SetSummaryPolicy(scope, policy string) error {
	return s.db.Update(func(txn *badger.Txn) error { return txn.Set([]byte("summary-policy\x00"+scope+"\x00"), []byte(policy)) })
}

// CardFiles is the parse-output membership of one package. It is cache data,
// separate from summary intent/budget rows, and uses component-exact keys.
func (s *Store) CardFiles(scope, id string) ([]string, error) {
	var files []string
	err := s.db.View(func(txn *badger.Txn) error {
		item, e := txn.Get([]byte("summary-files\x00" + scope + "\x00" + id + "\x00"))
		if errors.Is(e, badger.ErrKeyNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		return item.Value(func(b []byte) error { return json.Unmarshal(b, &files) })
	})
	return files, err
}
func (s *Store) SetCardFiles(scope, id string, files []string, readme string) error {
	b, e := json.Marshal(files)
	if e != nil {
		return e
	}
	return s.db.Update(func(txn *badger.Txn) error {
		if e := txn.Set([]byte("summary-files\x00"+scope+"\x00"+id+"\x00"), b); e != nil {
			return e
		}
		return txn.Set([]byte("summary-readme\x00"+scope+"\x00"+id+"\x00"), []byte(readme))
	})
}
func (s *Store) CardREADME(scope, id string) (string, error) {
	var value string
	e := s.db.View(func(txn *badger.Txn) error {
		item, e := txn.Get([]byte("summary-readme\x00" + scope + "\x00" + id + "\x00"))
		if errors.Is(e, badger.ErrKeyNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		return item.Value(func(b []byte) error { value = string(b); return nil })
	})
	return value, e
}

// UpdateSummaries keeps intent, hit counts and spend reservations crash-safe in
// the existing queue database. A nil callback is a consistent read.
func (s *Store) UpdateSummaries(scope string, fn func(*SummaryState) error) (SummaryState, error) {
	var state SummaryState
	apply := func(txn *badger.Txn) error {
		key := []byte("summary\x00" + scope + "\x00")
		item, err := txn.Get(key)
		if err == nil {
			if err = item.Value(func(b []byte) error { return json.Unmarshal(b, &state) }); err != nil {
				return err
			}
		} else if !errors.Is(err, badger.ErrKeyNotFound) {
			return err
		}
		if state.Pending == nil {
			state.Pending = map[string]SummaryPending{}
		}
		if state.Hits == nil {
			state.Hits = map[string]uint64{}
		}
		if state.LastAttempts == nil {
			state.LastAttempts = map[string]time.Time{}
		}
		if fn == nil {
			return nil
		}
		if err := fn(&state); err != nil {
			return err
		}
		b, err := json.Marshal(state)
		if err != nil {
			return err
		}
		return txn.Set(key, b)
	}
	var err error
	if fn == nil {
		err = s.db.View(apply)
	} else {
		err = s.db.Update(apply)
	}
	return state, err
}
