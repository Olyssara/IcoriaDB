package wal

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

func newLog(t *testing.T) (*Log, *vfs.MemFS) {
	t.Helper()
	fs := vfs.NewMem()
	l, err := Open("data", fs, Options{SyncAlways: false})
	if err != nil {
		t.Fatal(err)
	}
	return l, fs
}

func TestWal_appendSync_readRecover(t *testing.T) {
	l, fs := newLog(t)
	b1 := &Batch{Ops: []Op{OpPut(1, []byte("a"), []byte("1")), OpPut(1, []byte("b"), []byte("2"))}}
	b2 := &Batch{Ops: []Op{OpDelete(1, []byte("a"))}}
	if err := l.AppendSync(b1); err != nil {
		t.Fatal(err)
	}
	if err := l.AppendSync(b2); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()

	rec, err := OpenReader("data", fs).Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Batches) != 2 {
		t.Fatalf("batch = %d", len(rec.Batches))
	}
	if rec.LastSeq != 2 || rec.TornBytes != 0 {
		t.Fatalf("lastSeq=%d torn=%d", rec.LastSeq, rec.TornBytes)
	}
	if len(rec.Batches[0].Ops) != 2 || rec.Batches[0].Ops[0].Kind != opPut {
		t.Fatalf("batch0 salah: %+v", rec.Batches[0])
	}
	if rec.Batches[1].Ops[0].Kind != opDelete {
		t.Fatalf("batch1 salah: %+v", rec.Batches[1])
	}
}

func TestWal_durabilitas_ackHanyaSetelahSync(t *testing.T) {
	// Invarian WalDurability: yang di-ack harus ada di disk.
	// Faulty FsyncFail=1.0: semua sync gagal → append+sync error → pemanggil
	// tidak boleh menganggap committed. Data memang tak durable, dan itu
	// konsisten: tidak ada ack tanpa sync sukses.
	fs := vfs.NewMem()
	faulty := vfs.NewFaulty(fs, vfs.Config{FsyncFail: 1.0}, nil)
	l, err := Open("data", faulty, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	b := &Batch{Ops: []Op{OpPut(1, []byte("k"), []byte("v"))}}
	err = l.AppendSync(b)
	if err == nil {
		t.Fatal("sync gagal harus error, tidak boleh ack")
	}
	if !errs.Is(err, "IC1001") {
		t.Fatalf("error bukan IC1001: %v", err)
	}
}

func TestWal_durabilitas_setelahSyncSukses_dataDiDisk(t *testing.T) {
	// Setelah sync lulus, data harus terbaca dari FS mentah (di luar overlay
	// faulty) — simulasi crash setelah ack.
	fs := vfs.NewMem()
	faulty := vfs.NewFaulty(fs, vfs.Config{}, nil)
	l, err := Open("data", faulty, Options{})
	if err != nil {
		t.Fatal(err)
	}
	b := &Batch{Ops: []Op{OpPut(1, []byte("k"), []byte("v"))}}
	if err := l.AppendSync(b); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()

	rec, err := OpenReader("data", fs).Recover() // baca disk mentah
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Batches) != 1 || rec.LastSeq != 1 {
		t.Fatalf("recover: %d batch lastSeq %d", len(rec.Batches), rec.LastSeq)
	}
}

func TestWal_rekorBesar_terfragmentasi_benar(t *testing.T) {
	l, fs := newLog(t)
	defer func() { _ = l.Close() }()
	big := make([]byte, 200_000) // jauh melewati 1 blok 32 KB
	for i := range big {
		big[i] = byte(i)
	}
	b := &Batch{Ops: []Op{OpPut(1, []byte("big"), big)}}
	if err := l.AppendSync(b); err != nil {
		t.Fatal(err)
	}
	rec, err := OpenReader("data", fs).Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Batches) != 1 || len(rec.Batches[0].Ops) != 1 {
		t.Fatalf("recover: %d batch", len(rec.Batches))
	}
	if !bytes.Equal(rec.Batches[0].Ops[0].Value, big) {
		t.Fatal("value besar berubah saat roundtrip")
	}
}

