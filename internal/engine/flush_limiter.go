package engine

import (
	"math"
	"sync"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
)

// flushWriteLimiter mengenakan token pada byte write SST yang dicoba.
type flushWriteLimiter struct {
	mu            sync.Mutex
	clock         env.Clock
	rate          float64
	burst         float64
	maxWriteChunk int64
	tokens        float64
	updated       time.Time
}

func newFlushWriteLimiter(clock env.Clock, rate, burst int64) *flushWriteLimiter {
	now := clock.Now()
	return &flushWriteLimiter{clock: clock, rate: float64(rate), burst: float64(burst), maxWriteChunk: burst, tokens: float64(burst), updated: now}
}

func (l *flushWriteLimiter) wait(n int64) error {
	if n <= 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	remaining := float64(n)
	for remaining > 0 {
		now := l.clock.Now()
		if elapsed := now.Sub(l.updated); elapsed > 0 {
			l.tokens = math.Min(l.burst, l.tokens+elapsed.Seconds()*l.rate)
			l.updated = now
		}
		charge := math.Min(remaining, l.burst)
		if l.tokens >= charge {
			l.tokens -= charge
			remaining -= charge
			continue
		}
		seconds := (charge - l.tokens) / l.rate
		delay := time.Duration(math.Ceil(seconds * float64(time.Second)))
		if delay <= 0 {
			delay = 1
		}
		l.clock.Sleep(delay)
	}
	return nil
}
