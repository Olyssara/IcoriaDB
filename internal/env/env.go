// Package env mengabstraksi seluruh sumber nondeterminisme jalur inti:
// waktu, acak, disk (via vfs), jaringan, dan goroutine. Produksi memakai
// implementasi nyata; pengujian memakai simulasi ber-seed sehingga
// kegagalan dapat diulang persis (docs/SIMULATION_TESTING.md).
package env

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// Env adalah lingkungan eksekusi yang dipakai seluruh kode inti.
// Goroutine HANYA boleh dipijin lewat Go agar dapat dipantau bocor.
type Env interface {
	Clock() Clock
	Rand() Rand
	FS() vfs.FS
	Net() Net

	// Go memijin goroutine terpantau. Bukan concurrency nyata di simulasi
	// (scheduler DST menyusul), nyata di produksi.
	Go(fn func())

	// WaitTimeout menunggu semua goroutine selesai; error berisi daftar
	// goroutine yang masih hidup (bocor).
	WaitTimeout(d time.Duration) error

	// Buggify mengembalikan true bila titik "perilaku buruk" bernama
	// aktif. Produksi selalu false; simulasi mengaktifkannya dari seed.
	Buggify(name string) bool
}

// ============================== Real ====================================

// RealEnv untuk produksi: jam nyata, rand entropi OS, disk nyata di root,
// TCP nyata.
type RealEnv struct {
	clock RealClock
	rnd   Rand
	fs    vfs.FS
	net   RealNet

	mu    sync.Mutex
	pend  map[string]bool // nama -> masih hidup
	wg    sync.WaitGroup
	nextG uint64
}

// NewReal membuat Env produksi berakar di dataDir (dibuat bila belum ada).
func NewReal(dataDir string) (*RealEnv, error) {
	fs, err := vfs.NewOS(dataDir)
	if err != nil {
		return nil, err
	}
	return NewRealWithFS(fs)
}

// NewRealWithFS membuat Env produksi dengan filesystem yang sudah dimiliki
// pemanggil. Dipakai saat engine memakai FS kustom (mis. vfs.MemFS pada
// pengujian) agar pembuatan Env latar tidak menyentuh direktori OS.
func NewRealWithFS(fs vfs.FS) (*RealEnv, error) {
	rnd, err := NewCryptoRand()
	if err != nil {
		return nil, err
	}
	return &RealEnv{rnd: rnd, fs: fs, pend: make(map[string]bool)}, nil
}

func (e *RealEnv) Clock() Clock { return e.clock }
func (e *RealEnv) Rand() Rand   { return e.rnd }
func (e *RealEnv) FS() vfs.FS   { return e.fs }
func (e *RealEnv) Net() Net     { return e.net }

func (e *RealEnv) Go(fn func()) {
	e.wg.Add(1)
	e.mu.Lock()
	e.nextG++
	name := fmt.Sprintf("goroutine-%d", e.nextG)
	e.pend[name] = true
	e.mu.Unlock()
	go func() {
		defer e.wg.Done()
		fn()
		e.mu.Lock()
		delete(e.pend, name)
		e.mu.Unlock()
	}()
}

func (e *RealEnv) WaitTimeout(d time.Duration) error {
	done := make(chan struct{})
	go func() { e.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-time.After(d):
		return fmt.Errorf("goroutine masih hidup: %v", e.pendingNames())
	}
}

func (e *RealEnv) pendingNames() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	names := make([]string, 0, len(e.pend))
	for name := range e.pend {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Buggify di produksi selalu false: perilaku buruk hanya milik simulasi.
func (e *RealEnv) Buggify(string) bool { return false }

// ============================== Sim =====================================

// SimEnv untuk pengujian: jam virtual, rand ber-seed, disk memori,
// jaringan in-memory. Dengan seed yang sama, seluruh eksekusi identik.
type SimEnv struct {
	clock *SimClock
	rnd   Rand
	fs    vfs.FS
	net   *SimNet

	mu   sync.Mutex
	pend map[string]bool
	bugs map[string]float64 // nama -> peluang aktif
}

// NewSim membuat lingkungan simulasi ber-seed.
func NewSim(seed uint64) *SimEnv {
	r := NewRand(seed)
	return &SimEnv{
		clock: NewSimClock(),
		rnd:   r,
		fs:    vfs.NewMem(),
		net:   NewSimNet(r),
		pend:  make(map[string]bool),
		bugs:  make(map[string]float64),
	}
}

func (e *SimEnv) Clock() Clock { return e.clock }
func (e *SimEnv) Rand() Rand   { return e.rnd }
func (e *SimEnv) FS() vfs.FS   { return e.fs }
func (e *SimEnv) Net() Net     { return e.net }

// SimClock memperlihatkan jam virtual untuk mengatur ulang waktu.
func (e *SimEnv) Advance(d time.Duration) { e.clock.Advance(d) }

// EnableBuggify mengaktifkan titik bug dengan peluang 0..1.
func (e *SimEnv) EnableBuggify(name string, prob float64) {
	e.mu.Lock()
	e.bugs[name] = prob
	e.mu.Unlock()
}

// Go menjalankan fn seketika (satu-thread, deterministik); antrean fn
// belum dibutuhkan sampai scheduler DST hadir.
func (e *SimEnv) Go(fn func()) { fn() }

func (e *SimEnv) WaitTimeout(time.Duration) error { return nil }

func (e *SimEnv) Buggify(name string) bool {
	e.mu.Lock()
	prob, ok := e.bugs[name]
	e.mu.Unlock()
	if !ok || prob <= 0 {
		return false
	}
	return e.rnd.Float64() < prob
}

// Pend mengembalikan jumlah goroutine yang masih hidup (untuk oracle).
func (e *RealEnv) Pend() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.pend)
}
