package env

import (
	"crypto/rand"
	mrand "math/rand/v2"
	"sync"
)

// Rand adalah sumber keacakan jalur inti (aturan AGENTS.md no. 11):
// produksi ber-seed dari entropi OS, simulasi ber-seed eksplisit sehingga
// seluruh eksekusi dapat diulang.
type Rand interface {
	Int63() int64
	Uint64() uint64
	Float64() float64
	Intn(n int) int
	Shuffle(n int, swap func(i, j int))
}

// randV2 membungkus math/rand/v2 (PCG).
type randV2 struct {
	r  *mrand.Rand
	mu sync.Mutex
}

// NewRand membuat Rand ber-seed (untuk simulasi/replay).
func NewRand(seed uint64) Rand {
	return &randV2{r: mrand.New(mrand.NewPCG(seed, seed^0x9E3779B97F4A7C15))}
}

// NewCryptoRand membuat Rand produksi ber-seed dari entropi OS.
func NewCryptoRand() (Rand, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	s1 := binaryU64(b[:8])
	s2 := binaryU64(b[8:])
	return &randV2{r: mrand.New(mrand.NewPCG(s1, s2))}, nil
}

func binaryU64(b []byte) uint64 {
	var v uint64
	for _, x := range b {
		v = v<<8 | uint64(x)
	}
	return v
}

func (r *randV2) Int63() int64     { r.mu.Lock(); defer r.mu.Unlock(); return r.r.Int64() & (1<<63 - 1) }
func (r *randV2) Uint64() uint64   { r.mu.Lock(); defer r.mu.Unlock(); return r.r.Uint64() }
func (r *randV2) Float64() float64 { r.mu.Lock(); defer r.mu.Unlock(); return r.r.Float64() }
func (r *randV2) Intn(n int) int   { r.mu.Lock(); defer r.mu.Unlock(); return r.r.IntN(n) }
func (r *randV2) Shuffle(n int, swap func(i, j int)) {
	r.mu.Lock()
	r.r.Shuffle(n, swap)
	r.mu.Unlock()
}
