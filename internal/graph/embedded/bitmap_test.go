package embedded

import (
	"math/rand"
	"testing"
)

func TestSearchBitmapEncoding(t *testing.T) {
	for _, density := range []int{0, 1, 20, 500, 1000} {
		var want searchBitmap
		rng := rand.New(rand.NewSource(int64(density)))
		for i := 0; i < searchBlockSize; i++ {
			if rng.Intn(1000) < density {
				want.set(i)
			}
		}
		encoded := want.encode()
		got, err := decodeSearchBitmap(encoded)
		if err != nil || got != want {
			t.Fatalf("density=%d: roundtrip: %v", density, err)
		}
		if len(encoded) > 1+searchBlockSize/8 {
			t.Fatalf("encoding expanded dense bitmap: %d", len(encoded))
		}
	}
	var run searchBitmap
	for i := 3; i < searchBlockSize-3; i++ {
		run.set(i)
	}
	if n := len(run.encode()); n > 5 {
		t.Fatalf("run encoding uses %d bytes", n)
	}
	if got, err := decodeSearchBitmap(run.encode()); err != nil || got != run {
		t.Fatalf("run roundtrip: %v", err)
	}
}

func TestSearchBitmapSetAlgebra(t *testing.T) {
	var a, b searchBitmap
	for i := 0; i < searchBlockSize; i++ {
		if i%2 == 0 {
			a.set(i)
		}
		if i%3 == 0 {
			b.set(i)
		}
	}
	and, or, diff := a.and(b), a.or(b), a.andNot(b)
	for i := 0; i < searchBlockSize; i++ {
		if and.has(i) != (i%6 == 0) || or.has(i) != (i%2 == 0 || i%3 == 0) || diff.has(i) != (i%2 == 0 && i%3 != 0) {
			t.Fatalf("bad set operation at %d", i)
		}
	}
	if and.count() != (searchBlockSize+5)/6 {
		t.Fatal("bad population count")
	}
	previous, count := -1, 0
	and.each(func(i int) bool {
		if i <= previous {
			t.Fatal("unordered enumeration")
		}
		previous = i
		count++
		return true
	})
	if count != and.count() {
		t.Fatal("enumeration count differs")
	}
}

func TestSearchBitmapRejectsMalformed(t *testing.T) {
	for _, data := range [][]byte{nil, {9}, {0, 1}, {1, 0}, {1, 255, 255}, {1, 0, 1, 0, 1}, {2, 0}, {2, 0, 0, 0, 0}, {2, 15, 255, 0, 2}} {
		if _, err := decodeSearchBitmap(data); err == nil {
			t.Errorf("accepted malformed bitmap %x", data)
		}
	}
}

func BenchmarkSearchBitmapMillion(b *testing.B) {
	for _, density := range []struct {
		name string
		step int
	}{{"dense", 1}, {"alternating", 2}, {"sparse", 1000}} {
		b.Run(density.name, func(b *testing.B) {
			const total = 1000000
			var blocks [][]byte
			bytes := 0
			for base := 0; base < total; base += searchBlockSize {
				var block searchBitmap
				for i := 0; i < searchBlockSize && base+i < total; i++ {
					if (base+i)%density.step == 0 {
						block.set(i)
					}
				}
				data := block.encode()
				bytes += len(data)
				blocks = append(blocks, data)
			}
			b.ResetTimer()
			b.ReportMetric(float64(bytes), "encoded-bytes/1M")
			for i := 0; i < b.N; i++ {
				count := 0
				for _, data := range blocks {
					block, err := decodeSearchBitmap(data)
					if err != nil {
						b.Fatal(err)
					}
					count += block.count()
				}
				if count != (total+density.step-1)/density.step {
					b.Fatal(count)
				}
			}
		})
	}
}
