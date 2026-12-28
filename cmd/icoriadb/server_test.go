package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/auth"
	"github.com/Olyssara/IcoriaDB/internal/env"
	sql "github.com/Olyssara/IcoriaDB/internal/sql"
)

type bootstrapStore struct{ values map[string][]byte }

func (s *bootstrapStore) Get(key []byte) ([]byte, bool, error) {
	v, ok := s.values[string(key)]
	return append([]byte(nil), v...), ok, nil
}

func (s *bootstrapStore) Apply(ctx context.Context, puts []sql.KeyValue, deletes [][]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, key := range deletes {
		delete(s.values, string(key))
	}
	for _, pair := range puts {
		s.values[string(pair.Key)] = append([]byte(nil), pair.Value...)
	}
	return nil
}

func TestBootstrapSCRAM_persistedVerifierReloaded(t *testing.T) {
	passwordPath := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(passwordPath, []byte("secret-test-password\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	store := &bootstrapStore{values: make(map[string][]byte)}
	first, err := bootstrapSCRAM(store, "operator", passwordPath, env.NewRand(21))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bootstrapSCRAM(store, "operator", "", env.NewRand(22)); err != nil {
		t.Fatalf("existing verifier harus melewati file bootstrap: %v", err)
	}
	reloaded, err := decodeSCRAMCredentials(store.values[string(scramCredentialKey("operator"))])
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, reloaded) {
		t.Fatal("verifier tersimpan berbeda setelah decode")
	}
	if _, err := auth.NewDefaultCredentials("secret-test-password", env.NewRand(23)); err != nil {
		t.Fatal(err)
	}
}

func TestBootstrapSCRAM_rejectsUnsafePasswordFile(t *testing.T) {
	dir := t.TempDir()
	passwordPath := filepath.Join(dir, "password")
	if err := os.WriteFile(passwordPath, []byte("secret-test-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := &bootstrapStore{values: make(map[string][]byte)}
	if _, err := bootstrapSCRAM(store, "operator", passwordPath, env.NewRand(24)); err == nil {
		t.Fatal("izin lebih longgar dari 0400 harus ditolak")
	}
	linkPath := filepath.Join(dir, "password-link")
	if err := os.Symlink(passwordPath, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := bootstrapSCRAM(store, "operator", linkPath, env.NewRand(25)); err == nil {
		t.Fatal("symlink password harus ditolak")
	}
}

func TestEnsureServerCertificate_firstRunRestrictsPrivateKey(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configDir)
	certPath, keyPath, err := ensureServerCertificate("", "", "127.0.0.1:5432", env.NewRand(26))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o400 {
		t.Fatalf("izin private key = %04o; ingin 0400", info.Mode().Perm())
	}
	if err := validateTLSCertFile(certPath); err != nil {
		t.Fatal(err)
	}
	if err := validateTLSKeyFile(keyPath); err != nil {
		t.Fatal(err)
	}
}

func TestReadBootstrapPassword_symlink_ditolak(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "password")
	if err := os.WriteFile(target, []byte("rahasia-uji\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink tidak tersedia: %v", err)
	}
	if _, err := readBootstrapPassword(link); err == nil {
		t.Fatal("symlink harus ditolak")
	}
	if got, err := readBootstrapPassword(target); err != nil || string(got) != "rahasia-uji" {
		t.Fatalf("file regular = %q, %v", got, err)
	}
}
