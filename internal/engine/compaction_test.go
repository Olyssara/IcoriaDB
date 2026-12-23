package engine

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/memtable"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

// buildFlushed buat database dengan n batch memtable yang di-flush dan
// diturunkan ke level `lvl`; kembalikan version set + model referensi.
func buildFlushed(t *testing.T, fs vfs.FS, batches int, lvl int, kvf func(i int) map[string][]byte) (*VersionSet, map[string][]byte) {
	t.Helper()
	log, _, err := manifest.Open(fs, manifest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	vs := NewVersionSet(fs, log)
	model := map[string][]byte{}
	for i := 0; i < batches; i++ {
		mt := memtable.New(nil)
		ops := kvf(i)
		for k, v := range ops {
			if v == nil {
				_ = mt.Add([]byte(k), ^uint64(i+1), nil)
				delete(model, k)
				continue
			}
			_ = mt.Add([]byte(k), ^uint64(i+1), v)
			model[k] = v
		}
		meta, err := FlushSSTable(mt, vs, FlushOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if lvl > 0 {
			if err := vs.Append(&manifest.Edit{
				DeletedFiles: []manifest.FileMeta{{Level: 0, FileID: meta.FileID}},
				NewFiles:     []manifest.FileMeta{demote(*meta, lvl)},
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	return vs, model
}

func TestCompaction_encryptedOutputs_reopenKeyringWajib(t *testing.T) {
	fs := vfs.NewMem()
	kr, err := crypto.NewKeyring(bytes.Repeat([]byte{0x5a}, 32), 1, env.NewRand(711))
	if err != nil {
		t.Fatal(err)
	}
	log, _, err := manifest.Open(fs, manifest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	vs := NewVersionSet(fs, log)
	for i := 0; i < 2; i++ {
		mt := memtable.New(nil)
		if err := mt.Add([]byte(fmt.Sprintf("k%d", i)), ^uint64(i+1), []byte("secret")); err != nil {
			t.Fatal(err)
		}
		if _, err := FlushSSTable(mt, vs, FlushOptions{Keyring: kr, Rnd: env.NewRand(uint64(800 + i))}); err != nil {
			t.Fatal(err)
		}
	}
	job := pickCompaction(vs.Current(), 2, 2<<20)
	if job == nil {
		t.Fatal("expected L0 compaction")
	}
	e := &Engine{fs: fs, vs: vs, opts: Options{Keyring: kr, Rnd: env.NewRand(900)}}
	if err := e.runCompaction(job); err != nil {
		t.Fatal(err)
	}
	if len(vs.Current().Files[1]) == 0 {
		t.Fatal("compaction output missing")
	}
	for _, file := range vs.Current().Files[1] {
		if _, err := openSSTSource(fs, file, nil); !errs.Is(err, "IC7002") {
			t.Fatalf("output without keyring: %v", err)
		}
		if _, err := openSSTSource(fs, file, kr); err != nil {
			t.Fatalf("output with keyring: %v", err)
		}
	}
}

// demote meta file ke level lain (isi sama, level beda).
func demote(m manifest.FileMeta, lvl int) manifest.FileMeta {
	m.Level = lvl
	return m
}

func assertModel(t *testing.T, fs vfs.FS, v *manifest.Version, model map[string][]byte) {
	t.Helper()
	it, err := Merge(fs, v, nil, SnapAll, true)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	got := map[string]string{}
	for it.First(); it.Valid(); it.Next() {
		got[string(it.Key().User)] = string(it.Value())
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(model) {
		t.Fatalf("jumlah kunci %d, model %d", len(got), len(model))
	}
	for k, want := range model {
		if got[k] != string(want) {
			t.Fatalf("kunci %q = %q, mau %q", k, got[k], want)
		}
	}
}

func TestCompaction_L0Tiered_semuaDataKeL1(t *testing.T) {
	fs := vfs.NewMem()
	vs, model := buildFlushed(t, fs, 5, 0, func(i int) map[string][]byte {
		return map[string][]byte{fmt.Sprintf("k%d", i): []byte(fmt.Sprintf("v%d", i))}
	})

	job := pickCompaction(vs.Current(), 4, 2<<20)
	if job == nil {
		t.Fatal("job L0 tidak terpilih — ambang 4, file 5")
	}
	if job.outLvl != 1 {
		t.Fatalf("outLvl %d, mau 1", job.outLvl)
	}
	if len(job.inputs) < 5 {
		t.Fatalf("input %d, minimal 5 (seluruh L0)", len(job.inputs))
	}
	e := &Engine{fs: fs, vs: vs}
	if err := e.runCompaction(job); err != nil {
		t.Fatal(err)
	}
	v := vs.Current()
	if len(v.Files[0]) != 0 {
		t.Fatalf("L0 tinggal %d file, mau kosong", len(v.Files[0]))
	}
	if len(v.Files[1]) == 0 {
		t.Fatal("tidak ada file output di L1")
	}
	assertModel(t, fs, v, model)

	// file input usang terhapus dari disk
	names, _ := fs.List("sst")
	if len(names) != len(v.Files[1]) {
		t.Fatalf("disk %d file, versi %d — yatim tidak dibersihkan", len(names), len(v.Files[1]))
	}
}

func TestCompaction_leveled_satuFileRentangKeBawah(t *testing.T) {
	fs := vfs.NewMem()
	// 4 file L1 dengan ukuran besar → skor level 1 melampaui anggaran
	vs, model := buildFlushed(t, fs, 4, 1, func(i int) map[string][]byte {
		m := map[string][]byte{}
		for j := 0; j < 200; j++ { // ~200 kunci per file agar size cukup
			k := fmt.Sprintf("k%03d-%03d", i, j)
			m[k] = []byte("nilai-yang-panjang-untuk-menaikkan-ukuran-file")
		}
		return m
	})
	// kecilkan anggaran lewat target? anggaran level konstanta — pakai
	// file besar: 4 × 200 × ~50 B ≈ 40 KB < 10 MB. anggaran tidak
	// tercapai → job harus nil. Uji picker langsung dengan meta palsu.
	v := vs.Current()
	if pickCompaction(v, 4, 2<<20) != nil {
		t.Fatal("level 1 belum penuh — job tidak boleh terpilih")
	}
	// paksa lewat meta besar palsu pada salinan versi
	big := make([]manifest.FileMeta, 0, len(v.Files[1]))
	for _, f := range v.Files[1] {
		f.Size = 20 << 20 // 20 MB > anggaran 10 MB
		big = append(big, f)
	}
	fake := *v
	fake.Files = map[int][]manifest.FileMeta{1: big}
	job := pickCompaction(&fake, 4, 2<<20)
	if job == nil || job.outLvl != 2 {
		t.Fatalf("job leveled salah: %+v", job)
	}
	if len(job.inputs) != 1 {
		t.Fatalf("input %d, mau 1 (L2 kosong)", len(job.inputs))
	}

	// eksekusi dengan input nyata (versi asli)
	job.inputs = []manifest.FileMeta{v.Files[1][0]}
	e := &Engine{fs: fs, vs: vs}
	if err := e.runCompaction(job); err != nil {
		t.Fatal(err)
	}
	if len(vs.Current().Files[1]) != 3 {
		t.Fatalf("L1 tinggal %d, mau 3", len(vs.Current().Files[1]))
	}
	if len(vs.Current().Files[2]) != 1 {
		t.Fatalf("L2 %d, mau 1", len(vs.Current().Files[2]))
	}
	assertModel(t, fs, vs.Current(), model)
}

func TestCompaction_tombstoneLevelBawah_dibuang(t *testing.T) {
	fs := vfs.NewMem()
	// L1 berisi kunci a; L0 berisi delete a → compaction ke level
	// bawah membuang tombstone dan nilainya
	vs, _ := buildFlushed(t, fs, 1, 1, func(i int) map[string][]byte {
		return map[string][]byte{"a": []byte("lama")}
	})
	mt := memtable.New(nil)
	_ = mt.Add([]byte("a"), ^uint64(99), nil) // tombstone
	if _, err := FlushSSTable(mt, vs, FlushOptions{}); err != nil {
		t.Fatal(err)
	}
	job := &compactionJob{
		inputs: append([]manifest.FileMeta{}, vs.Current().Files[0]...),
		outLvl: maxLevel,
	}
	job.inputs = append(job.inputs, vs.Current().Files[1]...)
	e := &Engine{fs: fs, vs: vs}
	if err := e.runCompaction(job); err != nil {
		t.Fatal(err)
	}
	v := vs.Current()
	assertModel(t, fs, v, map[string][]byte{}) // model: a terhapus
	// scan internal: tidak boleh ada entri tersisa untuk "a"
	for lvl := range v.Files {
		for _, f := range v.Files[lvl] {
			it, err := Merge(fs, &manifest.Version{Files: map[int][]manifest.FileMeta{0: {f}}}, nil, SnapAll, false)
			if err != nil {
				t.Fatal(err)
			}
			for it.First(); it.Valid(); it.Next() {
				if string(it.Key().User) == "a" {
					t.Fatalf("tombstone %q bocor di level %d", "a", lvl)
				}
			}
			it.Close()
		}
	}
}

func TestCompaction_tombstoneNonBottom_dipertahankan(t *testing.T) {
	fs := vfs.NewMem()
	// L1 punya nilai lama "a"; L0 punya tombstone → compact L0→L1
	// (L1 bukan level bawah): tombstone harus bertahan agar versi di
	// L2/L3 tidak bocor
	vs, _ := buildFlushed(t, fs, 1, 1, func(i int) map[string][]byte {
		return map[string][]byte{"a": []byte("lama")}
	})
	mt := memtable.New(nil)
	_ = mt.Add([]byte("a"), ^uint64(99), nil)
	if _, err := FlushSSTable(mt, vs, FlushOptions{}); err != nil {
		t.Fatal(err)
	}
	job := &compactionJob{
		inputs: append(append([]manifest.FileMeta{}, vs.Current().Files[0]...), vs.Current().Files[1]...),
		outLvl: 1, // bukan level bawah
	}
	e := &Engine{fs: fs, vs: vs}
	if err := e.runCompaction(job); err != nil {
		t.Fatal(err)
	}
	assertModel(t, fs, vs.Current(), map[string][]byte{}) // tetap terhapus
	// tapi tombstone fisik harus ada di output L1
	found := false
	for _, f := range vs.Current().Files[1] {
		it, err := Merge(fs, &manifest.Version{Files: map[int][]manifest.FileMeta{0: {f}}}, nil, SnapAll, false)
		if err != nil {
			t.Fatal(err)
		}
		for it.First(); it.Valid(); it.Next() {
			if string(it.Key().User) == "a" && it.Key().Kind == 2 {
				found = true
			}
		}
		it.Close()
	}
	if !found {
		t.Fatal("tombstone hilang padahal output bukan level bawah")
	}
}

func TestCompaction_snapshotAktif_ditunda(t *testing.T) {
	fs := vfs.NewMem()
	vs, model := buildFlushed(t, fs, 5, 0, func(i int) map[string][]byte {
		return map[string][]byte{fmt.Sprintf("k%d", i): []byte("v")}
	})
	v := vs.Acquire() // snapshot meminjam versi
	defer vs.Release(v)

	job := pickCompaction(vs.Current(), 4, 2<<20)
	if job == nil {
		t.Fatal("job harus terpilih")
	}
	e := &Engine{fs: fs, vs: vs}
	// ponytail gate: HasReaders true → maybeCompact no-op
	if err := e.maybeCompact(); err != nil {
		t.Fatal(err)
	}
	if len(vs.Current().Files[0]) != 5 {
		t.Fatalf("L0 berubah saat snapshot hidup: %d", len(vs.Current().Files[0]))
	}
	vs.Release(v)
	if err := e.maybeCompact(); err != nil {
		t.Fatal(err)
	}
	if len(vs.Current().Files[0]) != 0 {
		t.Fatalf("L0 %d setelah lepas, mau 0", len(vs.Current().Files[0]))
	}
	assertModel(t, fs, vs.Current(), model)
}

func TestCompaction_outputTerbagi_targetKecil(t *testing.T) {
	fs := vfs.NewMem()
	vs, model := buildFlushed(t, fs, 2, 0, func(i int) map[string][]byte {
		m := map[string][]byte{}
		for j := 0; j < 100; j++ {
			m[fmt.Sprintf("k%02d-%02d", i, j)] = bytes.Repeat([]byte("x"), 512)
		}
		return m
	})
	job := pickCompaction(vs.Current(), 1, 4096) // target 4 KB → terbagi
	if job == nil {
		t.Fatal("job tidak terpilih")
	}
	e := &Engine{fs: fs, vs: vs, opts: Options{InsecureNoEncryption: true, TargetFileSize: 4096}}
	if err := e.runCompaction(job); err != nil {
		t.Fatal(err)
	}
	n := len(vs.Current().Files[1])
	if n < 2 {
		t.Fatalf("output %d file, target 4 KB harus memecah", n)
	}
	assertModel(t, fs, vs.Current(), model)
	// semua output sah dibaca
	for _, f := range vs.Current().Files[1] {
		if _, err := openSSTSource(fs, f, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFlush_gagalAppend_outputDibersihkan(t *testing.T) {
	fs := vfs.NewMem()
	log, _, err := manifest.Open(fs, manifest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	vs := NewVersionSet(fs, log)
	// Tutup manifest agar Append gagal setelah SST selesai ditulis.
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	mt := memtable.New(nil)
	if err := mt.Add([]byte("k"), ^uint64(1), []byte("v")); err != nil {
		t.Fatal(err)
	}
	if _, err := FlushSSTable(mt, vs, FlushOptions{}); err == nil {
		t.Fatal("Append harus gagal — manifest sudah ditutup")
	}
	names, err := fs.List("sst")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 0 {
		t.Fatalf("disk berisi %d SST yatim setelah Append gagal: %v", len(names), names)
	}
}

func TestCompaction_gagalFinish_outputSebelumnyaDibersihkan(t *testing.T) {
	fs := vfs.NewMem()
	vs, model := buildFlushed(t, fs, 2, 0, func(i int) map[string][]byte {
		m := map[string][]byte{}
		for j := 0; j < 100; j++ {
			m[fmt.Sprintf("k%02d-%02d", i, j)] = bytes.Repeat([]byte("x"), 512)
		}
		return m
	})
	job := pickCompaction(vs.Current(), 1, 4096) // target 4 KB → banyak output
	if job == nil {
		t.Fatal("job tidak terpilih")
	}
	// Output pertama selesai (fsync lolos), output kedua gagal fsync.
	// Deferred cleanup harus menghapus output pertama yang sudah masuk metas
	// sekaligus membatalkan builder output kedua.
	faulty := vfs.NewFaulty(fs, vfs.Config{FsyncFail: 0.5}, &syncFaultRand{
		values: []float64{0.9, 0.1},
	})
	e := &Engine{fs: faulty, vs: vs, opts: Options{InsecureNoEncryption: true, TargetFileSize: 4096}}
	if err := e.runCompaction(job); err == nil {
		t.Fatal("fsync output kedua harus gagal")
	}
	assertModel(t, fs, vs.Current(), model)
	names, _ := fs.List("sst")
	want := 0
	for lvl := range vs.Current().Files {
		want += len(vs.Current().Files[lvl])
	}
	if len(names) != want {
		t.Fatalf("disk %d file, versi %d — output gagal meninggalkan yatim", len(names), want)
	}
}

func TestCompaction_gagalSyncManifest_outputDipertahankanUntukReopen(t *testing.T) {
	base := vfs.NewMem()
	fs := &flushFaultFS{
		FS:      base,
		point:   "manifest-sync",
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	fs.releaseFlush()
	log, _, err := manifest.Open(fs, manifest.Options{SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	vs := NewVersionSet(fs, log)
	model := map[string][]byte{}
	for i := 0; i < 5; i++ {
		mt := memtable.New(nil)
		key := fmt.Sprintf("k%d", i)
		val := []byte(fmt.Sprintf("v%d", i))
		if err := mt.Add([]byte(key), ^uint64(i+1), val); err != nil {
			t.Fatal(err)
		}
		model[key] = val
		if _, err := FlushSSTable(mt, vs, FlushOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	fs.arm()
	job := pickCompaction(vs.Current(), 4, 2<<20)
	if job == nil {
		t.Fatal("job L0 tidak terpilih")
	}
	e := &Engine{fs: fs, vs: vs}
	err = e.runCompaction(job)
	if err == nil {
		t.Fatal("fsync manifest harus gagal")
	}
	if !errors.Is(err, manifest.ErrAppendAmbiguous) {
		t.Fatalf("error Append harus ditandai ambigu, dapat %v", err)
	}
	if len(vs.Current().Files[0]) != 5 {
		t.Fatalf("versi memori berubah padahal Append gagal: L0=%d", len(vs.Current().Files[0]))
	}
	// Record edit sudah masuk file underlying meski fsync dilaporkan gagal;
	// reopen melihat versi baru yang merujuk output. Output tidak boleh
	// dihapus oleh jalur gagal.
	log2, version, err := manifest.Open(base, manifest.Options{})
	if err != nil {
		t.Fatalf("reopen setelah sync manifest gagal: %v", err)
	}
	defer func() { _ = log2.Close() }()
	if len(version.Files[0]) != 0 || len(version.Files[1]) == 0 {
		t.Fatalf("versi recovered tidak memuat output compaction: L0=%d L1=%d",
			len(version.Files[0]), len(version.Files[1]))
	}
	assertModel(t, base, version, model)
}

func TestCompaction_gagalAppend_versiLamaTetap_outputDibersihkan(t *testing.T) {
	fs := vfs.NewMem()
	vs, model := buildFlushed(t, fs, 5, 0, func(i int) map[string][]byte {
		return map[string][]byte{fmt.Sprintf("k%d", i): []byte("v")}
	})
	// tutup manifest → Append gagal (simulasi disk penuh/IO error)
	if err := vs.log.Close(); err != nil {
		t.Fatal(err)
	}
	job := pickCompaction(vs.Current(), 4, 2<<20)
	e := &Engine{fs: fs, vs: vs}
	if err := e.runCompaction(job); err == nil {
		t.Fatal("Append harus gagal — log sudah ditutup")
	}
	// versi lama tetap current dan seluruh file input masih ada
	assertModel(t, fs, vs.Current(), model)
	// output gagal dibersihkan: disk hanya berisi file versi
	names, _ := fs.List("sst")
	v := vs.Current()
	total := 0
	for lvl := range v.Files {
		total += len(v.Files[lvl])
	}
	if len(names) != total {
		t.Fatalf("disk %d file, versi %d — output gagal tidak dibersihkan", len(names), total)
	}
}

func TestCompaction_engine_endToEnd_model(t *testing.T) {
	fs := vfs.NewMem()
	e, err := Open(fs, Options{InsecureNoEncryption: true, MemTableSize: 1, L0Trigger: 3, TargetFileSize: 8 << 10, SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	model := map[string]string{}
	for i := 0; i < 400; i++ {
		k := []byte(fmt.Sprintf("k%04d", i%150)) // overlap antar batch
		v := []byte(fmt.Sprintf("v%d", i))
		b := &wal.Batch{}
		if i%17 == 0 {
			b.Ops = []wal.Op{wal.OpDelete(1, k)}
			delete(model, string(k))
		} else {
			b.Ops = []wal.Op{wal.OpPut(1, k, v)}
			model[string(k)] = string(v)
		}
		if err := e.Commit(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	// buka ulang: verifikasi seluruh model
	e2, err := Open(fs, Options{InsecureNoEncryption: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e2.Close() }()
	for k, want := range model {
		got, found, err := e2.Get([]byte(k))
		if err != nil || !found || string(got) != want {
			t.Fatalf("kunci %q = %q found=%v err=%v, mau %q", k, got, found, err, want)
		}
	}
	// tidak ada kunci hantu
	names, _ := fs.List("sst")
	if len(names) == 0 {
		t.Fatal("tidak ada SST — flush/compaction tidak berjalan")
	}
}
