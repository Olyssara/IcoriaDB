package spill

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

func rawFile(t *testing.T, fs vfs.FS, name string) []byte {
	t.Helper()
	f, err := fs.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, st.Size)
	if _, err := f.ReadAt(b, 0); err != nil {
		t.Fatal(err)
	}
	return b
}

func writeRaw(t *testing.T, fs vfs.FS, name string, b []byte) {
	t.Helper()
	f, err := fs.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(b, 0); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
}

func TestSpill_roundtrip_canaryTidakBocor(t *testing.T) {
	fs := vfs.NewMem()
	m, err := NewManager(fs, env.NewRand(1))
	if err != nil {
		t.Fatal(err)
	}
	w, err := m.Create("tmp/sort.spill")
	if err != nil {
		t.Fatal(err)
	}
	const canary = "SPILL-CANARY-9f3a7c"
	big := append([]byte(canary), bytes.Repeat([]byte("z"), 70_000)...)
	if err := w.Append([]byte(canary)); err != nil {
		t.Fatal(err)
	}
	if err := w.Append(big); err != nil {
		t.Fatal(err)
	}
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	raw := rawFile(t, fs, "tmp/sort.spill")
	if raw[0] != 'I' || raw[4] != FileTypeSpill || raw[5]&1 == 0 {
		t.Fatalf("header spill salah: % x", raw[:8])
	}
	if bytes.Contains(raw, []byte(canary)) {
		t.Fatal("plaintext canary bocor di file spill")
	}
	r, err := m.OpenReader("tmp/sort.spill")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	got, err := r.Next()
	if err != nil || string(got) != canary {
		t.Fatalf("record1=%q err=%v", got, err)
	}
	got, err = r.Next()
	if err != nil || !bytes.Equal(got, big) {
		t.Fatalf("record2 len=%d err=%v", len(got), err)
	}
	if _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("akhir harus EOF, dapat %v", err)
	}
	m.Close()
	if _, err := m.OpenReader("tmp/sort.spill"); !errs.Is(err, "IC7002") {
		t.Fatalf("manager tertutup harus IC7002: %v", err)
	}
}

func TestSpill_dekSesiBerbeda_ditolak(t *testing.T) {
	fs := vfs.NewMem()
	m1, err := NewManager(fs, env.NewRand(10))
	if err != nil {
		t.Fatal(err)
	}
	w, err := m1.Create("tmp/a.spill")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Append([]byte("rahasia")); err != nil {
		t.Fatal(err)
	}
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	defer m1.Close()

	m2, err := NewManager(fs, env.NewRand(11))
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	r, err := m2.OpenReader("tmp/a.spill")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if _, err := r.Next(); !errs.Is(err, "IC7001") {
		t.Fatalf("DEK sesi salah harus IC7001: %v", err)
	}
}

func TestSpill_tamperHeaderDanPayload_ditolak(t *testing.T) {
	fs := vfs.NewMem()
	m, err := NewManager(fs, env.NewRand(20))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	w, err := m.Create("tmp/a.spill")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Append([]byte("payload-rahasia")); err != nil {
		t.Fatal(err)
	}
	if err := w.Append([]byte("record-kedua-penjaga-ekor")); err != nil {
		t.Fatal(err)
	}
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	orig := rawFile(t, fs, "tmp/a.spill")

	// Tamper header CRC.
	bad := append([]byte(nil), orig...)
	bad[20] ^= 1
	writeRaw(t, fs, "tmp/bad-hdr.spill", bad)
	if _, err := m.OpenReader("tmp/bad-hdr.spill"); !errs.Is(err, "IC7001") {
		t.Fatalf("header tamper harus IC7001: %v", err)
	}

	// Tamper payload record.
	bad = append([]byte(nil), orig...)
	bad[HeaderPad+10] ^= 0x80
	writeRaw(t, fs, "tmp/bad-body.spill", bad)
	r, err := m.OpenReader("tmp/bad-body.spill")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if _, err := r.Next(); !errs.Is(err, "IC7001") {
		t.Fatalf("payload tamper harus IC7001: %v", err)
	}
}
