package embedded

import (
	"encoding/binary"
	"fmt"
	"math/bits"
)

// A container is independently readable and at most 513 bytes on disk.
// Dense operations never enumerate individual members. Sparse and contiguous
// containers choose a smaller array or run representation when serialized.
const searchBlockSize = 4096

type searchBitmap [searchBlockSize / 64]uint64

func (b *searchBitmap) set(i int)     { b[i/64] |= uint64(1) << uint(i%64) }
func (b searchBitmap) has(i int) bool { return b[i/64]&(uint64(1)<<uint(i%64)) != 0 }
func (b searchBitmap) count() int {
	n := 0
	for _, w := range b {
		n += bits.OnesCount64(w)
	}
	return n
}
func (b searchBitmap) and(c searchBitmap) searchBitmap {
	for i := range b {
		b[i] &= c[i]
	}
	return b
}
func (b searchBitmap) or(c searchBitmap) searchBitmap {
	for i := range b {
		b[i] |= c[i]
	}
	return b
}
func (b searchBitmap) andNot(c searchBitmap) searchBitmap {
	for i := range b {
		b[i] &^= c[i]
	}
	return b
}
func (b searchBitmap) each(fn func(int) bool) {
	for i, w := range b {
		for w != 0 {
			bit := bits.TrailingZeros64(w)
			if !fn(i*64 + bit) {
				return
			}
			w &= w - 1
		}
	}
}

func (b searchBitmap) encode() []byte {
	count, runs := b.count(), 0
	previous := -2
	b.each(func(i int) bool {
		if i != previous+1 {
			runs++
		}
		previous = i
		return true
	})
	if 2*count <= searchBlockSize/8 && 2*count <= 4*runs {
		out := make([]byte, 1, 1+2*count)
		out[0] = 1
		b.each(func(i int) bool { out = binary.BigEndian.AppendUint16(out, uint16(i)); return true })
		return out
	}
	if 4*runs < searchBlockSize/8 {
		out := make([]byte, 1, 1+4*runs)
		out[0] = 2
		start, last := -1, -2
		flush := func() {
			if start >= 0 {
				out = binary.BigEndian.AppendUint16(out, uint16(start))
				out = binary.BigEndian.AppendUint16(out, uint16(last-start+1))
			}
		}
		b.each(func(i int) bool {
			if i != last+1 {
				flush()
				start = i
			}
			last = i
			return true
		})
		flush()
		return out
	}
	out := make([]byte, 1, 1+searchBlockSize/8)
	for _, w := range b {
		out = binary.BigEndian.AppendUint64(out, w)
	}
	return out
}

func decodeSearchBitmap(data []byte) (searchBitmap, error) {
	var b searchBitmap
	bad := func() (searchBitmap, error) { return searchBitmap{}, fmt.Errorf("invalid search bitmap") }
	if len(data) == 0 {
		return bad()
	}
	switch data[0] {
	case 0:
		if len(data) != 1+searchBlockSize/8 {
			return bad()
		}
		for i := range b {
			b[i] = binary.BigEndian.Uint64(data[1+i*8:])
		}
	case 1:
		if (len(data)-1)%2 != 0 {
			return bad()
		}
		previous := -1
		for i := 1; i < len(data); i += 2 {
			x := int(binary.BigEndian.Uint16(data[i:]))
			if x <= previous || x >= searchBlockSize {
				return bad()
			}
			b.set(x)
			previous = x
		}
	case 2:
		if (len(data)-1)%4 != 0 {
			return bad()
		}
		previous := -1
		for i := 1; i < len(data); i += 4 {
			start, length := int(binary.BigEndian.Uint16(data[i:])), int(binary.BigEndian.Uint16(data[i+2:]))
			end := start + length
			if length == 0 || start <= previous || end > searchBlockSize {
				return bad()
			}
			// Fill at most two partial words and the full intervening words.
			for x := start; x < end; {
				stop := min(end, (x/64+1)*64)
				width := stop - x
				mask := ^uint64(0)
				if width < 64 {
					mask = (uint64(1) << uint(width)) - 1
				}
				b[x/64] |= mask << uint(x%64)
				x = stop
			}
			previous = end - 1
		}
	default:
		return bad()
	}
	return b, nil
}