func TestWal_banyakBatchSatuFsync_groupCommit(t *testing.T) {
	l, fs := newLog(t)
	defer func() { _ = l.Close() }()
	for i := 0; i < 100; i++ {
		b := &Batch{Ops: []Op{OpPut(1, []byte(fmt.Sprintf("k%d", i)), []byte("v"))}}
		if err := l.Append(b); err != nil { // tanpa sync per batch
			t.Fatal(err)
		}
	}
	if err := l.Sync(); err != nil { // satu fsync untuk semua
		t.Fatal(err)
	}
	rec, err := OpenReader("data", fs).Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Batches) != 100 {
		t.Fatalf("batch = %d, mau 100", len(rec.Batches))
	}
}

func TestWal_ekorRusak_dipotong_crashBiasa(t *testing.T) {
	l, fs := newLog(t)
	for i := 0; i < 5; i++ {
		b := &Batch{Ops: []Op{OpPut(1, []byte(fmt.Sprintf("k%d", i)), []byte("v"))}}
		if err := l.AppendSync(b); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.Close()

	// simulasi crash saat menulis batch ke-6: korupsi ekor (byte acak di akhir)
	path := "wal/000001.wal"
	f, _ := fs.Open(path)
	st, _ := f.Stat()
	garbage := []byte{0xDE, 0xAD, 0xBE, 0xEF}
	if _, err := f.WriteAt(garbage, st.Size); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	rec, err := OpenReader("data", fs).Recover()
	if err != nil {
		t.Fatalf("tail corrupt harus dipotong, bukan error: %v", err)
	}
	if len(rec.Batches) != 5 || rec.LastSeq != 5 {
		t.Fatalf("batch=%d lastSeq=%d, mau 5/5", len(rec.Batches), rec.LastSeq)
	}
	if rec.TornBytes == 0 {
		t.Fatal("tornBytes harus > 0")
	}
}

func TestWal_korupsiTengah_error_tidakDipotong(t *testing.T) {
	l, fs := newLog(t)
	// tulis batch cukup besar supaya menyeberang banyak blok
	for i := 0; i < 40; i++ {
		b := &Batch{Ops: []Op{OpPut(1, []byte(fmt.Sprintf("key-%04d", i)), bytes.Repeat([]byte("x"), 3000))}}
		if err := l.AppendSync(b); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.Close()

	// korupsi byte di TENGAH record pertama (bukan ekor): flip byte payload
	f, _ := fs.Open("wal/000001.wal")
	if _, err := f.WriteAt([]byte{0xFF}, 40); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	_, err := OpenReader("data", fs).Recover()
	if err == nil {
		t.Fatal("korupsi tengah harus error")
	}
	if !errs.Is(err, "IC1001") {
		t.Fatalf("bukan IC1001: %v", err)
	}
}

func TestWal_korupsiTengah_dataValidSesudahnya_error(t *testing.T) {
	// ekor rusak lalu ada record valid "muncul" setelahnya (bit-flip di
	// tengah file): sesuai kebijakan ON_DISK_FORMAT §4 → korupsi, bukan cut.
	l, fs := newLog(t)
	for i := 0; i < 40; i++ {
		b := &Batch{Ops: []Op{OpPut(1, []byte(fmt.Sprintf("key-%04d", i)), bytes.Repeat([]byte("y"), 2000))}}
		if err := l.AppendSync(b); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.Close()

	st, _ := fs.Stat("wal/000001.wal")
	f, _ := fs.Open("wal/000001.wal")
	// rusak di tengah file, masih jauh dari ekor
	mid := st.Size / 2
	if _, err := f.WriteAt([]byte{0xFF}, mid); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	_, err := OpenReader("data", fs).Recover()
	if err == nil {
		t.Fatal("bit flip di tengah harus error")
	}
}

func TestWal_rotasiSegmen_recoverLintasSegmen(t *testing.T) {
	fs := vfs.NewMem()
	l, err := Open("data", fs, Options{MaxSegmentSize: 200})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		b := &Batch{Ops: []Op{OpPut(1, []byte(fmt.Sprintf("k%d", i)), []byte("payload-yang-cukup-panjang"))}}
		if err := l.AppendSync(b); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.Close()

	names, _ := fs.List("wal")
	if len(names) < 2 {
		t.Fatalf("harus ada > 1 segmen, ada %d: %v", len(names), names)
	}
	rec, err := OpenReader("data", fs).Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Batches) != 20 || rec.LastSeq != 20 {
		t.Fatalf("batch=%d lastSeq=%d", len(rec.Batches), rec.LastSeq)
	}
	// urutan seq harus naik
	for i := 1; i < len(rec.Batches); i++ {
		if rec.Batches[i].Seq <= rec.Batches[i-1].Seq {
			t.Fatalf("seq tidak naik di %d", i)
		}
	}
}

func TestWal_appendSetelahClose_error(t *testing.T) {
	l, _ := newLog(t)
	_ = l.Close()
	b := &Batch{Ops: []Op{OpPut(1, []byte("k"), []byte("v"))}}
	if err := l.Append(b); err == nil {
		t.Fatal("append setelah close harus error")
	}
	if err := l.Close(); err != nil {
		t.Fatal("close dobel harus no-op")
	}
}

func TestWal_seqNaikAntarBatch(t *testing.T) {
	l, _ := newLog(t)
	defer func() { _ = l.Close() }()
	for i := 1; i <= 10; i++ {
		b := &Batch{Ops: []Op{OpPut(1, []byte("k"), []byte("v"))}}
		if err := l.Append(b); err != nil {
			t.Fatal(err)
		}
		if b.Seq != uint64(i) {
			t.Fatalf("seq = %d, mau %d", b.Seq, i)
		}
	}
}

func TestWal_replayDeterministik(t *testing.T) {
	// seed sama + pola tulis sama → hasil recovery sama persis
	run := func() (*Recovery, error) {
		fs := vfs.NewMem()
		r := newFaultyRand(42)
		faulty := vfs.NewFaulty(fs, vfs.Config{FsyncFail: 0.2, TornWrite: 0.05}, r)
		l, err := Open("data", faulty, Options{})
		if err != nil {
			return nil, err
		}
		for i := 0; i < 30; i++ {
			b := &Batch{Ops: []Op{OpPut(1, []byte(fmt.Sprintf("k%d", i)), bytes.Repeat([]byte("z"), 500))}}
			_ = l.AppendSync(b) // sync gagal: tidak ack, coba tulis lagi di iterasi berikut
		}
		_ = l.Close()
		return OpenReader("data", fs).Recover()
	}
	r1, err1 := run()
	r2, err2 := run()
	if (err1 == nil) != (err2 == nil) {
		t.Fatalf("replay beda status error: %v vs %v", err1, err2)
	}
	if err1 != nil {
		return // kedua run gagal konsisten
	}
	if len(r1.Batches) != len(r2.Batches) || r1.LastSeq != r2.LastSeq || r1.TornBytes != r2.TornBytes {
		t.Fatalf("replay beda: %+v vs %+v", r1, r2)
	}
}

func TestWal_rangeDeleteMergeCommitMark_roundtrip(t *testing.T) {
	l, fs := newLog(t)
	defer func() { _ = l.Close() }()
	b := &Batch{Ops: []Op{
		OpRangeDelete(2, []byte("a"), []byte("z")),
		OpMerge(3, []byte("counter"), []byte("+1")),
		OpCommitMark(777),
	}}
	if err := l.AppendSync(b); err != nil {
		t.Fatal(err)
	}
	rec, err := OpenReader("data", fs).Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Batches) != 1 || len(rec.Batches[0].Ops) != 3 {
		t.Fatalf("recover: %+v", rec)
	}
	ops := rec.Batches[0].Ops
	if ops[0].Kind != opRangeDelete || !bytes.Equal(ops[0].EndKey, []byte("z")) {
		t.Fatalf("range delete salah: %+v", ops[0])
	}
	if ops[1].Kind != opMerge || !bytes.Equal(ops[1].Value, []byte("+1")) {
		t.Fatalf("merge salah: %+v", ops[1])
	}
	if ops[2].Kind != opCommitMark || ops[2].TableID != 777 {
		t.Fatalf("commit mark salah: %+v", ops[2])
	}
}

func TestWal_tornWriteSaatFlush_batchHilangBukanKorupsi(t *testing.T) {
	// torn write di fsync → ekor record terakhir hilang → recovery memotong
	// ekor: batch yang belum durable hilang, batch lama tetap utuh.
	// Faulty: per-write; script Float64 (keputusan torn) = [1.5 (tidak torn),
	// 0.5 (torn)], lalu Intn k=3 (prefix 3 byte saja masuk disk).
	fs := vfs.NewMem()
	sr := &scriptedRand{floats: []float64{1.5, 0.5}, ints: []int{3}}
	faulty := vfs.NewFaulty(fs, vfs.Config{TornWrite: 1.0}, sr)
	l, err := Open("data", faulty, Options{})
	if err != nil {
		t.Fatal(err)
	}
	b1 := &Batch{Ops: []Op{OpPut(1, []byte("survive"), []byte("yes"))}}
	if err := l.AppendSync(b1); err != nil {
		t.Fatal(err)
	}
	b2 := &Batch{Ops: []Op{OpPut(1, []byte("ab"), bytes.Repeat([]byte("c"), 100))}}
	if err := l.AppendSync(b2); err != nil {
		t.Fatal(err) // torn → sync gagal → tidak ack
	}
	_ = l.Close()

	rec, err := OpenReader("data", fs).Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Batches) != 1 || rec.LastSeq != 1 {
		t.Fatalf("batch yang torn harus hilang: %d batch lastSeq %d", len(rec.Batches), rec.LastSeq)
	}
	if string(rec.Batches[0].Ops[0].Key) != "survive" {
		t.Fatalf("batch lama harus utuh: %+v", rec.Batches[0])
	}
}

