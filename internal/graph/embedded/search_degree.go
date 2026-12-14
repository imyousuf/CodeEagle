package embedded

import (
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v4"
)

func updateSearchDegreeKind(txn *badger.Txn, scope string, ordinal, before, after uint64, kind string) error {
	changed := before ^ after
	for bit := 0; bit < 64; bit++ {
		mask := uint64(1) << uint(bit)
		if changed&mask == 0 {
			continue
		}
		key := searchKey("posting", scope, kind, fmt.Sprint(bit), fmt.Sprintf("%016x", ordinal/searchBlockSize))
		var block searchBitmap
		item, err := txn.Get(key)
		if err == nil {
			err = item.Value(func(data []byte) error { var e error; block, e = decodeSearchBitmap(data); return e })
		}
		if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
			return err
		}
		offset := int(ordinal % searchBlockSize)
		if after&mask != 0 {
			block.set(offset)
		} else {
			block[offset/64] &^= uint64(1) << uint(offset%64)
		}
		if block.count() == 0 {
			err = txn.Delete(key)
		} else {
			err = txn.Set(key, block.encode())
		}
		if err != nil {
			return err
		}
	}
	return nil
}
