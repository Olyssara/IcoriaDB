package manifest

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

func metaFile(level int, id uint64, lo, hi string) FileMeta {
	f := FileMeta{
		Level: level, FileID: id, Size: int64(100 + id),
		MinTS: id, MaxTS: id + 5,
	}
	f.Smallest = []byte(lo)
	f.Largest = []byte(hi)
	for i := range f.SHA384 {
		f.SHA384[i] = byte(id + uint64(i))
	}
	return f
}

func TestEdit_roundtrip_semuaTag(t *testing.T) {
	e := &Edit{
		Snapshot:         true,
		Comparator:       "icoria",
		LogNumber:        7,
		NextFileNum:      345,
		LastSeq:          9000,
		NewFiles:         []FileMeta{metaFile(0, 12, "a", "m"), metaFile(3, 13, "n", "z")},
		DeletedFiles:     []FileMeta{{Level: 1, FileID: 9}},
		NewBlobs:         []BlobMeta{{FileID: 20, Size: 4096, LiveBytes: 3000}},
		DeletedBlobs:     []uint64{4, 5},
		CompactPtrs:      []CompactPointer{{Level: 2, Key: []byte("kompak")}},
		GCWatermark:      777,
		HasGCWatermark:   true,
		FormatUpgrade:    2,
		HasFormatUpgrade: true,
	}
	got, err := decodeEdit(encodeEdit(e))
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(*got) != fmt.Sprint(*e) {
		t.Fatalf("roundtrip berbeda:\n got %+v\n want %+v", *got, *e)
	}
}

func TestEdit_decode_payloadTerpotong_error(t *testing.T) {
	e := &Edit{NewFiles: []FileMeta{metaFile(0, 1, "a", "b")}}
	payload := encodeEdit(e)
	for cut := 1; cut < len(payload); cut++ {
		if _, err := decodeEdit(payload[:cut]); err == nil {
			t.Fatalf("payload terpotong %d byte harus error", cut)
		} else if !errs.Is(err, "IC1003") {
			t.Fatalf("cut %d: bukan IC1003: %v", cut, err)
		}
	}
}

func TestEdit_decode_tagAsing_error(t *testing.T) {
	payload := []byte{99, 1}
	_, err := decodeEdit(payload)
	if !errs.Is(err, "IC1003") {
		t.Fatalf("tag asing harus IC1003: %v", err)
	}
}

func TestVersion_apply_editTidakSah_error(t *testing.T) {
	cases := map[string]*Edit{
		"id nol":        {NewFiles: []FileMeta{{Level: 0}}},
		"size negatif":  {NewFiles: []FileMeta{{Level: 0, FileID: 1, Size: -1}}},
		"key terbalik":  {NewFiles: []FileMeta{metaFile(0, 1, "z", "a")}},
		"level liar":    {NewFiles: []FileMeta{{Level: 99, FileID: 1}}},
		"id duplikat":   {NewFiles: []FileMeta{metaFile(0, 1, "a", "b"), metaFile(1, 1, "c", "d")}},
		"bentrok blob":  {NewBlobs: []BlobMeta{{FileID: 3}}, NewFiles: []FileMeta{metaFile(0, 3, "a", "b")}},
		"blob duplikat": {NewBlobs: []BlobMeta{{FileID: 3}, {FileID: 3}}},
	}
	v := NewVersion()
	for name, e := range cases {
		if _, err := v.Apply(e); err == nil {
			t.Fatalf("%s harus error", name)
		}
	}
}

