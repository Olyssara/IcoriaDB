package manifest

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

const manifestCanary = "ICORIA-CANARY-MANIFEST-4d2e8f1a"

func manifestTestKeyring(t *testing.T, seed uint64, masterSeed byte) *crypto.Keyring {
	t.Helper()
	master := make([]byte, 32)
	for i := range master {
		master[i] = masterSeed + byte(i)
	}
	kr, err := crypto.NewKeyring(master, 1, env.NewRand(seed))
	if err != nil {
		t.Fatal(err)
	}
	return kr
}

func encryptedOpts(t *testing.T, seed uint64) Options {
	o := testOpts()
	o.Keyring = manifestTestKeyring(t, seed, 9)
	o.Rnd = env.NewRand(seed + 1)
	return o
}

func readManifestFiles(t *testing.T, fs vfs.FS) map[string][]byte {
	t.Helper()
	names, err := fs.List("")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, n := range names {
		if len(n) < 9 || n[:9] != "MANIFEST-" {
			continue
		}
		f, err := fs.Open(n)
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

func TestManifest_encrypted_roundtrip_rotasi_tanpaCanary(t *testing.T) {
	fs := vfs.NewMem()
	opts := encryptedOpts(t, 51)
	opts.CheckpointSize = 1 // rotasi tiap append
	l, _, err := Open(fs, opts)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		e := &Edit{
			LastSeq:     uint64(i),
			NextFileNum: uint64(i + 1),
			NewFiles:    []FileMeta{metaFile(0, uint64(i), "a", "z")},
			CompactPtrs: []CompactPointer{{Level: 0, Key: []byte(manifestCanary)}},
		}
		if err := l.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	_ = l.Close()

	files := readManifestFiles(t, fs)
	if len(files) != 1 {
		t.Fatalf("manifest lama harus terhapus, sisa %d", len(files))
	}
	for name, raw := range files {
		if bytes.Contains(raw, []byte(manifestCanary)) {
			t.Fatalf("canary plaintext bocor di %s", name)
		}
		if len(raw) < headerPad || string(raw[:4]) != "ICDB" {
			t.Fatalf("manifest %s tanpa header/padding: len=%d", name, len(raw))
		}
	}

	// Reopen terenkripsi: versi utuh.
	opts2 := encryptedOpts(t, 51)
	opts2.CheckpointSize = 1
	// Rnd boleh baru; DEK lama dibuka lewat keyring.
	l2, v, err := Open(fs, opts2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l2.Close() }()
	if v.LastSeq != 3 || v.NextFileNum != 4 || len(v.Files[0]) != 3 {
		t.Fatalf("versi pasca reopen salah: %+v", v)
	}

	// Tanpa keyring -> IC7002.
	if _, _, err := Open(fs, testOpts()); !errs.Is(err, "IC7002") {
		t.Fatalf("manifest terenkripsi tanpa keyring harus IC7002: %v", err)
	}
	// Keyring salah → IC7001.
	wrong := testOpts()
	wrong.Keyring = manifestTestKeyring(t, 52, 10)
	wrong.Rnd = env.NewRand(53)
	if _, _, err := Open(fs, wrong); !errs.Is(err, "IC7001") {
		t.Fatalf("keyring salah harus IC7001: %v", err)
	}
	// Verify read-only dengan keyring benar lulus dan melaporkan terenkripsi.
	vinfo, err := Verify(fs, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !vinfo.Encrypted || vinfo.Name == "" || vinfo.Version.LastSeq != 3 {
		t.Fatalf("Verify info salah: %+v", vinfo)
	}
}

func TestManifest_encrypted_tamper(t *testing.T) {
	fs := vfs.NewMem()
	opts := encryptedOpts(t, 61)
	l, _, err := Open(fs, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(&Edit{LastSeq: 1, NewFiles: []FileMeta{metaFile(0, 1, "a", "b")}}); err != nil {
		t.Fatal(err)
	}
	name := l.Name()
	_ = l.Close()

	tamperAt := func(off int64) {
		t.Helper()
		f, err := fs.Open(name)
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

	// Tamper padding header → IC7001.
	tamperAt(headerPad - 1)
	if _, _, err := Open(fs, opts); !errs.Is(err, "IC7001") {
		t.Fatalf("tamper padding harus IC7001: %v", err)
	}
	tamperAt(headerPad - 1)

	// Tamper payload → Verify strict gagal.
	tamperAt(headerPad + 8)
	if _, err := Verify(fs, opts); err == nil {
		t.Fatal("Verify harus gagal untuk payload manifest rusak")
	}
}

func TestManifest_plaintextLegacy_ditolakTanpaAllowPlaintext(t *testing.T) {
	fs := vfs.NewMem()
	l, _, err := Open(fs, testOpts())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(&Edit{LastSeq: 7, NewFiles: []FileMeta{metaFile(0, 1, "a", "b")}}); err != nil {
		t.Fatal(err)
	}
	name := l.Name()
	_ = l.Close()
	raw := readManifestFiles(t, fs)[name]
	if !bytes.Contains(raw, []byte("a")) {
		t.Fatalf("manifest plaintext lama harus ada isinya")
	}
	// Keyring tanpa AllowPlaintext menolak manifest plaintext.
	opts := encryptedOpts(t, 71)
	if _, _, err := Open(fs, opts); !errs.Is(err, "IC7002") {
		t.Fatalf("manifest plaintext tanpa AllowPlaintext harus IC7002: %v", err)
	}
	// Dengan AllowPlaintext: dibaca lalu dirotasi ke manifest terenkripsi.
	opts.AllowPlaintext = true
	l2, v, err := Open(fs, opts)
	if err != nil {
		t.Fatal(err)
	}
	if v.LastSeq != 7 || len(v.Files[0]) != 1 {
		t.Fatalf("versi migrasi salah: %+v", v)
	}
	_ = l2.Close()
	files := readManifestFiles(t, fs)
	for name, raw := range files {
		if string(raw[:4]) != "ICDB" {
			t.Fatalf("manifest sisa %s masih plaintext", name)
		}
	}
}