type scriptedRand struct {
	floats []float64
	ints   []int
}

func (s *scriptedRand) Float64() float64 {
	if len(s.floats) == 0 {
		return 1 // tanpa fault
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

func newFaultyRand(seed uint64) vfs.Rand {
	// xorshift sama seperti internal vfs; dipakai untuk replay test
	return &testRand{seed: seed | 1}
}

type testRand struct{ seed uint64 }

func (r *testRand) next() uint64 {
	r.seed ^= r.seed >> 12
	r.seed ^= r.seed << 25
	r.seed ^= r.seed >> 27
	return r.seed * 0x2545F4914F6CDD1D
}
func (r *testRand) Float64() float64 { return float64(r.next()>>11) / (1 << 53) }
func (r *testRand) Intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next() % uint64(n))
}

var _ = errors.New

type syncCountFS struct {
	vfs.FS
	syncs map[string]int
}

type syncCountFile struct {
	vfs.File
	name  string
	syncs map[string]int
}

func (f *syncCountFile) Sync() error {
	f.syncs[f.name]++
	return f.File.Sync()
}

func (fs *syncCountFS) Create(name string) (vfs.File, error) {
	f, err := fs.FS.Create(name)
	if err != nil {
		return nil, err
	}
	return &syncCountFile{File: f, name: name, syncs: fs.syncs}, nil
}