func TestVersion_apply_tambahHapus_idempoten(t *testing.T) {
	v := NewVersion()
	v, err := v.Apply(&Edit{
		Comparator: "icoria", NextFileNum: 5, LastSeq: 42,
		NewFiles: []FileMeta{metaFile(0, 1, "a", "m"), metaFile(0, 2, "m", "z")},
	})
	if err != nil {
		t.Fatal(err)
	}
	// hapus file yang tidak ada: no-op (replay harus idempoten)
	v2, err := v.Apply(&Edit{DeletedFiles: []FileMeta{{Level: 1, FileID: 99}}})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(*v2) != fmt.Sprint(*v) {
		t.Fatal("hapus id yang tidak ada tidak boleh mengubah versi")
	}
	// versi lama tetap utuh (COW)
	if len(v.Files[0]) != 2 {
		t.Fatalf("versi lama berubah: %d file", len(v.Files[0]))
	}
	// hapus satu, tambah blob, cek
	v3, err := v2.Apply(&Edit{
		DeletedFiles: []FileMeta{{Level: 0, FileID: 1}},
		NewBlobs:     []BlobMeta{{FileID: 7, Size: 100, LiveBytes: 90}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(v3.Files[0]) != 1 || len(v3.Blobs) != 1 {
		t.Fatalf("hasil akhir salah: %+v", v3)
	}
	if v3.LastSeq != 42 || v3.NextFileNum != 5 {
		t.Fatalf("skalar hilang: %+v", v3)
	}
}

func newManifest(t *testing.T, opts Options) (*Log, *vfs.MemFS) {
	t.Helper()
	fs := vfs.NewMem()
	l, _, err := Open(fs, opts)
	if err != nil {
		t.Fatal(err)
	}
	return l, fs
}

func testOpts() Options {
	return Options{
		DBUUID:     [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		HLC:        100,
		Comparator: "icoria",
		SyncAlways: true,
	}
}

func TestLog_reopen_membangunVersi(t *testing.T) {
	fs := vfs.NewMem()
	l, _, err := Open(fs, testOpts())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(&Edit{Comparator: "icoria", NextFileNum: 2}); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(&Edit{NewFiles: []FileMeta{metaFile(0, 1, "a", "m")}}); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(&Edit{LastSeq: 10, NewFiles: []FileMeta{metaFile(0, 2, "n", "z")}}); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(&Edit{DeletedFiles: []FileMeta{{Level: 0, FileID: 1}}}); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()

	l2, v, err := Open(fs, testOpts())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l2.Close() }()
	if len(v.Files[0]) != 1 || v.Files[0][0].FileID != 2 {
		t.Fatalf("file salah: %+v", v.Files[0])
	}
	if v.LastSeq != 10 || v.NextFileNum != 2 || v.Comparator != "icoria" {
		t.Fatalf("skalar salah: %+v", v)
	}
	if len(v2Files(v)) != 0 {
		t.Fatal("file yang dihapus tidak boleh muncul kembali")
	}
}

func v2Files(v *Version) []FileMeta { return v.Files[1] }

func TestLog_ekorRusak_editTerakhirHilang_recoverySukses(t *testing.T) {
	fs := vfs.NewMem()
	l, _, err := Open(fs, testOpts())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(&Edit{LastSeq: 1, NewFiles: []FileMeta{metaFile(0, 1, "a", "b")}}); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(&Edit{LastSeq: 2, NewFiles: []FileMeta{metaFile(0, 2, "c", "d")}}); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()

	// simulasi crash saat menulis edit ke-3: sampah di ekor
	name := l.Name()
	f, _ := fs.Open(name)
	st, _ := f.Stat()
	if _, err := f.WriteAt([]byte{0xDE, 0xAD, 0xBE, 0xEF}, st.Size); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	_, v, err := Open(fs, testOpts())
	if err != nil {
		t.Fatalf("ekor rusak = crash biasa, bukan error: %v", err)
	}
	if v.LastSeq != 2 || len(v.Files[0]) != 2 {
		t.Fatalf("versi hasil recovery salah: %+v", v)
	}
}

func TestLog_korupsiTengah_error_IC1003(t *testing.T) {
	fs := vfs.NewMem()
	l, _, err := Open(fs, testOpts())
	if err != nil {
		t.Fatal(err)
	}
	// edit cukup besar menyeberang banyak blok
	big := bytes.Repeat([]byte("k"), 40_000)
	for i := 0; i < 5; i++ {
		e := &Edit{LastSeq: uint64(i + 1), CompactPtrs: []CompactPointer{{Level: 0, Key: big}}}
		if err := l.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.Close()

	f, _ := fs.Open(l.Name())
	if _, err := f.WriteAt([]byte{0xFF}, 64+40); err != nil { // setelah header
		t.Fatal(err)
	}
	_ = f.Close()

	_, _, err = Open(fs, testOpts())
	if err == nil {
		t.Fatal("korupsi tengah harus error")
	}
	if !errs.Is(err, "IC1003") {
		t.Fatalf("bukan IC1003: %v", err)
	}
}

func TestLog_rotasiCheckpoint_versiUtuh_manifestLamaHapus(t *testing.T) {
	fs := vfs.NewMem()
	opts := testOpts()
	opts.CheckpointSize = 1 // rotasi di setiap Append
	l, _, err := Open(fs, opts)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		e := &Edit{LastSeq: uint64(i), NextFileNum: uint64(i + 1),
			NewFiles: []FileMeta{metaFile(0, uint64(i), "a", "z")}}
		if err := l.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.Close()

	names, _ := fs.List("")
	var manifests int
	for _, n := range names {
		if len(n) > 9 && n[:9] == "MANIFEST-" {
			manifests++
		}
	}
	if manifests != 1 {
		t.Fatalf("manifest lama harus terhapus, sisa %d: %v", manifests, names)
	}
	_, v, err := Open(fs, opts)
	if err != nil {
		t.Fatal(err)
	}
	if v.LastSeq != 5 || v.NextFileNum != 6 || len(v.Files[0]) != 5 {
		t.Fatalf("versi pasca-rotasi salah: %+v", v)
	}
}

func TestLog_dbBaru_tanpaCurrent_versiKosong_CURRENTdibuat(t *testing.T) {
	fs := vfs.NewMem()
	l, v, err := Open(fs, testOpts())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if v.NextFileNum != 1 || v.Comparator != "icoria" {
		t.Fatalf("versi baru salah: %+v", v)
	}
	if _, err := fs.Open("CURRENT"); err != nil {
		t.Fatalf("CURRENT harus ada: %v", err)
	}
	if _, err := fs.Open("CURRENT.tmp"); err == nil {
		t.Fatal("CURRENT.tmp harus sudah diganti nama")
	}
}

func TestLog_header_uuidTidakCocok_error(t *testing.T) {
	fs := vfs.NewMem()
	l, _, err := Open(fs, testOpts())
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()

	bad := testOpts()
	bad.DBUUID = [16]byte{9, 9, 9}
	_, _, err = Open(fs, bad)
	if !errs.Is(err, "IC1003") {
		t.Fatalf("uuid tidak cocok harus IC1003: %v", err)
	}
}

func TestLog_currentDangling_error(t *testing.T) {
	fs := vfs.NewMem()
	f, err := fs.Create("CURRENT")
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	_, _, err = Open(fs, testOpts())
	if !errs.Is(err, "IC1003") {
		t.Fatalf("CURRENT tanpa manifest harus IC1003: %v", err)
	}
}

func TestLog_editKosong_noOp(t *testing.T) {
	l, fs := newManifest(t, testOpts())
	defer func() { _ = l.Close() }()
	before := l.rw.Offset()
	if err := l.Append(&Edit{}); err != nil {
		t.Fatal(err)
	}
	if l.rw.Offset() != before {
		t.Fatal("edit kosong tidak boleh menulis apa pun")
	}
	_ = fs
}
