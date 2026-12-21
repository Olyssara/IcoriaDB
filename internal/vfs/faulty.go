package vfs

import (
	"errors"
	"io"
	"sync"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// Config mengatur perilaku fault injection. Nilai peluang 0 berarti off.
// Contoh: vfs.Config{FsyncFail: 0.01, TornWrite: 0.01}.
type Config struct {
	FsyncFail float64 // peluang Sync gagal; data tetap pending (belum tahan crash)
	TornWrite float64 // peluang per-write saat flush: hanya sebagian awal masuk disk, ekor hilang
	BitFlip   float64 // peluang per-write saat flush: satu bit dikorupsi di disk
	DiskFull  int64   // batas total byte tertulis (0 = tanpa batas)
}

// Faulty membungkus FS dengan injeksi kegagalan. Model memori meniru OS:
// WriteAt masuk ke overlay "belum fsync" per nama file, Sync yang
// mengirimkannya ke disk bisa gagal, terpotong (torn), atau mengkorupsi
// satu bit. Keputusan injeksi diambil dari Rand, jadi dengan Rand
// ber-seed hasilnya deterministik.
type Faulty struct {
	fs  FS
	cfg Config
	rnd Rand

	mu           sync.Mutex
	pending      map[string]*pendFile
	totalWritten int64

	FsyncFails  atomicI64
	TornWrites  atomicI64
	BitFlips    atomicI64
	DiskFullErr atomicI64
}

type pendWrite struct {
	off  int64
	data []byte
}

type pendFile struct {
	mu sync.Mutex
	ws []pendWrite
}

type atomicI64 struct {
	mu sync.Mutex
	v  int64
}

func (a *atomicI64) add(d int64) { a.mu.Lock(); a.v += d; a.mu.Unlock() }
func (a *atomicI64) get() int64  { a.mu.Lock(); defer a.mu.Unlock(); return a.v }

// NewFaulty membungkus fs dengan Config dan sumber Rand (nil = seed tetap,
// deterministik).
func NewFaulty(fs FS, cfg Config, rnd Rand) *Faulty {
	if rnd == nil {
		rnd = newSeededRand(1)
	}
	return &Faulty{fs: fs, cfg: cfg, rnd: rnd, pending: make(map[string]*pendFile)}
}

func (f *Faulty) Create(name string) (File, error) {
	uf, err := f.fs.Create(name)
	if err != nil {
		return nil, err
	}
	return f.wrap(name, uf), nil
}

func (f *Faulty) Open(name string) (File, error) {
	uf, err := f.fs.Open(name)
	if err != nil {
		return nil, err
	}
	return f.wrap(name, uf), nil
}

func (f *Faulty) wrap(name string, uf File) File {
	f.mu.Lock()
	defer f.mu.Unlock()
	pf, ok := f.pending[name]
	if !ok {
		pf = &pendFile{}
		f.pending[name] = pf
	}
	return &faultyFile{fs: f, name: name, uf: uf, pf: pf}
}

func (f *Faulty) Stat(name string) (FileInfo, error) {
	f.mu.Lock()
	pf := f.pending[name]
	f.mu.Unlock()
	if pf != nil {
		pf.mu.Lock()
		maxEnd := int64(-1)
		for _, w := range pf.ws {
			if e := w.off + int64(len(w.data)); e > maxEnd {
				maxEnd = e
			}
		}
		pf.mu.Unlock()
		if maxEnd >= 0 {
			st, err := f.fs.Stat(name)
			if err != nil {
				return FileInfo{}, err
			}
			if maxEnd > st.Size {
				st.Size = maxEnd
			}
			return st, nil
		}
	}
	return f.fs.Stat(name)
}

func (f *Faulty) Remove(name string) error {
	f.mu.Lock()
	delete(f.pending, name)
	f.mu.Unlock()
	return f.fs.Remove(name)
}

func (f *Faulty) Rename(old, new string) error {
	if err := f.flush(old); err != nil {
		return err
	}
	f.mu.Lock()
	if pf, ok := f.pending[old]; ok {
		delete(f.pending, old)
		f.pending[new] = pf
	}
	f.mu.Unlock()
	return f.fs.Rename(old, new)
}

func (f *Faulty) List(dir string) ([]string, error) { return f.fs.List(dir) }
func (f *Faulty) MkdirAll(dir string) error         { return f.fs.MkdirAll(dir) }
func (f *Faulty) SyncDir(dir string) error          { return f.fs.SyncDir(dir) }

func (f *Faulty) RemoveAll(dir string) error {
	f.mu.Lock()
	for name := range f.pending {
		if name == dir || (len(name) > len(dir)+1 && name[:len(dir)+1] == dir+"/") {
			delete(f.pending, name)
		}
	}
	f.mu.Unlock()
	return f.fs.RemoveAll(dir)
}

func (f *Faulty) flush(name string) error {
	f.mu.Lock()
	pf := f.pending[name]
	f.mu.Unlock()
	if pf == nil {
		return nil
	}
	pf.mu.Lock()
	defer pf.mu.Unlock()
	for _, w := range pf.ws {
		if _, err := f.writeUnderlying(name, w.off, w.data); err != nil {
			return err
		}
	}
	pf.ws = nil
	return nil
}

func (f *Faulty) writeUnderlying(name string, off int64, data []byte) (int, error) {
	uf, err := f.fs.Open(name)
	if err != nil {
		return 0, err
	}
	defer func() { _ = uf.Close() }()
	return uf.WriteAt(data, off)
}

type faultyFile struct {
	fs   *Faulty
	name string
	uf   File
	pf   *pendFile
}

func (t *faultyFile) WriteAt(p []byte, off int64) (int, error) {
	fs := t.fs
	if cfg := fs.cfg; cfg.DiskFull > 0 {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		if fs.totalWritten+int64(len(p)) > cfg.DiskFull {
			fs.DiskFullErr.add(1)
			return 0, errs.New("IC1004", "batas disk simulasi tercapai", nil)
		}
		fs.totalWritten += int64(len(p))
	}
	t.pf.mu.Lock()
	t.pf.ws = append(t.pf.ws, pendWrite{off: off, data: append([]byte(nil), p...)})
	t.pf.mu.Unlock()
	return len(p), nil
}

// readLocked: baca dengan lock pf terpegang — sumber kebenaran tunggal.
func (t *faultyFile) readLocked(p []byte, off int64) (int, error) {
	// snapshot overlay
	ws := make([]pendWrite, len(t.pf.ws))
	copy(ws, t.pf.ws)

	// baca underlying
	maxEnd := off
	buf := make([]byte, len(p))
	n, rerr := t.uf.ReadAt(buf, off)
	if n > 0 {
		maxEnd = off + int64(n)
	} else if rerr != nil && !errors.Is(rerr, io.EOF) {
		return 0, rerr
	}
	for _, w := range ws {
		s, e := w.off, w.off+int64(len(w.data))
		if e <= off || s >= off+int64(len(p)) {
			continue
		}
		start := s
		if start < off {
			start = off
		}
		end := e
		if end > off+int64(len(p)) {
			end = off + int64(len(p))
		}
		copy(buf[start-off:end-off], w.data[start-s:end-s])
		if e > maxEnd {
			maxEnd = e
		}
	}
	// batas akhir file = maks(underlying, overlay)
	var ufSize int64
	if st, err := t.uf.Stat(); err == nil {
		ufSize = st.Size
	}
	fileEnd := ufSize
	if maxEnd > fileEnd {
		fileEnd = maxEnd
	}
	avail := fileEnd - off
	if avail < 0 {
		avail = 0
	}
	if avail > int64(len(p)) {
		avail = int64(len(p))
	}
	if avail == 0 {
		return 0, io.EOF
	}
	copy(p, buf[:avail])
	if avail < int64(len(p)) {
		return int(avail), io.EOF
	}
	return len(p), nil
}

func (t *faultyFile) ReadAt(p []byte, off int64) (int, error) {
	t.pf.mu.Lock()
	defer t.pf.mu.Unlock()
	return t.readLocked(p, off)
}

// Sync mengirim pending ke disk dengan injeksi (lihat komentar tipe).
func (t *faultyFile) Sync() error {
	fs := t.fs
	cfg := fs.cfg
	if cfg.FsyncFail > 0 && fs.rnd.Float64() < cfg.FsyncFail {
		fs.FsyncFails.add(1)
		return errs.New("IC1001", "fsync gagal (injeksi)", nil)
	}
	t.pf.mu.Lock()
	defer t.pf.mu.Unlock()
	tornUsed := false
	for i, w := range t.pf.ws {
		data := w.data
		if cfg.TornWrite > 0 && !tornUsed && fs.rnd.Float64() < cfg.TornWrite && len(data) > 0 {
			tornUsed = true
			fs.TornWrites.add(1)
			k := fs.rnd.Intn(len(data) + 1)
			data = data[:k]
		}
		if len(data) > 0 && cfg.BitFlip > 0 && fs.rnd.Float64() < cfg.BitFlip {
			fs.BitFlips.add(1)
			b := append([]byte(nil), data...)
			idx := fs.rnd.Intn(len(b))
			b[idx] ^= 1 << fs.rnd.Intn(8)
			data = b
		}
		if _, err := t.uf.WriteAt(data, w.off); err != nil {
			return err
		}
		t.pf.ws[i] = pendWrite{off: w.off, data: nil}
	}
	t.pf.ws = nil
	return nil
}

func (t *faultyFile) Close() error            { return t.uf.Close() } // close ≠ fsync
func (t *faultyFile) Stat() (FileInfo, error) { return t.fs.Stat(t.name) }

// Stats mengembalikan jumlah kejadian injeksi (untuk oracle simulasi).
func (f *Faulty) Stats() (fsyncFails, tornWrites, bitFlips, diskFullErrs int64) {
	return f.FsyncFails.get(), f.TornWrites.get(), f.BitFlips.get(), f.DiskFullErr.get()
}

// newSeededRand Rand deterministik sederhana (xorshift64*).
func newSeededRand(seed uint64) Rand { return &xorRand{state: seed | 1} }

type xorRand struct {
	mu    sync.Mutex
	state uint64
}

func (x *xorRand) next() uint64 {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.state ^= x.state >> 12
	x.state ^= x.state << 25
	x.state ^= x.state >> 27
	return x.state * 0x2545F4914F6CDD1D
}

func (x *xorRand) Float64() float64 { return float64(x.next()>>11) / (1 << 53) }
func (x *xorRand) Intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(x.next() % uint64(n))
}
