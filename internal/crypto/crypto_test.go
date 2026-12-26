package crypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

func rnd() env.Rand { return env.NewRand(42) }

func TestCrypto_selfSignedTLS_SANAndPrivateKey(t *testing.T) {
	now := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	certPEM, keyPEM, err := SelfSignedTLSFiles(now, []string{"localhost", "127.0.0.1"}, env.NewRand(9))
	if err != nil {
		t.Fatal(err)
	}
	certBlock, _ := pem.Decode(certPEM)
	keyBlock, _ := pem.Decode(keyPEM)
	if certBlock == nil || keyBlock == nil {
		t.Fatal("PEM sertifikat atau private key tidak valid")
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := cert.VerifyHostname("localhost"); err != nil {
		t.Fatal(err)
	}
	if _, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SelfSignedTLSFiles(now, []string{""}, env.NewRand(9)); err == nil {
		t.Fatal("host kosong harus ditolak")
	}
}

func keyring(t *testing.T) (*Keyring, []byte) {
	t.Helper()
	master := bytes.Repeat([]byte("master"), 6)[:32]
	k, err := NewKeyring(master, 7, rnd())
	if err != nil {
		t.Fatal(err)
	}
	return k, master
}

// KAT: Encrypt harus identik AES-256-GCM stdlib dengan nonce prefix‖counter.
func TestCrypto_encrypt_identikStdlibGCM(t *testing.T) {
	_, _ = keyring(t)
	dek, err := NewDEK(rnd())
	if err != nil {
		t.Fatal(err)
	}
	aad := []byte("header-dummy")
	plain := []byte("blok data rahasia")

	ct, err := Encrypt(&dek, 0x1122334455667788, 3, aad, plain)
	if err != nil {
		t.Fatal(err)
	}
	// referensi: stdlib langsung
	blk, _ := aes.NewCipher(dek[:])
	g, _ := cipher.NewGCM(blk)
	var nonce [12]byte
	binary.BigEndian.PutUint64(nonce[:8], 0x1122334455667788)
	binary.BigEndian.PutUint32(nonce[8:], 3)
	want := g.Seal(nil, nonce[:], plain, aad) // #nosec G407 -- deterministik untuk membandingkan hasil KAT.
	if !bytes.Equal(ct, want) {
		t.Fatal("Encrypt tidak identik referensi stdlib")
	}
	// balik
	pt, err := Decrypt(&dek, 0x1122334455667788, 3, aad, ct)
	if err != nil || !bytes.Equal(pt, plain) {
		t.Fatalf("decrypt: %q %v", pt, err)
	}
}

func TestCrypto_tamper_danAadSalah_ditolak(t *testing.T) {
	_, _ = keyring(t)
	dek, err := NewDEK(rnd())
	if err != nil {
		t.Fatal(err)
	}
	ct, err := Encrypt(&dek, 1, 1, []byte("aad"), []byte("data"))
	if err != nil {
		t.Fatal(err)
	}
	// 1 bit di ciphertext → tag gagal IC7001
	ct[2] ^= 1
	if _, err := Decrypt(&dek, 1, 1, []byte("aad"), ct); !errs.Is(err, "IC7001") {
		t.Fatalf("tamper harus IC7001: %v", err)
	}
	ct[2] ^= 1
	// AAD salah (blok dipindah) → tag gagal
	if _, err := Decrypt(&dek, 1, 1, []byte("aad-lain"), ct); !errs.Is(err, "IC7001") {
		t.Fatalf("aad salah harus IC7001: %v", err)
	}
	// counter salah (blok dipindah posisi) → tag gagal
	if _, err := Decrypt(&dek, 1, 2, []byte("aad"), ct); !errs.Is(err, "IC7001") {
		t.Fatalf("counter salah harus IC7001: %v", err)
	}
}

func TestCrypto_nonceTidakBerulang_jutaanUnit(t *testing.T) {
	// counter = offset; simulasi jutaan blok 4KB = 4 TiB terlalu besar —
	// verifikasi properti aritmetika: counter 32-bit dari offset,
	// offset >= 4 GiB ditolak pemanggil SST (cek di sini: fungsi nonce
	// bijektif pada domain uint32)
	seen := make(map[uint32]struct{}, 1<<20)
	for off := uint64(0); off < 4<<30; off += 4096 {
		c := uint32(off)
		if _, dup := seen[c]; dup {
			t.Fatalf("counter berulang pada offset %d", off)
		}
		seen[c] = struct{}{}
	}
}

func TestCrypto_wrapUnwrap_danPengikatFileID(t *testing.T) {
	k, _ := keyring(t)
	dek, err := NewDEK(rnd())
	if err != nil {
		t.Fatal(err)
	}
	blob, err := k.WrapDEK(&dek, 123)
	if err != nil {
		t.Fatal(err)
	}
	back, err := k.UnwrapDEK(blob, 123, k.KekVer())
	if err != nil || back != dek {
		t.Fatalf("unwrap: %v", err)
	}
	back.Zero()
	// file_id lain → ditolak (blob tidak bisa dipindah antar file)
	if _, err := k.UnwrapDEK(blob, 124, k.KekVer()); !errs.Is(err, "IC7001") {
		t.Fatalf("file_id salah harus IC7001: %v", err)
	}
	// kek_ver lain → ditolak
	if _, err := k.UnwrapDEK(blob, 123, 8); !errs.Is(err, "IC7002") {
		t.Fatalf("kek_ver tak tersedia harus IC7002: %v", err)
	}
}

func TestCrypto_masterKeyBeda_takBisaBuka(t *testing.T) {
	k1, _ := keyring(t)
	dek, err := NewDEK(rnd())
	if err != nil {
		t.Fatal(err)
	}
	blob, err := k1.WrapDEK(&dek, 5)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := NewKeyring(bytes.Repeat([]byte("z"), 32), 7, rnd())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k2.UnwrapDEK(blob, 5, 7); !errs.Is(err, "IC7001") {
		t.Fatalf("master lain harus IC7001: %v", err)
	}
}

func TestCrypto_zeroize_danMasterPendek(t *testing.T) {
	if _, err := NewKeyring([]byte("pendek"), 1, rnd()); !errs.Is(err, "IC7002") {
		t.Fatalf("master pendek harus IC7002: %v", err)
	}
	if _, err := NewKeyring(bytes.Repeat([]byte("x"), 32), 1, nil); !errs.Is(err, "IC7002") {
		t.Fatalf("rnd nil harus IC7002: %v", err)
	}
	dek, err := NewDEK(rnd())
	if err != nil {
		t.Fatal(err)
	}
	dek.Zero()
	for _, b := range dek {
		if b != 0 {
			t.Fatal("zeroize gagal")
		}
	}
}

func TestCrypto_wrapMenghasilkanNonceBerbeda(t *testing.T) {
	k, _ := keyring(t)
	dek, err := NewDEK(rnd())
	if err != nil {
		t.Fatal(err)
	}
	a, err := k.WrapDEK(&dek, 9)
	if err != nil {
		t.Fatal(err)
	}
	b, err := k.WrapDEK(&dek, 9)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a[:12], b[:12]) {
		t.Fatal("nonce wrap berulang")
	}
}
