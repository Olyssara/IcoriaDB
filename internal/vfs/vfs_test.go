package vfs

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// scriptedRand: pemenuhan Rand dengan nilai antrean, untuk menguji injeksi
// secara deterministik tanpa peluang.
type scriptedRand struct {
	floats []float64
	ints   []int
}

func (s *scriptedRand) Float64() float64 {
	if len(s.floats) == 0 {
		return 0
	}
	v := s.floats[0]
	s.floats = s.floats[1:]
	return v
}
func (s *scriptedRand) Intn(n int) int {
	if len(s.ints) == 0 {
		return 0
	}
	v := s.ints[0]
	s.ints = s.ints[1:]
	return v
}

func newMem(t *testing.T) *MemFS {
	t.Helper()
	return NewMem()
}

func TestMemFS_bacaTulis_renameHapus(t *testing.T) {
	fs := newMem(t)
	f, err := fs.Create("a.log")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("halo dunia"), 0); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := f.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "halo" {
		t.Fatalf("baca %q", buf)
	}
	if err := fs.Rename("a.log", "b.log"); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Open("a.log"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("open lama: %v", err)
	}
	f2, err := fs.Open("b.log")
	if err != nil {
		t.Fatal(err)
	}
	st, _ := f2.Stat()
	if st.Size != 10 {
		t.Fatalf("size setelah rename = %d", st.Size)
	}
	if err := fs.Remove("b.log"); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Open("b.log"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("open setelah hapus: %v", err)
	}
}

func TestMemFS_readEOF_semantik(t *testing.T) {
	fs := newMem(t)
	f, _ := fs.Create("x")
	_, _ = f.WriteAt([]byte("abc"), 0)
	buf := make([]byte, 5)
	n, err := f.ReadAt(buf, 0)
	if n != 3 || !errors.Is(err, io.EOF) {
		t.Fatalf("n=%d err=%v, mau 3/io.EOF", n, err)
	}
	if _, err := f.ReadAt(buf, 10); !errors.Is(err, io.EOF) {
		t.Fatalf("baca melewati akhir: %v", err)
	}
}

func TestMemFS_writeAt_sparseDanKapasitasGeometris(t *testing.T) {
	fs := newMem(t)
	f, err := fs.Create("sparse")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("awal"), 0); err != nil {
		t.Fatal(err)
	}
	// Tulis jauh di depan: celah harus nol, bukan data lama.
	if _, err := f.WriteAt([]byte("akhir"), 1024); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1029)
	if _, err := f.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if string(buf[:4]) != "awal" || string(buf[1024:]) != "akhir" {
		t.Fatalf("isi salah: awal=%q akhir=%q", buf[:4], buf[1024:])
	}
	for i, b := range buf[4:1024] {
		if b != 0 {
			t.Fatalf("celah byte %d = %d, mau 0", i+4, b)
		}
	}
	// Menulis melewati len dalam kapasitas sisa tetap nol di celah.
	if _, err := f.WriteAt([]byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	mf := f.(*memFile)
	if cap(mf.data) < 1029 {
		t.Fatalf("kapasitas %d lebih kecil dari ukuran", cap(mf.data))
	}
	// Celah dalam kapasitas sisa (reslice) juga harus nol.
	f2, _ := fs.Create("sparse2")
	if _, err := f2.WriteAt([]byte("a"), 0); err != nil {
		t.Fatal(err)
	}
	mf2 := f2.(*memFile)
	if cap(mf2.data) <= 20 {
		t.Fatalf("kapasitas awal %d terlalu kecil untuk uji reslice", cap(mf2.data))
	}
	if _, err := f2.WriteAt([]byte("b"), 20); err != nil {
		t.Fatal(err)
	}
	if len(mf2.data) != 21 || mf2.data[0] != 'a' || mf2.data[20] != 'b' {
		t.Fatalf("reslice salah: len=%d", len(mf2.data))
	}
	for i := 1; i < 20; i++ {
		if mf2.data[i] != 0 {
			t.Fatalf("celah reslice byte %d = %d", i, mf2.data[i])
		}
	}
	// Kapasitas tumbuh geometris sehingga append kecil di dalam sisa
	// kapasitas tidak mengalokasi ulang.
	before := cap(mf2.data)
	if _, err := f2.WriteAt([]byte("c"), int64(len(mf2.data))); err != nil {
		t.Fatal(err)
	}
	if cap(mf2.data) != before {
		t.Fatalf("append kecil mengubah kapasitas %d -> %d", before, cap(mf2.data))
	}
}

func TestOSFS_roundtrip_dan_listTerurut(t *testing.T) {
	fs, err := NewOS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f, err := fs.Create("c")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteAt([]byte("isi"), 0)
	_ = f.Sync()
	_ = f.Close()
	for _, name := range []string{"a", "b"} {
		ff, _ := fs.Create(name)
		_ = ff.Close()
	}
	got, err := fs.List(".")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != "a" || got[2] != "c" {
		t.Fatalf("list = %v", got)
	}
	if _, err := fs.Open("tidakada"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("open tidak ada: %v", err)
	}
}

func TestFaulty_bacaSebelumSync_melihatPending(t *testing.T) {
	// Semantik OS cache: tulisan terlihat oleh handle lain sebelum fsync.
	fs := NewFaulty(newMem(t), Config{}, nil)
	w, _ := fs.Create("wal")
	_, _ = w.WriteAt([]byte("hello"), 0)
	r, _ := fs.Open("wal")
	buf := make([]byte, 5)
	if _, err := r.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "hello" {
		t.Fatalf("baca %q", buf)
	}
}

