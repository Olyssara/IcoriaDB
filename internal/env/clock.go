package env

import (
	"time"
)

// Clock adalah satu-satunya akses waktu di jalur inti (aturan AGENTS.md no. 11).
type Clock interface {
	Now() time.Time
	Since(t time.Time) time.Duration
	Sleep(d time.Duration)                  // blokir sampai d berlalu
	After(d time.Duration) <-chan time.Time // sinyal setelah d
}

// RealClock adalah jam dinding nyata untuk produksi.
type RealClock struct{}

func (RealClock) Now() time.Time                  { return time.Now() }
func (RealClock) Since(t time.Time) time.Duration { return time.Since(t) }
func (RealClock) Sleep(d time.Duration)           { time.Sleep(d) }
func (RealClock) After(d time.Duration) <-chan time.Time {
	return time.After(d)
}

// SimClock adalah jam virtual deterministik: hanya bergerak lewat
// Advance/Sleep, tidak pernah melompat sendiri.
// ponytail: After memajukan waktu langsung (satu-thread); scheduler DST
// berbasis event beneran menyusul di tests/sim (Fase 2), lihat
// docs/SIMULATION_TESTING.md.
type SimClock struct {
	now time.Time
}

// NewSimClock membuat jam virtual mulai dari epoch tetap (bukan time.Now,
// agar deterministik).
func NewSimClock() *SimClock {
	return &SimClock{now: time.Unix(0, 0).UTC()}
}

func (c *SimClock) Now() time.Time                  { return c.now }
func (c *SimClock) Since(t time.Time) time.Duration { return c.now.Sub(t) }

// Sleep memajukan waktu virtual d dan kembali seketika.
func (c *SimClock) Sleep(d time.Duration) { c.Advance(d) }

// Advance melompatkan waktu virtual.
func (c *SimClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

// After memajukan waktu virtual lalu mengirim hasilnya lewat channel
// tertutup (pemanggil berjalan setelah waktu maju — deterministik).
func (c *SimClock) After(d time.Duration) <-chan time.Time {
	c.Advance(d)
	ch := make(chan time.Time, 1)
	ch <- c.now
	close(ch)
	return ch
}
