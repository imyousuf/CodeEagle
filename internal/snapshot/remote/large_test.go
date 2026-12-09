package remote

import (
	"crypto/sha256"
	"io"
	"runtime"
	"testing"
)

// largeObject is big enough to force several upload chunks and to show a
// whole-object buffer if one is introduced. uploadChunk is 8 MiB, so this is
// exactly 25 parts.
const largeObject = 200 << 20

// memCeiling is the most live heap a streaming put and get may add. One chunk
// is 8 MiB. A snapshot buffered in memory would sit near largeObject.
const memCeiling = 96 << 20

func TestChunkedUploadUnknownSize(t *testing.T) {
	const n = 9 << 20
	sum := hashPattern(n)

	t.Run("file", func(t *testing.T) {
		s := openFileStore(t)
		if err := s.Put(t.Context(), "u.bin", &patternReader{n: n}, -1); err != nil {
			t.Fatal(err)
		}
		if got := hashGet(t, s, "u.bin"); got != sum {
			t.Fatalf("hash %x want %x", got, sum)
		}
	})
	t.Run("s3", func(t *testing.T) {
		fake := newFakeS3(t)
		s := openS3At(t, fake.URL, "")
		if err := s.Put(t.Context(), "u.bin", &patternReader{n: n}, -1); err != nil {
			t.Fatal(err)
		}
		if fake.partUploads < 2 {
			t.Fatalf("unknown-length object used %d parts", fake.partUploads)
		}
		if got := hashGet(t, s, "u.bin"); got != sum {
			t.Fatalf("hash %x want %x", got, sum)
		}
	})
	t.Run("gs", func(t *testing.T) {
		fake := newFakeGCS(t)
		s := openGSAt(t, fake, fake.URL, "")
		if err := s.Put(t.Context(), "u.bin", &patternReader{n: n}, -1); err != nil {
			t.Fatal(err)
		}
		if fake.sessionData < 2 {
			t.Fatalf("unknown-length object used %d resumable chunks", fake.sessionData)
		}
		if got := hashGet(t, s, "u.bin"); got != sum {
			t.Fatalf("hash %x want %x", got, sum)
		}
	})
}

func TestLargeObjectBoundedMemory(t *testing.T) {
	sum := hashPattern(largeObject)

	t.Run("file", func(t *testing.T) {
		s := openFileStore(t)
		growth := roundTripLarge(t, s, sum)
		if growth > memCeiling {
			t.Fatalf("file put/get retained %d bytes", growth)
		}
	})
	t.Run("s3", func(t *testing.T) {
		fake := newFakeS3(t)
		s := openS3At(t, fake.URL, "")
		growth := roundTripLarge(t, s, sum)
		if fake.partUploads < 2 {
			t.Fatalf("200MB object used %d multipart parts", fake.partUploads)
		}
		if growth > memCeiling {
			t.Fatalf("s3 put/get retained %d bytes", growth)
		}
	})
	t.Run("gs", func(t *testing.T) {
		fake := newFakeGCS(t)
		s := openGSAt(t, fake, fake.URL, "")
		growth := roundTripLarge(t, s, sum)
		if fake.sessionData < 2 {
			t.Fatalf("200MB object used %d resumable chunks", fake.sessionData)
		}
		if growth > memCeiling {
			t.Fatalf("gs put/get retained %d bytes", growth)
		}
	})
}

func roundTripLarge(t *testing.T, s Store, sum [32]byte) uint64 {
	t.Helper()
	base := heapAlloc()
	var peak uint64
	body := &patternReader{n: largeObject, every: 8 << 20, sample: func() {
		if h := heapAlloc(); h > peak {
			peak = h
		}
	}}
	if err := s.Put(t.Context(), "snap.bin", body, largeObject); err != nil {
		t.Fatal(err)
	}
	if h := heapAlloc(); h > peak {
		peak = h
	}
	info, err := s.Stat(t.Context(), "snap.bin")
	if err != nil {
		t.Fatal(err)
	}
	if info.Size != largeObject {
		t.Fatalf("stat size %d", info.Size)
	}
	rc, err := s.Get(t.Context(), "snap.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	h := sha256.New()
	buf := make([]byte, 256<<10)
	var n int64
	for {
		nn, er := rc.Read(buf)
		if nn > 0 {
			_, _ = h.Write(buf[:nn])
			n += int64(nn)
			if n%(8<<20) < int64(nn) {
				if live := heapAlloc(); live > peak {
					peak = live
				}
			}
		}
		if er == io.EOF {
			break
		}
		if er != nil {
			t.Fatal(er)
		}
	}
	if n != largeObject {
		t.Fatalf("read %d bytes", n)
	}
	var got [32]byte
	copy(got[:], h.Sum(nil))
	if got != sum {
		t.Fatal("hash mismatch")
	}
	if peak < base {
		return 0
	}
	return peak - base
}

func heapAlloc() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func hashPattern(n int64) [32]byte {
	h := sha256.New()
	_, _ = io.Copy(h, &patternReader{n: n})
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func hashGet(t *testing.T, s Store, key string) [32]byte {
	t.Helper()
	rc, err := s.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	h := sha256.New()
	if _, err := io.Copy(h, rc); err != nil {
		t.Fatal(err)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// patternReader yields n bytes of byte(offset) without retaining them.
type patternReader struct {
	n      int64
	off    int64
	every  int64
	sample func()
	last   int64
}

func (p *patternReader) Read(b []byte) (int, error) {
	if p.off >= p.n {
		return 0, io.EOF
	}
	if int64(len(b)) > p.n-p.off {
		b = b[:p.n-p.off]
	}
	for i := range b {
		b[i] = byte(p.off + int64(i))
	}
	p.off += int64(len(b))
	if p.sample != nil && p.every > 0 && p.off-p.last >= p.every {
		p.last = p.off
		p.sample()
	}
	if p.off >= p.n {
		return len(b), io.EOF
	}
	return len(b), nil
}
