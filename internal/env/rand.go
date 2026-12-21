package env

import (
	"crypto/rand"
	mrand "math/rand/v2"
	"sync"
)

// Rand menyediakan aliran replayable dan byte material kripto terabstraksi.
type Rand interface {
	Int63() int64
	Uint64() uint64
	Float64() float64
	Intn(n int) int
	Shuffle(n int, swap func(i, j int))
	Uint32n() uint32
	// SecureBytes mengambil langsung dari sumber kripto OS atau RNG simulasi seedable.
	SecureBytes([]byte) error
}

// randV2 membungkus math/rand/v2 (PCG).
type randV2 struct {
	r      *mrand.Rand
	system bool
	mu     sync.Mutex
}

// NewRand membuat Rand ber-seed (untuk simulasi/replay).
func NewRand(seed uint64) Rand {
	return &randV2{r: mrand.New(mrand.NewPCG(seed, seed^0x9E3779B97F4A7C15))}
}

// NewCryptoRand membuat Rand untuk produksi; byte kunci/nonce tetap dibaca OS CSPRNG.
func NewCryptoRand() (Rand, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	s1 := binaryU64(b[:8])
	s2 := binaryU64(b[8:])
	return &randV2{r: mrand.New(mrand.NewPCG(s1, s2)), system: true}, nil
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

// Uint32n angka acak 32-bit penuh (untuk nonce wrap DEK).
func (r *randV2) Uint32n() uint32 { r.mu.Lock(); defer r.mu.Unlock(); return r.r.Uint32() }

// SecureBytes mengisi byte untuk material kunci/nonce. Simulasi memakai
// aliran seedable; produksi memakai OS CSPRNG.
func (r *randV2) SecureBytes(dst []byte) error {
	if r.system {
		for len(dst) > 0 {
			n, err := rand.Read(dst)
			if err != nil {
				return err
			}
			dst = dst[n:]
		}
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(dst) > 0 {
		v := r.r.Uint64()
		for i := 0; i < 8 && len(dst) > 0; i++ {
			dst[0] = byte(v)
			dst = dst[1:]
			v >>= 8
		}
	}
	return nil
}

func (r *randV2) Shuffle(n int, swap func(i, j int)) {
	r.mu.Lock()
	r.r.Shuffle(n, swap)
	r.mu.Unlock()
}
