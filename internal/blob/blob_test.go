package blob

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

func readTestFile(t *testing.T, fs vfs.FS, name string) []byte {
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
	buf := make([]byte, st.Size)
	if _, err := f.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	return buf
}

func writeTestFile(t *testing.T, fs vfs.FS, name string, data []byte) {
	t.Helper()
	f, err := fs.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(data, 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func testKeyring(t *testing.T) (*crypto.Keyring, env.Rand) {
	t.Helper()
	rnd := env.NewRand(77)
	kr, err := crypto.NewKeyring(bytes.Repeat([]byte{0x5a}, 32), 1, rnd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(kr.Zeroize)
	return kr, rnd
}

func TestBlob_writerReaderRoundtrip(t *testing.T) {
	fs := vfs.NewMem()
	w, err := OpenWriter(fs, "blob/000001.blob", Options{FileID: 1, HLC: 9})
	if err != nil {
		t.Fatal(err)
	}
	vals := [][]byte{bytes.Repeat([]byte("a"), 5000), []byte("kedua"), bytes.Repeat([]byte("c"), 9000)}
	ptrs := make([]Ptr, len(vals))
	for i, v := range vals {
		ptrs[i], err = w.Append([]byte(fmt.Sprintf("key-%d", i)), v)
		if err != nil {
			t.Fatal(err)
		}
		if ptrs[i].FileID != 1 || ptrs[i].Offset == 0 || ptrs[i].Length == 0 {
			t.Fatalf("pointer tidak valid: %+v", ptrs[i])
		}
	}
	size, err := w.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if size == 0 {
		t.Fatal("ukuran blob nol")
	}
	r, err := OpenReader(fs, "blob/000001.blob", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if r.Size() != size || r.FileID() != 1 {
		t.Fatalf("metadata reader = id %d size %d", r.FileID(), r.Size())
	}
	for i, p := range ptrs {
		got, err := r.ReadValue(p, []byte(fmt.Sprintf("key-%d", i)))
		if err != nil {
			t.Fatalf("ReadValue %d: %v", i, err)
		}
		if !bytes.Equal(got, vals[i]) {
			t.Fatalf("nilai %d tidak sama", i)
		}
		if _, err := r.ReadValue(p, []byte("salah")); !errs.Is(err, "IC1001") {
			t.Fatalf("key salah harus IC1001, dapat %v", err)
		}
	}
	// Record pertama tetap terbaca setelah record berikutnya ditulis.
	if got, err := r.ReadValue(ptrs[0], []byte("key-0")); err != nil || !bytes.Equal(got, vals[0]) {
		t.Fatalf("record pertama berubah: len=%d err=%v", len(got), err)
	}
}

func TestBlob_encryptedRoundtripAndTamper(t *testing.T) {
	fs := vfs.NewMem()
	kr, rnd := testKeyring(t)
	w, err := OpenWriter(fs, "blob/000002.blob", Options{FileID: 2, DBUUID: [16]byte{1}, Rnd: rnd, Keyring: kr})
	if err != nil {
		t.Fatal(err)
	}
	val := bytes.Repeat([]byte("rahasia-blob-"), 300)
	p, err := w.Append([]byte("k"), val)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	raw := readTestFile(t, fs, "blob/000002.blob")
	if err != nil {
		t.Fatal(err)
	}
	// Plaintext canary tidak boleh muncul mentah di file terenkripsi.
	if bytes.Contains(raw, []byte("rahasia-blob-rahasia")) || bytes.Contains(raw, val) {
		t.Fatal("nilai plaintext bocor di file blob terenkripsi")
	}
	if _, err := OpenReader(fs, "blob/000002.blob", nil); !errs.Is(err, "IC7002") {
		t.Fatalf("tanpa keyring harus IC7002, dapat %v", err)
	}
	r, err := OpenReader(fs, "blob/000002.blob", kr)
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.ReadValue(p, []byte("k"))
	if err != nil || !bytes.Equal(got, val) {
		t.Fatalf("ReadValue encrypted: len=%d err=%v", len(got), err)
	}
	_ = r.Close()
	// Ubah 1 bit di ciphertext; CRC atau AEAD harus menolak.
	corrupt := append([]byte(nil), raw...)
	idx := int(p.Offset) + int(p.Length) - 20
	corrupt[idx] ^= 1
	writeTestFile(t, fs, "blob/000002.blob", corrupt)
	r2, err := OpenReader(fs, "blob/000002.blob", kr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r2.Close() }()
	if _, err := r2.ReadValue(p, []byte("k")); !errs.Is(err, "IC1001") && !errs.Is(err, "IC7001") {
		t.Fatalf("tamper harus IC1001/IC7001, dapat %v", err)
	}
}

func TestBlob_headerTamperRejected(t *testing.T) {
	fs := vfs.NewMem()
	w, err := OpenWriter(fs, "blob/000003.blob", Options{FileID: 3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append([]byte("a"), []byte("nilai")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	raw := readTestFile(t, fs, "blob/000003.blob")
	if err != nil {
		t.Fatal(err)
	}
	raw[4] = 9 // file_type salah
	writeTestFile(t, fs, "blob/000003.blob", raw)
	if _, err := OpenReader(fs, "blob/000003.blob", nil); !errs.Is(err, "IC1001") {
		t.Fatalf("file_type salah harus IC1001, dapat %v", err)
	}
}

func TestBlob_recordCorruptionRejected(t *testing.T) {
	fs := vfs.NewMem()
	w, err := OpenWriter(fs, "blob/000004.blob", Options{FileID: 4})
	if err != nil {
		t.Fatal(err)
	}
	p, err := w.Append([]byte("k"), []byte("value-123"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	raw := readTestFile(t, fs, "blob/000004.blob")
	if err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), raw...)
	bad[p.Offset+p.Length-1] ^= 0x80
	writeTestFile(t, fs, "blob/000004.blob", bad)
	r, err := OpenReader(fs, "blob/000004.blob", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if _, err := r.ReadValue(p, []byte("k")); !errs.Is(err, "IC1001") {
		t.Fatalf("CRC rusak harus IC1001, dapat %v", err)
	}
	// Pointer di luar file/terpotong harus ditolak tanpa panic.
	for _, bp := range []Ptr{
		{FileID: 4, Offset: p.Offset, Length: 2},
		{FileID: 4, Offset: r.Size(), Length: 10},
		{FileID: 5, Offset: p.Offset, Length: p.Length},
		{FileID: 4, Offset: 1, Length: p.Length},
	} {
		if _, err := r.ReadValue(bp, []byte("k")); !errs.Is(err, "IC1001") {
			t.Fatalf("pointer rusak %+v harus IC1001, dapat %v", bp, err)
		}
	}
}

func TestBlob_pointerEncodeDecode(t *testing.T) {
	orig := Ptr{FileID: 42, Offset: 4096, Length: 9000}
	enc := orig.Encode()
	got, err := DecodePtr(enc)
	if err != nil || got != orig {
		t.Fatalf("DecodePtr = %+v, %v", got, err)
	}
	for _, bad := range [][]byte{
		nil,
		{0, 1, 1},
		{1, 0, 1},
		{1, 1, 0},
		{0x80},
		{1, 1, 1, 1},
		{1, 1, 0xff, 0xff, 0xff, 0xff, 0x0f},
	} {
		if _, err := DecodePtr(bad); !errs.Is(err, "IC1001") {
			t.Fatalf("DecodePtr(%v) harus IC1001, dapat %v", bad, err)
		}
	}
}

func TestBlob_writerFailureCleansUp(t *testing.T) {
	fs := vfs.NewMem()
	w, err := OpenWriter(fs, "blob/000005.blob", Options{FileID: 5})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	w.Abort()
	if names, err := fs.List("blob"); err != nil || len(names) != 0 {
		t.Fatalf("Abort meninggalkan file: %v (err=%v)", names, err)
	}
}

func FuzzBlob_decodePtr(f *testing.F) {
	f.Add((Ptr{FileID: 1, Offset: 64, Length: 10}).Encode())
	f.Add([]byte{})
	f.Add([]byte{0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, raw []byte) {
		p, err := DecodePtr(raw)
		if err != nil {
			return
		}
		if p.FileID == 0 || p.Offset == 0 || p.Length == 0 {
			t.Fatal("DecodePtr menerima field nol")
		}
	})
}

func FuzzBlob_decodeRecord(f *testing.F) {
	// seed record valid
	var body []byte
	body = binary.AppendUvarint(body, 1)
	body = binary.AppendUvarint(body, 3)
	body = append(body, 'k', 'v', 'a', 'l')
	rec := make([]byte, 4+len(body))
	binary.LittleEndian.PutUint32(rec[:4], 0) // CRC sengaja; fuzz mengeksplorasi decoder
	f.Add(rec)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, raw []byte) {
		r := &Reader{}
		_, _, _ = r.decodeRecord(raw, HeaderSize)
	})
}
