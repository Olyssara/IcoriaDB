package cache

import (
	"bytes"
	"sync"
	"testing"
)

func TestCache_basicAndCopyOnSet(t *testing.T) {
	c := NewWithShards(1024, 1)
	k := Key{FileID: 7, Offset: 4096}
	src := []byte("blok-data")
	c.Set(k, src)
	src[0] = 'X'

	got, ok := c.Get(k)
	if !ok || !bytes.Equal(got, []byte("blok-data")) {
		t.Fatalf("Get = (%q, %v), mau (%q, true)", got, ok, "blok-data")
	}
	if _, ok := c.Get(Key{FileID: 7, Offset: 8192}); ok {
		t.Fatal("miss harus mengembalikan false")
	}
	if c.Hits() != 1 || c.Misses() != 1 {
		t.Fatalf("stats = hits:%d misses:%d, mau 1:1", c.Hits(), c.Misses())
	}
}

func TestCache_disabledAndOversize(t *testing.T) {
	for _, capBytes := range []int64{0, -10} {
		c := New(capBytes)
		k := Key{FileID: 1, Offset: 0}
		c.Set(k, []byte("v"))
		if _, ok := c.Get(k); ok || c.Bytes() != 0 || c.Len() != 0 {
			t.Fatalf("cache cap=%d harus no-op", capBytes)
		}
	}

	c := NewWithShards(64, 1)
	k := Key{FileID: 1, Offset: 0}
	c.Set(k, []byte("ok"))
	c.Set(Key{FileID: 2, Offset: 0}, make([]byte, 65))
	if _, ok := c.Get(k); !ok {
		t.Fatal("entri oversize tidak boleh menggusur isi cache")
	}
	if c.Bytes() > c.MaxBytes() {
		t.Fatalf("bytes=%d melewati max=%d", c.Bytes(), c.MaxBytes())
	}
}

func TestCache_updateKeepsByteBound(t *testing.T) {
	c := NewWithShards(100, 1)
	k1 := Key{FileID: 1, Offset: 1}
	k2 := Key{FileID: 1, Offset: 2}
	c.Set(k1, bytes.Repeat([]byte("a"), 40))
	c.Set(k2, bytes.Repeat([]byte("b"), 40))
	if c.Bytes() != 80 || c.Len() != 2 {
		t.Fatalf("awal bytes=%d len=%d, mau 80/2", c.Bytes(), c.Len())
	}

	c.Set(k1, bytes.Repeat([]byte("c"), 70))
	if c.Bytes() > 100 {
		t.Fatalf("bytes=%d melewati batas 100", c.Bytes())
	}
	got, ok := c.Get(k1)
	if !ok || len(got) != 70 {
		t.Fatalf("update k1 hilang/salah: len=%d ok=%v", len(got), ok)
	}
}

func TestCache_scanResistanceKeepsHotKey(t *testing.T) {
	c := NewWithShards(200, 1)
	hot := Key{FileID: 1, Offset: 1}
	c.Set(hot, make([]byte, 40))
	for i := 0; i < 10; i++ {
		if _, ok := c.Get(hot); !ok {
			t.Fatalf("hot key hilang sebelum flood pada iterasi %d", i)
		}
	}
	for i := uint64(2); i < 60; i++ {
		cold := Key{FileID: 2, Offset: i * 4096}
		c.Set(cold, make([]byte, 40))
		if c.Bytes() > 200 {
			t.Fatalf("bytes=%d melewati batas 200 saat flood", c.Bytes())
		}
	}
	if _, ok := c.Get(hot); !ok {
		t.Fatal("hot key terganti oleh flood sekali-pakai")
	}
}

func TestCache_sketchResetHalvesCounters(t *testing.T) {
	s := newCMSketch(minSketchW)
	h := hashKey(Key{FileID: 1, Offset: 4096})
	for i := 0; i < 12; i++ {
		s.add(h)
	}
	if got := s.estimate(h); got != 12 {
		t.Fatalf("estimate awal = %d, mau 12", got)
	}
	other := hashKey(Key{FileID: 99, Offset: 0})
	for s.ops < s.resetAt-1 {
		s.add(other)
	}
	s.add(other)
	if got := s.estimate(h); got != 6 {
		t.Fatalf("estimate sesudah reset = %d, mau 6", got)
	}
}

func TestCache_concurrentAccess(t *testing.T) {
	c := New(64 << 10)
	val := make([]byte, 128)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id uint64) {
			defer wg.Done()
			for i := uint64(0); i < 500; i++ {
				k := Key{FileID: id, Offset: i % 64}
				c.Set(k, val)
				_, _ = c.Get(k)
			}
		}(uint64(g))
	}
	wg.Wait()
	if c.Bytes() > c.MaxBytes() {
		t.Fatalf("bytes=%d melewati max=%d", c.Bytes(), c.MaxBytes())
	}
}

func BenchmarkCache_GetHit(b *testing.B) {
	c := New(4 << 20)
	k := Key{FileID: 1, Offset: 4096}
	c.Set(k, make([]byte, 4096))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := c.Get(k); !ok {
			b.Fatal("unexpected miss")
		}
	}
}
