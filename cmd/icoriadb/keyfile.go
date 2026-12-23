package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// zeroBytes menghapus material kunci dari memori (best effort).
func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func canonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Join(dir, filepath.Base(abs))
	}
	return abs
}

func pathWithin(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// ensureKeyOutsideDataDir menolak master key yang berada di dalam data dir.
func ensureKeyOutsideDataDir(keyPath, dataDir string) error {
	if dataDir == "" {
		return nil
	}
	key := canonicalPath(keyPath)
	data := canonicalPath(dataDir)
	if pathWithin(key, data) {
		return errs.New("IC7002", "master key tidak boleh disimpan di dalam direktori data", nil)
	}
	return nil
}

// loadMasterKey membaca file master key 32 byte dengan izin ketat 0400,
// bukan symlink, dan berada di luar direktori data.
func loadMasterKey(keyPath, dataDir string) ([]byte, error) {
	if strings.TrimSpace(keyPath) == "" {
		return nil, errs.New("IC7002", "master key diperlukan (--key-file atau ICORIADB_MASTER_KEY_FILE)", nil)
	}
	if err := ensureKeyOutsideDataDir(keyPath, dataDir); err != nil {
		return nil, err
	}
	info, err := os.Lstat(keyPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errs.New("IC7002", "file master key tidak ditemukan: "+keyPath, nil)
		}
		return nil, errs.Wrap(err, "IC7002", "stat file master key")
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errs.New("IC7002", "file master key tidak boleh berupa symlink", nil)
	}
	if !info.Mode().IsRegular() {
		return nil, errs.New("IC7002", "master key harus berupa file regular", nil)
	}
	if perm := info.Mode().Perm(); perm != 0o400 {
		return nil, errs.New("IC7002", fmt.Sprintf("izin file master key harus 0400 (didapat %04o)", perm), nil)
	}
	f, err := os.Open(keyPath) // #nosec G304 -- path master key dari operator, sudah divalidasi lokasi/izin/symlink.
	if err != nil {
		return nil, errs.Wrap(err, "IC7002", "buka file master key")
	}
	defer func() { _ = f.Close() }()
	if info.Size() != 32 {
		return nil, errs.New("IC7002", fmt.Sprintf("master key harus 32 byte (didapat %d)", info.Size()), nil)
	}
	key, err := io.ReadAll(io.LimitReader(f, 33))
	if err != nil {
		return nil, errs.Wrap(err, "IC7002", "baca file master key")
	}
	if len(key) != 32 {
		zeroBytes(key)
		return nil, errs.New("IC7002", fmt.Sprintf("master key harus 32 byte (didapat %d)", len(key)), nil)
	}
	return key, nil
}

func keyPathFlag(flagVal string) string {
	if strings.TrimSpace(flagVal) != "" {
		return flagVal
	}
	return os.Getenv("ICORIADB_MASTER_KEY_FILE")
}

func runKeys(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "init" {
		_, _ = fmt.Fprintln(stderr, "pemakaian: icoriadb keys init --out <file> [--data <dir>] [--force]")
		return 2
	}
	fs := newFlagSet("keys init", stderr)
	out := fs.String("out", "", "path file master key baru")
	dataDir := fs.String("data", "", "direktori data (opsional; memastikan kunci di luar data dir)")
	force := fs.Bool("force", false, "timpa file yang sudah ada")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if *out == "" {
		_, _ = fmt.Fprintln(stderr, "keys init: --out wajib diisi")
		return 2
	}
	if err := ensureKeyOutsideDataDir(*out, *dataDir); err != nil {
		_, _ = fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	if fi, err := os.Lstat(*out); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			_, _ = fmt.Fprintln(stderr, "error:", errs.New("IC7002", "tujuan master key tidak boleh berupa symlink", nil))
			return 1
		}
		if !*force {
			_, _ = fmt.Fprintln(stderr, "error:", errs.New("IC7002", "file master key sudah ada (pakai --force untuk menimpa): "+*out, nil))
			return 1
		}
	} else if !os.IsNotExist(err) {
		_, _ = fmt.Fprintln(stderr, "error:", errs.Wrap(err, "IC7002", "stat tujuan master key"))
		return 1
	}
	rnd, err := env.NewCryptoRand()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "error:", errs.Wrap(err, "IC7002", "sumber acak OS"))
		return 1
	}
	var key [32]byte
	defer zeroBytes(key[:])
	if err := rnd.SecureBytes(key[:]); err != nil {
		_, _ = fmt.Fprintln(stderr, "error:", errs.Wrap(err, "IC7002", "membuat master key"))
		return 1
	}
	// Tulis ke file sementara di direktori yang sama lalu rename atomik
	// agar file lama 0400 tidak perlu dibuka untuk ditimpa (non-root akan
	// ditolak EACCES) dan tidak ada master key setengah jadi.
	dir := filepath.Dir(*out)
	tmp, err := os.CreateTemp(dir, ".icoriadb-key-*")
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "error:", errs.Wrap(err, "IC7002", "buat file master key sementara"))
		return 1
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o400); err != nil {
		cleanup()
		_, _ = fmt.Fprintln(stderr, "error:", errs.Wrap(err, "IC7002", "atur izin master key"))
		return 1
	}
	if _, err := tmp.Write(key[:]); err != nil {
		cleanup()
		_, _ = fmt.Fprintln(stderr, "error:", errs.Wrap(err, "IC7002", "tulis master key"))
		return 1
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		_, _ = fmt.Fprintln(stderr, "error:", errs.Wrap(err, "IC7002", "fsync master key"))
		return 1
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		_, _ = fmt.Fprintln(stderr, "error:", errs.Wrap(err, "IC7002", "tutup master key"))
		return 1
	}
	if err := os.Rename(tmpName, *out); err != nil {
		_ = os.Remove(tmpName)
		_, _ = fmt.Fprintln(stderr, "error:", errs.Wrap(err, "IC7002", "pasang master key"))
		return 1
	}
	if d, derr := os.Open(dir); derr == nil { // #nosec G304 -- dir dari filepath.Dir path master key yang sudah divalidasi.
		_ = d.Sync()
		_ = d.Close()
	}
	_, _ = fmt.Fprintln(stdout, "master key dibuat:", *out)
	return 0
}