func TestFaulty_fsyncGagal_pendingTetap_laluLulus(t *testing.T) {
	// Script: Sync pertama gagal (float 0.5 < 1.0), kedua lulus (0.5 >= 0.5? tidak —
	// konfigurasi FsyncFail=1.0 gagal selalu; jadi script float[]{} dengan
	// prob 0.5: 0.4 gagal, 0.6 lulus).
	mem := newMem(t)
	fs := NewFaulty(mem, Config{FsyncFail: 0.5}, &scriptedRand{floats: []float64{0.4, 0.6}})
	w, _ := fs.Create("wal")
	_, _ = w.WriteAt([]byte("data"), 0)
	if err := w.Sync(); err == nil {
		t.Fatal("sync pertama harus gagal (injeksi)")
	}
	// crash-recovery: buka baru → data belum tahan crash (tidak ada di disk).
	fresh, _ := mem.Open("wal")
	buf := make([]byte, 4)
	if n, err := fresh.ReadAt(buf, 0); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("data harus belum durable: n=%d err=%v", n, err)
	}
	if err := w.Sync(); err != nil {
		t.Fatalf("sync kedua harus lulus: %v", err)
	}
	if n, err := fresh.ReadAt(buf, 0); n != 4 || err != nil {
		t.Fatalf("setelah sync lulus harus durable: n=%d err=%v", n, err)
	}
	if got := fs.FsyncFails.get(); got != 1 {
		t.Fatalf("fsync fails = %d", got)
	}
}

func TestFaulty_tornWrite_ekorHilangPermanen(t *testing.T) {
	mem := newMem(t)
	// Script: FsyncFail 0 (0.9 >= 0 → tidak dievaluasi karena cfg 0),
	// TornWrite=1.0 → selalu torn; k = Intn(6) → antrean 3 (prefix 3 byte).
	fs := NewFaulty(mem, Config{TornWrite: 1.0}, &scriptedRand{ints: []int{3}})
	w, _ := fs.Create("sst")
	_, _ = w.WriteAt([]byte("abcdef"), 0)
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	fresh, _ := mem.Open("sst")
	buf := make([]byte, 6)
	n, err := fresh.ReadAt(buf, 0)
	if n != 3 || !errors.Is(err, io.EOF) {
		t.Fatalf("durable harus prefix 3 byte: n=%d err=%v", n, err)
	}
	if string(buf[:3]) != "abc" {
		t.Fatalf("isi = %q", buf[:n])
	}
	// sync lagi tidak menghidupkan ekor (torn = hilang permanen).
	_ = w.Sync()
	buf2 := make([]byte, 6)
	n2, _ := fresh.ReadAt(buf2, 0)
	if n2 != 3 {
		t.Fatalf("ekor tidak boleh bangkit: n=%d", n2)
	}
	if got := fs.TornWrites.get(); got != 1 {
		t.Fatalf("torn writes = %d", got)
	}
}

func TestFaulty_bitFlip_terdeteksiSebagaiPerubahanByte(t *testing.T) {
	mem := newMem(t)
	// Script: TornWrite 0; BitFlip=1.0; Intn untuk idx dan bit.
	fs := NewFaulty(mem, Config{BitFlip: 1.0}, &scriptedRand{ints: []int{0, 0}})
	w, _ := fs.Create("blk")
	_, _ = w.WriteAt([]byte{0x00}, 0)
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	fresh, _ := mem.Open("blk")
	buf := make([]byte, 1)
	_, _ = fresh.ReadAt(buf, 0)
	if buf[0] == 0x00 {
		t.Fatal("bit harus terbalik")
	}
	if got := fs.BitFlips.get(); got != 1 {
		t.Fatalf("bit flips = %d", got)
	}
}

func TestFaulty_diskPenuh_writeDitolak(t *testing.T) {
	fs := NewFaulty(newMem(t), Config{DiskFull: 4}, nil)
	w, _ := fs.Create("d")
	if _, err := w.WriteAt([]byte("abcd"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteAt([]byte("x"), 4); err == nil {
		t.Fatal("write ke-5 harus ditolak")
	}
	fsyncFails, torn, flips, full := fs.Stats()
	if full != 1 || fsyncFails != 0 || torn != 0 || flips != 0 {
		t.Fatalf("stats: %d %d %d %d", fsyncFails, torn, flips, full)
	}
}

func TestFaulty_rename_pendingIkutPindah(t *testing.T) {
	mem := newMem(t)
	fs := NewFaulty(mem, Config{}, nil)
	w, _ := fs.Create("old")
	_, _ = w.WriteAt([]byte("xyz"), 0)
	if err := fs.Rename("old", "new"); err != nil {
		t.Fatal(err)
	}
	r, err := mem.Open("new")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 3)
	if _, err := r.ReadAt(buf, 0); err != nil {
		t.Fatalf("isi harus write-through sebelum rename: %v", err)
	}
	if !bytes.Equal(buf, []byte("xyz")) {
		t.Fatalf("isi = %q", buf)
	}
}

func TestFaulty_replayDeterministik_seedSamaHasilSama(t *testing.T) {
	run := func() (string, [4]int64) {
		r := newSeededRand(99)
		fs := NewFaulty(newMem(t), Config{FsyncFail: 0.3, TornWrite: 0.3, BitFlip: 0.3, DiskFull: 100}, r)
		w, _ := fs.Create("f")
		var out string
		for i := 0; i < 10; i++ {
			_, _ = w.WriteAt([]byte("0123456789"), int64(i)*10)
			err := w.Sync()
			if err != nil {
				out += "F"
				continue
			}
			out += "."
		}
		a, b, c, d := fs.Stats()
		return out, [4]int64{a, b, c, d}
	}
	out1, st1 := run()
	out2, st2 := run()
	if out1 != out2 || st1 != st2 {
		t.Fatalf("replay beda: %q %v vs %q %v", out1, st1, out2, st2)
	}
}