func TestWal_rotate_syncsNewSegmentBelowOldOffset(t *testing.T) {
	fs := &syncCountFS{FS: vfs.NewMem(), syncs: map[string]int{}}
	l, err := Open("data", fs, Options{MaxSegmentSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()

	if err := l.AppendSync(&Batch{Ops: []Op{OpPut(1, []byte("k0"), make([]byte, 60))}}); err != nil {
		t.Fatal(err)
	}
	seg1Off := l.syncedOff
	if seg1Off == 0 {
		t.Fatal("offset segmen pertama harus > 0 sesudah sync")
	}
	if err := l.AppendSync(&Batch{Ops: []Op{OpPut(1, []byte("k1"), make([]byte, 60))}}); err != nil {
		t.Fatal(err)
	}
	if l.SegmentNum() != 2 {
		t.Fatalf("segNum = %d, want 2", l.SegmentNum())
	}
	if err := l.AppendSync(&Batch{Ops: []Op{OpPut(1, []byte("k2"), []byte("v2"))}}); err != nil {
		t.Fatal(err)
	}
	if l.rw.Offset() >= seg1Off {
		t.Fatalf("offset segmen baru %d harus lebih kecil dari segmen lama %d", l.rw.Offset(), seg1Off)
	}
	if got := fs.syncs["wal/000002.wal"]; got != 1 {
		t.Fatalf("wal/000002.wal sync count = %d, want 1", got)
	}
}
