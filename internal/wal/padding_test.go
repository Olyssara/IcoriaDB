package wal

import (
	"testing"
)

// Padding menengah file dulu membuat recovery berhenti prematur (record
// sesudah blok yang di-padding hilang). Reader harus lanjut ke blok
// berikutnya — ON_DISK_FORMAT §4 hanya menghentikan di ekor rusak.
func TestWal_paddingTengahFile_lanjutBlokBerikutnya(t *testing.T) {
	l, fs := newLog(t)
	defer func() { _ = l.Close() }()

	// batch pertama tepat menyisakan 7 byte ruang di blok (payload 32754,
	// record 32761): batch berikutnya tak muat → writer menulis PADDING
	// dan melanjutkan di blok kedua.
	first := make([]byte, BlockSize-HeaderSize-7)
	for i := range first {
		first[i] = byte(i)
	}
	b1 := &Batch{Ops: []Op{OpPut(1, []byte("a"), first)}}
	if err := l.AppendSync(b1); err != nil {
		t.Fatal(err)
	}
	b2 := &Batch{Ops: []Op{OpPut(1, []byte("b"), []byte("v"))}}
	if err := l.AppendSync(b2); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()

	rec, err := OpenReader("data", fs).Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Batches) != 2 || rec.LastSeq != 2 {
		t.Fatalf("record setelah padding harus terbaca: %d batch lastSeq %d",
			len(rec.Batches), rec.LastSeq)
	}
	if got := rec.Batches[1].Ops[0].Key; string(got) != "b" {
		t.Fatalf("batch kedua salah: %s", got)
	}
}
