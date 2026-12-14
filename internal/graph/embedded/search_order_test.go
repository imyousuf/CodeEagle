package embedded

import (
	"encoding/json"
	"fmt"
	"github.com/dgraph-io/badger/v4"
	"slices"
	"testing"
)

func TestSearchOrderLeafReadsLegacyJSON(t *testing.T) {
	want := []searchOrderEntry{{"a", 1}, {"z", 9001}}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeSearchOrderLeaf(data)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("legacy leaf %v %v", got, err)
	}
	for _, bad := range [][]byte{{2, 128}, {2, 3, 'x'}, {2, 1, 'x', 0}} {
		if _, err := decodeSearchOrderLeaf(bad); err == nil {
			t.Fatalf("accepted invalid leaf %v", bad)
		}
	}
}

func TestSearchOrderSelectsExactLexicalPrefix(t *testing.T) {
	db, err := badger.Open(badger.DefaultOptions(t.TempDir()).WithLogger(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var want []string
	eligible := map[uint64]searchBitmap{}
	for i := 1499; i >= 0; i-- {
		id := fmt.Sprintf("same-prefix/%05d", i)
		ordinal := uint64(1500 - i)
		if err := db.Update(func(txn *badger.Txn) error { return updateSearchOrder(txn, "main", id, ordinal, false) }); err != nil {
			t.Fatal(err)
		}
		if i%3 == 0 {
			want = append(want, id)
			block := eligible[ordinal/searchBlockSize]
			block.set(int(ordinal % searchBlockSize))
			eligible[ordinal/searchBlockSize] = block
		}
	}
	slices.Sort(want)
	if err := db.View(func(txn *badger.Txn) error {
		ordinals, err := selectSearchOrder(txn, "main", eligible, 43)
		if err != nil {
			return err
		}
		var got []string
		for _, ordinal := range ordinals {
			got = append(got, fmt.Sprintf("same-prefix/%05d", 1500-ordinal))
		}
		if !slices.Equal(got, want[:43]) {
			t.Fatalf("got %v want %v", got, want[:43])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
