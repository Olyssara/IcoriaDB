package sstable

import (
	"encoding/binary"
	"fmt"
	"testing"
)

func TestFilter_mayContain_semuaHadir(t *testing.T) {
	fb := NewFilterBuilder(10)
	const n = 5000
	keys := make([][]byte, n)
	for i := 0; i < n; i++ {
		keys[i] = []byte(fmt.Sprintf("user%06d", i))
		fb.Add(keys[i])
	}
	f := fb.Finish()
	if f == nil {
		t.Fatal("payload nil")
	}
	flt, err := newFilter(f)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if !flt.MayContain(keys[i]) {
			t.Fatalf("false negative di %s", keys[i])
		}
	}
}

func TestFilter_falsePositive_sesuaiTarget(t *testing.T) {
	fb := NewFilterBuilder(10)
	const n = 10000
	for i := 0; i < n; i++ {
		fb.Add([]byte(fmt.Sprintf("hadir%06d", i)))
	}
	flt, err := newFilter(fb.Finish())
	if err != nil {
		t.Fatal(err)
	}
	fp := 0
	for i := 0; i < n; i++ {
		if flt.MayContain([]byte(fmt.Sprintf("absen%06d", i))) {
			fp++
		}
	}
	// teoretis ~0,85% untuk 10 bit/key, 7 probe, blok 512 bit
	if rate := float64(fp) / n; rate > 0.02 {
		t.Fatalf("false positive = %.3f%% > 2%%", rate*100)
	}
}

func TestFilter_tanpaKey_nil(t *testing.T) {
	if fb := NewFilterBuilder(10); fb.Finish() != nil {
		t.Fatal("builder kosong harus nil")
	}
}

func TestFilter_korup_ditolak(t *testing.T) {
	if _, err := newFilter([]byte("short")); err == nil {
		t.Fatal("payload pendek harus ditolak")
	}
	bad := make([]byte, filterHeaderSize+64)
	if _, err := newFilter(bad); err == nil {
		t.Fatal("magic salah harus ditolak")
	}
	good := make([]byte, filterHeaderSize+64)
	binary.LittleEndian.PutUint32(good[0:], filterMagic)
	binary.LittleEndian.PutUint32(good[5:], 1)
	if _, err := newFilter(good); err != nil {
		t.Fatalf("payload valid ditolak: %v", err)
	}
	good[5] = 2 // num_lines=2, data 64 B → ukuran tidak cocok
	if _, err := newFilter(good); err == nil {
		t.Fatal("ukuran tidak cocok harus ditolak")
	}
}

func TestSSTable_filter_dipakaiGet(t *testing.T) {
	fs := newTestFS(t)
	const n = 2000
	buildTestTable(t, fs, "sst/000001.sst", n, Options{FileID: 1})
	r, err := OpenReader(fs, "sst/000001.sst")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if r.filter == nil {
		t.Fatal("filter tidak dimuat")
	}
	// key hadir
	if v, found, err := r.Get(makeIKey("user001000", uint64(n-1000), kindValue)); err != nil || !found || string(v) != "value001000" {
		t.Fatalf("get hadir: v=%q found=%v err=%v", v, found, err)
	}
	// key tidak hadir: harus ditolak bloom (found=false, tanpa error)
	if _, found, err := r.Get(makeIKey("absen-sekali", 1, kindValue)); err != nil || found {
		t.Fatalf("get absen: found=%v err=%v", found, err)
	}
}

func TestSSTable_tanpaFilter_opsiNegatif(t *testing.T) {
	fs := newTestFS(t)
	b, err := OpenBuilder(fs, "sst/000001.sst", Options{FileID: 1, BitsPerKey: -1})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Add(makeIKey("k", 1, kindValue), []byte("v")); err != nil {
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
	if r.filter != nil {
		t.Fatal("filter tidak boleh ada")
	}
	if _, found, err := r.Get(makeIKey("k", 1, kindValue)); err != nil || !found {
		t.Fatalf("get: found=%v err=%v", found, err)
	}
}
