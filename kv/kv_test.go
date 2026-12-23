package kv

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

func openDB(t *testing.T) (*DB, *vfs.MemFS) {
	t.Helper()
	fs := vfs.NewMem()
	db, err := Open("data", &Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	return db, fs
}

func TestDB_blockCacheConfiguredAndNegativeRejected(t *testing.T) {
	fs := vfs.NewMem()
	db, err := Open("data", &Options{InsecureNoEncryption: true, FS: fs, MemTableSize: 1, MaxFlushBytes: 1 << 20, BlockCacheBytes: 1 << 20, DisableBackgroundFlush: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("cache"), bytes.Repeat([]byte("value"), 32)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := db.Get([]byte("cache")); err != nil {
			t.Fatal(err)
		}
	}
	hits, _, _ := db.e.BlockCacheStats()
	if hits == 0 {
		t.Fatal("KV reads did not use configured block cache")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open("bad", &Options{InsecureNoEncryption: true, FS: vfs.NewMem(), BlockCacheBytes: -1}); err == nil {
		t.Fatal("negative cache capacity must fail")
	}
}

func TestDB_compactionMemoryBytesWiredAndNegativeRejected(t *testing.T) {
	fs := vfs.NewMem()
	db, err := Open("data", &Options{InsecureNoEncryption: true, FS: fs, CompactionMemoryBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open("bad", &Options{InsecureNoEncryption: true, FS: vfs.NewMem(), CompactionMemoryBytes: -1}); !errs.Is(err, "IC2004") {
		t.Fatalf("CompactionMemoryBytes negatif harus IC2004, dapat %v", err)
	}
}

func TestDB_putGetDelete_roundtrip(t *testing.T) {
	db, _ := openDB(t)
	defer func() { _ = db.Close() }()

	if err := db.Put([]byte("user:1"), []byte("ani")); err != nil {
		t.Fatal(err)
	}
	v, err := db.Get([]byte("user:1"))
	if err != nil || string(v) != "ani" {
		t.Fatalf("get = %q err=%v", v, err)
	}
	if err := db.Delete([]byte("user:1")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get([]byte("user:1")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("hapus harus ErrNotFound: %v", err)
	}
	// kunci yang tidak pernah ada
	if _, err := db.Get([]byte("tak-ada")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ErrNotFound: %v", err)
	}
}

func TestDB_batchAtomik_semuaAtauTidak(t *testing.T) {
	db, _ := openDB(t)
	defer func() { _ = db.Close() }()

	b := db.NewBatch()
	b.Put([]byte("a"), []byte("1"))
	b.Delete([]byte("x"))
	b.Put([]byte("b"), []byte("2"))
	if err := db.Apply(b); err != nil {
		t.Fatal(err)
	}
	if v, err := db.Get([]byte("a")); err != nil || string(v) != "1" {
		t.Fatalf("a: %q %v", v, err)
	}
	if _, err := db.Get([]byte("x")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("x: %v", err)
	}
	// batch kosong no-op
	if err := db.Apply(db.NewBatch()); err != nil {
		t.Fatal(err)
	}
}

func TestDB_flushOtomatis_dataBertahanLintaSST(t *testing.T) {
	fs := vfs.NewMem()
	// ambang kecil: 3 flush cepat
	db, err := Open("data", &Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true, MemTableSize: 1, MaxFlushBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	// tulis 120 kunci × ~1 KB → beberapa rotasi
	for i := 0; i < 120; i++ {
		val := make([]byte, 1024)
		for j := range val {
			val[j] = byte(i)
		}
		if err := db.Put([]byte(fmt.Sprintf("k%04d", i)), val); err != nil {
			t.Fatal(err)
		}
	}
	// sebagian diperbarui, sebagian dihapus
	if err := db.Put([]byte("k0005"), []byte("baru")); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete([]byte("k0010")); err != nil {
		t.Fatal(err)
	}

	// verifikasi isi lintas SST + memtable
	for i := 0; i < 120; i++ {
		v, err := db.Get([]byte(fmt.Sprintf("k%04d", i)))
		switch i {
		case 5:
			if err != nil || string(v) != "baru" {
				t.Fatalf("k0005: %q %v", v, err)
			}
		case 10:
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("k0010 harus terhapus: %v", err)
			}
		default:
			if err != nil || len(v) != 1024 || v[0] != byte(i) {
				t.Fatalf("k%04d: len=%d err=%v", i, len(v), err)
			}
		}
	}
	names, _ := fs.List("sst")
	if len(names) == 0 {
		t.Fatal("flush tidak terjadi — ambang tidak bekerja")
	}
}

func TestDB_snapshot_konsistenMelawanTulisBaru(t *testing.T) {
	db, _ := openDB(t)
	defer func() { _ = db.Close() }()

	_ = db.Put([]byte("s"), []byte("lama"))
	snap, err := db.NewSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { snap.Release() }()

	// tulis baru setelah snapshot
	_ = db.Put([]byte("s"), []byte("baru"))
	_ = db.Delete([]byte("s"))
	_ = db.Put([]byte("t"), []byte("tulis-baru"))

	// snapshot memandang dunia lama
	if v, err := snap.Get([]byte("s")); err != nil || string(v) != "lama" {
		t.Fatalf("snapshot s = %q %v, mau lama", v, err)
	}
	if _, err := snap.Get([]byte("t")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("snapshot t = %v, mau ErrNotFound", err)
	}
	// iterator snapshot: hanya kunci lama
	it, err := snap.NewIterator(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { it.Close() }()
	n := 0
	for it.First(); it.Valid(); it.Next() {
		n++
		if string(it.Key()) != "s" || string(it.Value()) != "lama" {
			t.Fatalf("snapshot iterasi salah: %q %q", it.Key(), it.Value())
		}
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("iterasi = %d, mau 1", n)
	}
	// DB hidup terlihat: t tidak ada lagi (dihapus), s tidak ada
	if _, err := db.Get([]byte("s")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("db s: %v", err)
	}
	if _, err := db.Get([]byte("t")); err != nil || string(it.Value()) == "tulis-baru" {
		_ = err // nilai t benar via Get
	}
	if v, err := db.Get([]byte("t")); err != nil || string(v) != "tulis-baru" {
		t.Fatalf("db t: %q %v", v, err)
	}
}

func TestDB_iteratorBounds_setengahTerbuka(t *testing.T) {
	db, _ := openDB(t)
	defer func() { _ = db.Close() }()

	for _, k := range []string{"user:1", "user:2", "user:3", "sesi:1"} {
		_ = db.Put([]byte(k), []byte("v-"+k))
	}
	snap, err := db.NewSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { snap.Release() }()
	it, err := snap.NewIterator([]byte("user:"), []byte("user;"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { it.Close() }()
	var got []string
	for it.First(); it.Valid(); it.Next() {
		got = append(got, string(it.Key()))
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != "user:1" || got[2] != "user:3" {
		t.Fatalf("bounds: %v", got)
	}
	if !it.SeekGE([]byte("user:2")) || string(it.Key()) != "user:2" {
		t.Fatalf("SeekGE dalam bounds: valid=%v key=%q", it.Valid(), it.Key())
	}
	if it.SeekGE([]byte("user;")) || it.Valid() {
		t.Fatal("SeekGE di atas upper harus tidak valid")
	}
	if !it.SeekGE([]byte("user:0")) || string(it.Key()) != "user:1" {
		t.Fatalf("SeekGE di bawah lower: valid=%v key=%q", it.Valid(), it.Key())
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestDB_reopen_dataBertahan(t *testing.T) {
	fs := vfs.NewMem()
	db, err := Open("data", &Options{InsecureNoEncryption: true, FS: fs})
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Put([]byte("awet"), []byte("ya"))
	_ = db.Put([]byte("hilang?"), []byte("tidak"))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db2, err := Open("data", &Options{InsecureNoEncryption: true, FS: fs})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db2.Close() }()
	if v, err := db2.Get([]byte("awet")); err != nil || string(v) != "ya" {
		t.Fatalf("awet: %q %v", v, err)
	}
	if v, err := db2.Get([]byte("hilang?")); err != nil || string(v) != "tidak" {
		t.Fatalf("hilang?: %q %v", v, err)
	}
}

func TestDB_SSTterenkripsi_reopenDanKeyWajib(t *testing.T) {
	fs := vfs.NewMem()
	master := bytes.Repeat([]byte{0x5a}, 32)
	opts := &Options{FS: fs, SyncAlways: true, MemTableSize: 1, MaxFlushBytes: 1 << 20, MasterKey: master}
	db, err := Open("data", opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("secret-key"), []byte("SECRET-CANARY")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := fs.List("sst")
	if err != nil || len(files) == 0 {
		t.Fatalf("flush terenkripsi tidak ada: files=%v err=%v", files, err)
	}
	for _, name := range files {
		f, err := fs.Open("sst/" + name)
		if err != nil {
			t.Fatal(err)
		}
		st, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		raw := make([]byte, st.Size)
		if _, err := f.ReadAt(raw, 0); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		if bytes.Contains(raw, []byte("SECRET-CANARY")) {
			t.Fatalf("plaintext ditemukan di %s", name)
		}
	}
	db, err = Open("data", opts)
	if err != nil {
		t.Fatal(err)
	}
	value, err := db.Get([]byte("secret-key"))
	if err != nil || string(value) != "SECRET-CANARY" {
		t.Fatalf("reopen get=%q err=%v", value, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []*Options{
		{FS: fs},
		{FS: fs, MasterKey: bytes.Repeat([]byte{0x6b}, 32)},

		{FS: fs},
		{FS: fs, MasterKey: bytes.Repeat([]byte{0x6b}, 32)},
	} {
		badDB, err := Open("data", bad)
		if err != nil {
			continue
		}
		_, err = badDB.Get([]byte("secret-key"))
		_ = badDB.Close()
		if !errs.Is(err, "IC7001") && !errs.Is(err, "IC7002") {
			t.Fatalf("key kosong/salah harus ditolak, got %v", err)
		}
	}
}

func TestDB_lock_prosesKeduaDitolak_lepasSaatClose(t *testing.T) {
	fs := vfs.NewMem()
	db, err := Open("data", &Options{InsecureNoEncryption: true, FS: fs})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open("data", &Options{InsecureNoEncryption: true, FS: fs}); !errors.Is(err, ErrLocked) {
		t.Fatalf("proses kedua harus ErrLocked: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db3, err := Open("data", &Options{InsecureNoEncryption: true, FS: fs})
	if err != nil {
		t.Fatalf("setelah close harus bisa dibuka: %v", err)
	}
	_ = db3.Close()
}

func TestDB_setelahClose_ErrClosed(t *testing.T) {
	db, _ := openDB(t)
	_ = db.Put([]byte("a"), []byte("1"))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("b"), []byte("2")); err == nil {
		t.Fatal("put setelah close harus gagal")
	}
	if _, err := db.Get([]byte("a")); err == nil {
		t.Fatal("get setelah close harus gagal")
	}
	// double close aman
	if err := db.Close(); err != nil {
		t.Fatalf("double close: %v", err)
	}
}
