package main

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/kv"
)

const cliCanary = "ICORIA-CANARY-CLI-7f3a9c2e"

func runCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	code = run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func writePlaintextDB(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := kv.Open(dir, &kv.Options{
		InsecureNoEncryption: true,
		SyncAlways:           true,
		MemTableSize:         1,
		MaxFlushBytes:        1 << 20,
		BlobThresholdBytes:   64,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("biasa"), []byte("nilai-rahasia-biasa")); err != nil {
		t.Fatal(err)
	}
	big := append([]byte(cliCanary+"-"), bytes.Repeat([]byte("z"), 300)...)
	if err := db.Put([]byte("besar"), big); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("kunci-plaintext"), []byte(cliCanary)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func scanFor(t *testing.T, root string, needles ...[]byte) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		raw, err := os.ReadFile(path) // #nosec G122,G304 -- path hasil WalkDir dalam t.TempDir().
		if err != nil {
			return err
		}
		for _, needle := range needles {
			if bytes.Contains(raw, needle) {
				t.Fatalf("plaintext canary %q bocor di file %s", needle, path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCLI_keysInit_danValidasiMasterKey(t *testing.T) {
	base := t.TempDir()
	keyPath := filepath.Join(base, "keys", "master.key")
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runCLI(t, "keys", "init", "--out", keyPath, "--data", filepath.Join(base, "data"))
	if code != 0 {
		t.Fatalf("keys init gagal: code=%d out=%q err=%q", code, out, errOut)
	}
	st, err := os.Lstat(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o400 {
		t.Fatalf("izin key = %04o, ingin 0400", st.Mode().Perm())
	}
	if st.Size() != 32 {
		t.Fatalf("ukuran key = %d, ingin 32", st.Size())
	}
	if code, _, _ := runCLI(t, "keys", "init", "--out", keyPath); code == 0 {
		t.Fatal("keys init tanpa --force harus menolak menimpa")
	}
	if code, out, _ := runCLI(t, "keys", "init", "--out", keyPath, "--force"); code != 0 {
		t.Fatalf("keys init --force gagal: %s", out)
	}
	// Key di dalam data dir ditolak.
	dataDir := filepath.Join(base, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(dataDir, "master.key")
	code, _, errOut = runCLI(t, "keys", "init", "--out", inside, "--data", dataDir)
	if code == 0 || !strings.Contains(errOut, "direktori data") {
		t.Fatalf("key di dalam data dir harus ditolak: code=%d err=%q", code, errOut)
	}
	// Izin longgar ditolak.
	if err := os.Chmod(keyPath, 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut = runCLI(t, "encrypt", "--data", dataDir, "--key-file", keyPath)
	if code == 0 || !strings.Contains(errOut, "0400") {
		t.Fatalf("izin 0600 harus ditolak: code=%d err=%q", code, errOut)
	}
}

func TestCLI_encryptStatusCheck_danCanaryScan(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	keyPath := filepath.Join(base, "keys", "master.key")
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runCLI(t, "keys", "init", "--out", keyPath); code != 0 {
		t.Fatalf("keys init: %q", errOut)
	}
	writePlaintextDB(t, dataDir)
	if err := filepath.WalkDir(dataDir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			raw, _ := os.ReadFile(path) // #nosec G122,G304 -- path hasil WalkDir dalam t.TempDir().
			if bytes.Contains(raw, []byte(cliCanary)) {
				return nil
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Status awal: plaintext terdeteksi.
	code, out, errOut := runCLI(t, "encryption", "status", "--data", dataDir, "--json")
	if code != 0 {
		t.Fatalf("status awal gagal: %q", errOut)
	}
	var before struct {
		AllEncrypted bool     `json:"all_encrypted"`
		Plaintext    []string `json:"plaintext"`
		SSTTotal     int      `json:"sst_total"`
		BlobTotal    int      `json:"blob_total"`
		WALTotal     int      `json:"wal_total"`
	}
	if err := json.Unmarshal([]byte(out), &before); err != nil {
		t.Fatalf("JSON status: %v\n%s", err, out)
	}
	if before.AllEncrypted || len(before.Plaintext) == 0 {
		t.Fatalf("status awal harus mendeteksi plaintext: %+v", before)
	}
	if before.SSTTotal == 0 || before.BlobTotal == 0 || before.WALTotal == 0 {
		t.Fatalf("file data awal tidak lengkap: %+v", before)
	}

	// Migrasi.
	code, out, errOut = runCLI(t, "encrypt", "--data", dataDir, "--key-file", keyPath, "--blob-threshold", "64")
	if code != 0 {
		t.Fatalf("encrypt gagal: code=%d out=%q err=%q", code, out, errOut)
	}
	scanFor(t, dataDir, []byte(cliCanary), []byte("nilai-rahasia-biasa"), []byte("kunci-plaintext"))

	// Status pasca-migrasi.
	code, out, errOut = runCLI(t, "encryption", "status", "--data", dataDir, "--json")
	if code != 0 {
		t.Fatalf("status pasca gagal: %q", errOut)
	}
	var after struct {
		AllEncrypted      bool `json:"all_encrypted"`
		ManifestEncrypted bool `json:"manifest_encrypted"`
		SSTTotal          int  `json:"sst_total"`
		SSTEncrypted      int  `json:"sst_encrypted"`
		BlobTotal         int  `json:"blob_total"`
		BlobEncrypted     int  `json:"blob_encrypted"`
		WALTotal          int  `json:"wal_total"`
		WALEncrypted      int  `json:"wal_encrypted"`
	}
	if err := json.Unmarshal([]byte(out), &after); err != nil {
		t.Fatalf("JSON status pasca: %v\n%s", err, out)
	}
	if !after.AllEncrypted || !after.ManifestEncrypted ||
		after.SSTTotal == 0 || after.SSTEncrypted != after.SSTTotal ||
		after.BlobTotal == 0 || after.BlobEncrypted != after.BlobTotal ||
		after.WALTotal == 0 || after.WALEncrypted != after.WALTotal {
		t.Fatalf("status pasca tidak semua terenkripsi: %+v\n%s", after, out)
	}

	// Check --verify-encryption lulus.
	code, out, errOut = runCLI(t, "check", "--data", dataDir, "--key-file", keyPath, "--verify-encryption")
	if code != 0 {
		t.Fatalf("check gagal: code=%d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "lulus") {
		t.Fatalf("output check tidak menyatakan lulus: %q", out)
	}

	// Data tetap terbaca setelah reopen mode wajib-enkripsi.
	db, err := kv.Open(dataDir, &kv.Options{MasterKey: mustReadKey(t, keyPath), SyncAlways: true})
	if err != nil {
		t.Fatalf("reopen terenkripsi: %v", err)
	}
	if v, err := db.Get([]byte("biasa")); err != nil || string(v) != "nilai-rahasia-biasa" {
		t.Fatalf("Get biasa: %q err=%v", v, err)
	}
	if v, err := db.Get([]byte("besar")); err != nil || !bytes.HasPrefix(v, []byte(cliCanary)) {
		t.Fatalf("Get besar: len=%d err=%v", len(v), err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	scanFor(t, dataDir, []byte(cliCanary))

	// Kunci salah ditolak.
	wrongKey := filepath.Join(base, "keys", "wrong.key")
	if code, _, errOut := runCLI(t, "keys", "init", "--out", wrongKey); code != 0 {
		t.Fatalf("keys init salah: %q", errOut)
	}
	if code, _, errOut := runCLI(t, "check", "--data", dataDir, "--key-file", wrongKey, "--verify-encryption"); code == 0 {
		t.Fatalf("check dengan kunci salah harus gagal: %q", errOut)
	}

	// Tamper file SST → check harus mendeteksi.
	sstDir := filepath.Join(dataDir, "sst")
	ents, err := os.ReadDir(sstDir)
	if err != nil || len(ents) == 0 {
		t.Fatalf("tidak ada SST: %v", err)
	}
	target := filepath.Join(sstDir, ents[0].Name())
	raw, err := os.ReadFile(target) // #nosec G304 -- path dari os.ReadDir dalam t.TempDir().
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)/2] ^= 0x01
	if err := os.WriteFile(target, raw, 0o600); err != nil { // #nosec G703 -- target berasal dari os.ReadDir dalam t.TempDir().
		t.Fatal(err)
	}
	code, _, errOut = runCLI(t, "check", "--data", dataDir, "--key-file", keyPath, "--verify-encryption")
	if code == 0 {
		t.Fatal("check harus gagal untuk SST yang dimodifikasi")
	}
	if !strings.Contains(errOut, "IC1001") && !strings.Contains(errOut, "IC7001") {
		t.Fatalf("error tamper tidak terduga: %q", errOut)
	}
}

func TestCLI_startPolicy(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	keyPath := filepath.Join(base, "keys", "master.key")
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runCLI(t, "keys", "init", "--out", keyPath); code != 0 {
		t.Fatalf("keys init: %q", errOut)
	}
	cases := []struct {
		name string
		args []string
		code int
		want string
	}{
		{"high-insecure", []string{"start", "--data", dataDir, "--profile", "high", "--insecure-no-encryption"}, 1, "IC7002"},
		{"non-loopback", []string{"start", "--data", dataDir, "--listen", "0.0.0.0:5432", "--insecure-no-encryption"}, 1, "IC7002"},
		{"listen-semua", []string{"start", "--data", dataDir, "--listen", ":5432", "--insecure-no-encryption"}, 1, "IC7002"},
		{"mysql-non-loopback", []string{"start", "--data", dataDir, "--mysql-listen", ":3306", "--insecure-no-encryption"}, 1, "IC7002"},
		{"loopback-warning", []string{"start", "--data", dataDir, "--listen", "127.0.0.1:5432", "--insecure-no-encryption"}, 1, "PERINGATAN"},
		{"required-tanpa-key", []string{"start", "--data", dataDir}, 1, "IC7002"},
		{"required-dengan-key", []string{"start", "--data", dataDir, "--key-file", keyPath}, 1, "password-file"},
		{"insecure-dengan-key", []string{"start", "--data", dataDir, "--key-file", keyPath, "--insecure-no-encryption"}, 1, "IC2004"},
		{"batas-transaksi-negatif", []string{"start", "--data", dataDir, "--insecure-no-encryption", "--txn-max-writes=-1"}, 1, "IC2004"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string(nil), tc.args...)
			for i := 0; i+1 < len(args); i++ {
				if args[i] == "--data" {
					args[i+1] = filepath.Join(base, tc.name)
				}
			}
			if tc.name == "required-dengan-key" {
				if err := os.MkdirAll(filepath.Join(base, tc.name), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			code, out, errOut := runCLI(t, args...)
			if code != tc.code {
				t.Fatalf("code=%d ingin %d (out=%q err=%q)", code, tc.code, out, errOut)
			}
			combined := out + errOut
			if !strings.Contains(combined, tc.want) {
				t.Fatalf("output tidak mengandung %q: %q", tc.want, combined)
			}
		})
	}
}

func mustReadKey(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path) // #nosec G122,G304 -- path hasil WalkDir dalam t.TempDir().
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Pastikan error internal tetap dikenali sebagai IC7002 pada jalur CLI.
func TestCLI_errorCodeMasterKey(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runCLI(t, "encrypt", "--data", dataDir, "--key-file", filepath.Join(base, "missing.key"))
	if code == 0 || !strings.Contains(errOut, "IC7002") {
		t.Fatalf("key hilang harus IC7002: code=%d err=%q", code, errOut)
	}
	if !errs.Is(errs.New("IC7002", "x", nil), "IC7002") {
		t.Fatal("errs.Is tidak bekerja")
	}
}
