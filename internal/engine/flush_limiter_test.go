package engine

import (
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

func TestFlushLimiter_burstAndRefill(t *testing.T) {
	clock := env.NewSimClock()
	limiter := newFlushWriteLimiter(clock, 4, 4)
	start := clock.Now()
	if err := limiter.wait(10); err != nil {
		t.Fatal(err)
	}
	if got := clock.Since(start); got != 1_500_000_000 {
		t.Fatalf("elapsed=%s, want 1.5s", got)
	}
}

func TestFlushLimiter_writeFailureStillChargesAttempt(t *testing.T) {
	clock := env.NewSimClock()
	limiter := newFlushWriteLimiter(clock, 4, 4)
	base := vfs.NewMem()
	f, err := base.Create("out")
	if err != nil {
		t.Fatal(err)
	}
	failed := &failWriteFile{File: f}
	limited := flushLimitedFile{File: failed, limiter: limiter}
	if _, err := limited.WriteAt([]byte("1234"), 0); err == nil {
		t.Fatal("expected injected write error")
	}
	start := clock.Now()
	if _, err := limited.WriteAt([]byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	if got := clock.Since(start); got != 250_000_000 {
		t.Fatalf("elapsed after failed 4-byte write=%s, want 250ms", got)
	}
}

func TestFlushLimiter_partialWriteStillChargesAttempt(t *testing.T) {
	clock := env.NewSimClock()
	limiter := newFlushWriteLimiter(clock, 4, 4)
	base := vfs.NewMem()
	f, err := base.Create("out")
	if err != nil {
		t.Fatal(err)
	}
	limited := flushLimitedFile{File: &partialWriteFile{File: f}, limiter: limiter}
	if n, err := limited.WriteAt([]byte("1234"), 0); n != 2 || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("partial WriteAt = %d, %v; want 2, short write", n, err)
	}
	start := clock.Now()
	if _, err := limited.WriteAt([]byte("x"), 4); err != nil {
		t.Fatal(err)
	}
	if got := clock.Since(start); got != 250_000_000 {
		t.Fatalf("elapsed after partial 4-byte write=%s, want 250ms", got)
	}
}

type failWriteFile struct {
	vfs.File
	failed bool
}

type partialWriteFile struct{ vfs.File }

func (f *partialWriteFile) WriteAt(p []byte, off int64) (int, error) {
	if len(p) > 2 {
		return f.File.WriteAt(p[:2], off)
	}
	return f.File.WriteAt(p, off)
}

func (f *failWriteFile) WriteAt(p []byte, off int64) (int, error) {
	if !f.failed {
		f.failed = true
		return 0, errors.New("injected write failure")
	}
	return f.File.WriteAt(p, off)
}

func TestEngine_flushLimiter_requiresValidOptIn(t *testing.T) {
	tests := []struct {
		name string
		opts Options
	}{
		{name: "rate without burst", opts: Options{InsecureNoEncryption: true, FlushRateBytesPerSecond: 1}},
		{name: "burst without rate", opts: Options{InsecureNoEncryption: true, FlushBurstBytes: 1}},
		{name: "requires worker", opts: Options{InsecureNoEncryption: true, FlushRateBytesPerSecond: 1, FlushBurstBytes: 1}},
		{name: "negative rate", opts: Options{InsecureNoEncryption: true, FlushRateBytesPerSecond: -1, FlushBurstBytes: 1}},
		{name: "negative burst", opts: Options{InsecureNoEncryption: true, FlushRateBytesPerSecond: 1, FlushBurstBytes: -1}},
		{name: "wait duration overflow", opts: Options{InsecureNoEncryption: true, FlushRateBytesPerSecond: 1, FlushBurstBytes: int64(^uint64(0) >> 1), Env: env.NewSim(1)}},
		{name: "rate precision overflow", opts: Options{InsecureNoEncryption: true, FlushRateBytesPerSecond: 1 << 54, FlushBurstBytes: 1 << 54, Env: env.NewSim(1)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Open(vfs.NewMem(), tt.opts); err == nil {
				t.Fatal("Open accepted invalid limiter configuration")
			}
		})
	}
}

func BenchmarkFlushWriteLimiter(b *testing.B) {
	for _, limited := range []bool{false, true} {
		name := "off"
		if limited {
			name = "on"
		}
		b.Run(name, func(b *testing.B) {
			fs := vfs.NewMem()
			f, err := fs.Create("out")
			if err != nil {
				b.Fatal(err)
			}
			writer := f.WriteAt
			if limited {
				limiter := newFlushWriteLimiter(env.RealClock{}, 1<<40, 1<<40)
				writer = (flushLimitedFile{File: f, limiter: limiter}).WriteAt
			}
			p := make([]byte, 4096)
			b.ReportAllocs()
			b.SetBytes(int64(len(p)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := writer(p, 0); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestEngine_flushLimiter_throttlesSSTWrites(t *testing.T) {
	workerEnv := env.NewSim(7)
	fs := vfs.NewMem()
	e, err := Open(fs, Options{InsecureNoEncryption: true,
		MemTableSize:            64,
		MaxFlushBytes:           256,
		FlushRateBytesPerSecond: 128,
		FlushBurstBytes:         64,
		Env:                     workerEnv,
	})
	if err != nil {
		t.Fatal(err)
	}
	start := workerEnv.Clock().Now()
	for _, key := range []string{"a", "b"} {
		if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte(key), []byte(key))}}); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := workerEnv.Clock().Since(start); elapsed <= 0 {
		t.Fatalf("flush writes tidak tertahan limiter: elapsed=%s", elapsed)
	}
	for _, key := range []string{"a", "b"} {
		got, found, err := e.Get([]byte(key))
		if err != nil || !found || string(got) != key {
			t.Fatalf("Get(%q) = %q, %t, %v", key, got, found, err)
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(fs, Options{InsecureNoEncryption: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	for _, key := range []string{"a", "b"} {
		got, found, err := reopened.Get([]byte(key))
		if err != nil || !found || string(got) != key {
			t.Fatalf("reopen Get(%q) = %q, %t, %v", key, got, found, err)
		}
	}
}

func TestEngine_flushLimiter_closeDrainsWait(t *testing.T) {
	baseEnv, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	clock := &blockingClock{entered: make(chan struct{}), release: make(chan struct{})}
	workerEnv := clockEnv{RealEnv: baseEnv, clock: clock}
	e, err := Open(vfs.NewMem(), Options{InsecureNoEncryption: true,
		MemTableSize:            64,
		MaxFlushBytes:           256,
		FlushRateBytesPerSecond: 1,
		FlushBurstBytes:         1,
		Env:                     workerEnv,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"k1", "k2"} {
		if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte(key), []byte("value"))}}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-clock.entered:
	case <-time.After(time.Second):
		t.Fatal("worker tidak tertahan di limiter")
	}
	closed := make(chan error, 1)
	go func() { closed <- e.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("Close pulang sebelum limiter dilepas: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(clock.release)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close tidak drain setelah limiter dilepas")
	}
	if err := baseEnv.WaitTimeout(time.Second); err != nil {
		t.Fatalf("Close left worker active: %v", err)
	}
}

type clockEnv struct {
	*env.RealEnv
	clock env.Clock
}

func (e clockEnv) Clock() env.Clock { return e.clock }

type blockingClock struct {
	mu      sync.Mutex
	now     time.Time
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (c *blockingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *blockingClock) Since(t time.Time) time.Duration { return c.Now().Sub(t) }

func (c *blockingClock) Sleep(d time.Duration) {
	c.once.Do(func() {
		close(c.entered)
		<-c.release
	})
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *blockingClock) After(d time.Duration) <-chan time.Time {
	c.Sleep(d)
	ch := make(chan time.Time, 1)
	ch <- c.Now()
	close(ch)
	return ch
}
