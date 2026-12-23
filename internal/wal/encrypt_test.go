package wal

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

const walCanary = "ICORIA-CANARY-WAL-9a5b1c7d"

func testMaster(seed byte) []byte {
	m := make([]byte, 32)
	for i := range m {
		m[i] = seed + byte(i)
	}
	return m
}

func newTestKeyring(t *testing.T, seed uint64, masterSeed byte) *crypto.Keyring {
	t.Helper()
	kr, err := crypto.NewKeyring(testMaster(masterSeed), 1, env.NewRand(seed))
	if err != nil {
		t.Fatal(err)
	}
	return kr
}

func readAllFiles(t *testing.T, fs vfs.FS, dir string) map[string][]byte {
	t.Helper()
	names, err := fs.List(dir)
	if err != nil {
		if errors.Is(err, vfs.ErrNotExist) {
			return nil
		}
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, n := range names {
		f, err := fs.Open(dir + "/" + n)
		if err != nil {
			t.Fatal(err)
		}
		st, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		raw := make([]byte, st.Size)
		if _, err := f.ReadAt(raw, 0); err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		_ = f.Close()
		out[n] = raw
	}
	return out
}

func TestWal_encrypted_roundtrip_rotasi_tanpaCanary(t *testing.T) {
	fs := vfs.NewMem()
	kr := newTestKeyring(t, 11, 1)
	dbUUID := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	l, err := Open("data", fs, Options{
		Keyring:        kr,
		Rnd:            env.NewRand(12),
		DBUUID:         dbUUID,
		HLC:            42,
		MaxSegmentSize: 1, // rotasi tiap append
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		b := &Batch{Ops: []Op{OpPut(1, []byte("k"), []byte(walCanary))}}
		if err := l.AppendSync(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	segs := readAllFiles(t, fs, "wal")
	if len(segs) < 3 {
		t.Fatalf("harus ada >=3 segmen terotasi, dapat %d", len(segs))
	}
	for name, raw := range segs {
		if bytes.Contains(raw, []byte(walCanary)) {
			t.Fatalf("canary plaintext bocor di segmen %s", name)
		}
		if len(raw) < HeaderPad || string(raw[:4]) != "ICDB" {
			t.Fatalf("segmen %s tanpa header ICDB/padding: len=%d", name, len(raw))
		}
	}
	rec, err := OpenReaderWithOptions("data", fs, ReaderOptions{
		Keyring:           kr,
		DBUUID:            dbUUID,
		RequireEncryption: true,
		RejectTorn:        true,
	}).Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Batches) != 3 || rec.LastSeq != 3 || rec.TornBytes != 0 {
		t.Fatalf("recovery salah: batches=%d lastSeq=%d torn=%d", len(rec.Batches), rec.LastSeq, rec.TornBytes)
	}
	if string(rec.Batches[2].Ops[0].Value) != walCanary {
		t.Fatalf("nilai recovery salah: %q", rec.Batches[2].Ops[0].Value)
	}

	// Tanpa keyring pada mode required → IC7002.
	if _, err := OpenReaderWithOptions("data", fs, ReaderOptions{
		DBUUID: dbUUID, RequireEncryption: true,
	}).Recover(); !errs.Is(err, "IC7002") {
		t.Fatalf("tanpa keyring harus IC7002: %v", err)
	}
	// Keyring salah → IC7001 (unwrap DEK gagal).
	if _, err := OpenReaderWithOptions("data", fs, ReaderOptions{
		Keyring: newTestKeyring(t, 13, 2), DBUUID: dbUUID, RequireEncryption: true,
	}).Recover(); !errs.Is(err, "IC7001") {
		t.Fatalf("keyring salah harus IC7001: %v", err)
	}
	// DBUUID salah → IC7001.
	if _, err := OpenReaderWithOptions("data", fs, ReaderOptions{
		Keyring: kr, DBUUID: [16]byte{99}, RequireEncryption: true,
	}).Recover(); !errs.Is(err, "IC1001") && !errs.Is(err, "IC7001") {
		t.Fatalf("DBUUID salah harus IC1001/IC7001: %v", err)
	}
}

func TestWal_encrypted_tamperHeaderDanPayload(t *testing.T) {
	fs := vfs.NewMem()
	kr := newTestKeyring(t, 21, 3)
	l, err := Open("data", fs, Options{Keyring: kr, Rnd: env.NewRand(22)})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := l.AppendSync(&Batch{Ops: []Op{OpPut(1, []byte("k"), []byte(walCanary))}}); err != nil {
			t.Fatal(err)
		}
	}
	name := l.SegmentName()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	tamper := func(off int64) {
		t.Helper()
		f, err := fs.Open("wal/" + name)
		if err != nil {
			t.Fatal(err)
		}
		var b [1]byte
		if _, err := f.ReadAt(b[:], off); err != nil {
			t.Fatal(err)
		}
		b[0] ^= 0x01
		if _, err := f.WriteAt(b[:], off); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	restore := func(off int64) {
		tamper(off)
	}

	// Tamper header (field flags) → IC7001/IC1003.
	tamper(5)
	_, err = OpenReaderWithOptions("data", fs, ReaderOptions{Keyring: kr, RequireEncryption: true}).Recover()
	if err == nil || (!errs.Is(err, "IC7001") && !errs.Is(err, "IC1001")) {
		t.Fatalf("tamper header harus IC7001/IC1001: %v", err)
	}
	restore(5)

	// Tamper payload record tengah: CRC/decrypt gagal → IC7001.
	st, _ := fs.Stat("wal/" + name)
	// Header 4096 + record fisik pertama: cari byte canary tidak mungkin
	// (terenkripsi); cukup balik satu byte payload record pertama.
	off := int64(HeaderPad + HeaderSize + 4)
	tamper(off)
	_, err = OpenReaderWithOptions("data", fs, ReaderOptions{Keyring: kr, RequireEncryption: true}).Recover()
	// Record pertama mungkin dianggap torn bila disusul nol, tetapi ada
	// record kedua setelahnya sehingga harus error.
	if err == nil {
		t.Fatalf("tamper payload harus error (raw len=%d off=%d)", st.Size, off)
	}
	// Verifikasi read-only (RejectTorn) harus selalu gagal untuk tamper.
	if _, err := OpenReaderWithOptions("data", fs, ReaderOptions{
		Keyring: kr, RequireEncryption: true, RejectTorn: true,
	}).Recover(); err == nil {
		t.Fatal("RejectTorn harus menolak payload rusak")
	}
}

func TestWal_encrypted_tamperEkorRejectTorn(t *testing.T) {
	fs := vfs.NewMem()
	kr := newTestKeyring(t, 31, 4)
	l, err := Open("data", fs, Options{Keyring: kr, Rnd: env.NewRand(32)})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.AppendSync(&Batch{Ops: []Op{OpPut(1, []byte("k"), []byte(walCanary))}}); err != nil {
		t.Fatal(err)
	}
	name := l.SegmentName()
	_ = l.Close()
	f, _ := fs.Open("wal/" + name)
	st, _ := f.Stat()
	var b [1]byte
	off := st.Size - 1
	if _, err := f.ReadAt(b[:], off); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0x80
	if _, err := f.WriteAt(b[:], off); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	// Mode normal: ekor rusak dipotong (torn).
	rec, err := OpenReaderWithOptions("data", fs, ReaderOptions{Keyring: kr}).Recover()
	if err != nil {
		t.Fatalf("ekor rusak crash biasa harus sukses dipotong: %v", err)
	}
	if rec.TornBytes == 0 {
		t.Fatalf("harus melaporkan TornBytes: %+v", rec)
	}
	// Mode strict: error IC7001.
	if _, err := OpenReaderWithOptions("data", fs, ReaderOptions{
		Keyring: kr, RejectTorn: true,
	}).Recover(); !errs.Is(err, "IC7001") {
		t.Fatalf("strict tamper ekor harus IC7001: %v", err)
	}
}

func TestWal_plaintextLegacy_ditolakModeRequired(t *testing.T) {
	l, fs := newLog(t)
	if err := l.AppendSync(&Batch{Ops: []Op{OpPut(1, []byte("k"), []byte(walCanary))}}); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	segs := readAllFiles(t, fs, "wal")
	for name, raw := range segs {
		if !bytes.Contains(raw, []byte(walCanary)) {
			t.Fatalf("segmen plaintext lama %s must contain canary", name)
		}
	}
	// Tanpa RequireEncryption tetap bisa dibaca (legacy).
	rec, err := OpenReader("data", fs).Recover()
	if err != nil || len(rec.Batches) != 1 {
		t.Fatalf("legacy recover: rec=%+v err=%v", rec, err)
	}
	// Mode required menolak.
	kr := newTestKeyring(t, 41, 5)
	if _, err := OpenReaderWithOptions("data", fs, ReaderOptions{
		Keyring: kr, RequireEncryption: true,
	}).Recover(); !errs.Is(err, "IC7002") {
		t.Fatalf("plaintext pada mode required harus IC7002: %v", err)
	}
}
