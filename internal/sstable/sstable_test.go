package sstable

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/crc32c"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// makeIKey menyusun kunci internal: user ‖ ^ts (BE, 8) ‖ kind.
func makeIKey(user string, ts uint64, kind byte) []byte {
	k := make([]byte, 0, len(user)+9)
	k = append(k, user...)
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], ^ts)
	k = append(k, b[:]...)
	k = append(k, kind)
	return k
}

func iUser(k []byte) string { return string(k[:len(k)-9]) }

// anyVersion target pencarian "versi termuda dari user key": ts_inv
// terkecil (0) + kind 0 — mendahului semua versi nyata.
func anyVersion(user string) []byte {
	k := make([]byte, 0, len(user)+9)
	k = append(k, user...)
	k = append(k, 0, 0, 0, 0, 0, 0, 0, 0, 0)
	return k
}

func newTestFS(t *testing.T) vfs.FS {
	t.Helper()
	fs := vfs.NewMem()
	return fs
}

func buildTestTable(t *testing.T, fs vfs.FS, name string, entries int, opts Options) {
	t.Helper()
	b, err := OpenBuilder(fs, name, opts)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < entries; i++ {
		key := makeIKey(fmt.Sprintf("user%06d", i), uint64(entries-i), kindValue)
		val := []byte(fmt.Sprintf("value%06d", i))
		if err := b.Add(key, val); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Finish(); err != nil {
		t.Fatal(err)
	}
}

func TestSSTable_roundtrip_iterasiDanGet(t *testing.T) {
	fs := newTestFS(t)
	const n = 2500
	buildTestTable(t, fs, "sst/000001.sst", n, Options{FileID: 1})

	r, err := OpenReader(fs, "sst/000001.sst")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	if got := r.Entries(); got != n {
		t.Fatalf("entries = %d, mau %d", got, n)
	}
	fk, err := r.FirstKey()
	if err != nil {
		t.Fatal(err)
	}
	if iUser(fk) != "user000000" {
		t.Fatalf("firstKey = %s", iUser(fk))
	}
	lk, err := r.LastKey()
	if err != nil {
		t.Fatal(err)
	}
	if iUser(lk) != fmt.Sprintf("user%06d", n-1) {
		t.Fatalf("lastKey = %s", iUser(lk))
	}

	// iterasi penuh
	it, err := r.Iter()
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	count := 0
	prev := []byte{}
	for ; it.Valid(); it.Next() {
		if count > 0 && bytes.Compare(it.Key(), prev) <= 0 {
			t.Fatalf("urutan rusak di %d", count)
		}
		prev = append(prev[:0], it.Key()...)
		want := fmt.Sprintf("value%06d", count)
		if string(it.Value()) != want {
			t.Fatalf("value %d = %q, mau %q", count, it.Value(), want)
		}
		count++
	}
	if it.Err() != nil {
		t.Fatal(it.Err())
	}
	if count != n {
		t.Fatalf("iterasi = %d, mau %d", count, n)
	}

	// Get exact
	target := makeIKey("user001234", uint64(n-1234), kindValue)
	v, found, err := r.Get(target)
	if err != nil || !found || string(v) != "value001234" {
		t.Fatalf("get: v=%q found=%v err=%v", v, found, err)
	}
	if _, found, _ := r.Get(makeIKey("tidak-ada", 1, kindValue)); found {
		t.Fatal("key asing tidak boleh ditemukan")
	}
}

func TestSSTable_seek_pindahBlok(t *testing.T) {
	fs := newTestFS(t)
	buildTestTable(t, fs, "sst/000001.sst", 3000, Options{FileID: 1, BlockSize: 512})
	r, err := OpenReader(fs, "sst/000001.sst")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	it, err := r.Iter()
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()

	// seek ke tengah
	target := anyVersion("user001500")
	if !it.Seek(target) {
		t.Fatal("seek gagal")
	}
	if iUser(it.Key()) != "user001500" {
		t.Fatalf("seek = %s, mau user001500", iUser(it.Key()))
	}
	// lanjut sampai habis
	count := 1500
	for ; it.Valid(); it.Next() {
		count++
	}
	if count != 3000 {
		t.Fatalf("sisa = %d, mau 3000", count)
	}
	// seek melewati akhir
	target2 := anyVersion("zzz")
	if it.Seek(target2) {
		t.Fatal("seek melewati akhir harus gagal")
	}
	// seek ke belakang setelah habis tetap bekerja (state idx masih utuh)
	target3 := anyVersion("user000010")
	if !it.Seek(target3) || iUser(it.Key()) != "user000010" {
		t.Fatalf("seek ulang = %v", iUser(it.Key()))
	}
}

func TestSSTable_multiBlok_restart(t *testing.T) {
	fs := newTestFS(t)
	// kunci dengan prefix sama panjang → shared compression jalan
	b, err := OpenBuilder(fs, "sst/000001.sst", Options{FileID: 1, BlockSize: 300})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 500; i++ {
		key := makeIKey(fmt.Sprintf("shared-prefix-%06d", i), uint64(500-i), kindValue)
		if err := b.Add(key, []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenReader(fs, "sst/000001.sst")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	it, err := r.Iter()
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	n := 0
	for ; it.Valid(); it.Next() {
		if want := fmt.Sprintf("shared-prefix-%06d", n); iUser(it.Key()) != want {
			t.Fatalf("posisi %d: %s != %s", n, iUser(it.Key()), want)
		}
		n++
	}
	if n != 500 {
		t.Fatalf("n = %d", n)
	}
}

func TestSSTable_korupsi_crcDitolak(t *testing.T) {
	fs := newTestFS(t)
	buildTestTable(t, fs, "sst/000001.sst", 100, Options{FileID: 1})
	// rusak satu byte di tengah file (area data)
	f, _ := fs.Open("sst/000001.sst")
	st, _ := f.Stat()
	raw := make([]byte, st.Size)
	_, _ = f.ReadAt(raw, 0)
	_ = f.Close()
	raw[headerSize+100] ^= 0xFF
	_ = fs.Remove("sst/000001.sst")
	nf, _ := fs.Create("sst/000001.sst")
	_, _ = nf.WriteAt(raw, 0)
	_ = nf.Close()

	if _, err := OpenReader(fs, "sst/000001.sst"); err == nil {
		t.Fatal("file korup harus ditolak")
	}
}

func TestSSTable_footerRusak_ditolak(t *testing.T) {
	footer := make([]byte, 0, footerSize)
	footer = EncodeFooter(footer, BlockHandle{1, 2}, BlockHandle{3, 4}, 99)
	footer[60] = 'X' // magic rusak
	if _, _, _, err := DecodeFooter(footer); err == nil {
		t.Fatal("magic salah harus error")
	}
	// handle pad non-nol
	footer2 := make([]byte, 0, footerSize)
	footer2 = EncodeFooter(footer2, BlockHandle{1, 2}, BlockHandle{3, 4}, 99)
	footer2[5] = 0xAA
	if _, _, _, err := DecodeFooter(footer2); err == nil {
		t.Fatal("pad handle harus divalidasi")
	}
}

func TestSSTable_footer_crc32cVektor(t *testing.T) {
	// sanity: crc32c yang dipakai memang verifikasi standar
	if crc32c.Checksum([]byte("123456789")) != 0xE3069283 {
		t.Fatal("crc32c vektor resmi meleset")
	}
}

func TestSSTable_blokKecilSatuEntriPerBlok(t *testing.T) {
	fs := newTestFS(t)
	b, err := OpenBuilder(fs, "sst/000001.sst", Options{FileID: 1, BlockSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		if err := b.Add(makeIKey(fmt.Sprintf("k%03d", i), uint64(50-i), kindValue), []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenReader(fs, "sst/000001.sst")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	it, err := r.Iter()
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	n := 0
	for ; it.Valid(); it.Next() {
		n++
	}
	if n != 50 {
		t.Fatalf("n = %d", n)
	}
}

func TestSSTable_tombstone_roundtrip(t *testing.T) {
	fs := newTestFS(t)
	b, err := OpenBuilder(fs, "sst/000001.sst", Options{FileID: 1})
	if err != nil {
		t.Fatal(err)
	}
	// tombstone: ts terbaru (300) tanpa value, lalu versi lama bernilai
	if err := b.Add(makeIKey("k", 300, kindTombstone), nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Add(makeIKey("k", 100, kindValue), []byte("lama")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenReader(fs, "sst/000001.sst")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if got := r.Entries(); got != 2 {
		t.Fatalf("entries = %d", got)
	}
	v, found, err := r.Get(makeIKey("k", 300, kindTombstone))
	if err != nil || !found || len(v) != 0 {
		t.Fatalf("tombstone: v=%q found=%v err=%v", v, found, err)
	}
	v, found, err = r.Get(makeIKey("k", 100, kindValue))
	if err != nil || !found || string(v) != "lama" {
		t.Fatalf("versi lama: v=%q found=%v err=%v", v, found, err)
	}
}
