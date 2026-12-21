// Package crypto pintu tunggal kripto IcoriaDB (aturan AGENTS.md no. 5):
// enkripsi at-rest AES-256-GCM, HKDF-SHA-384, bungkus-kembalikan DEK.
// Dilarang memakai crypto langsung di paket lain tanpa lewat sini.
//
// Desain: docs/ENCRYPTION.md §5-7, docs/ON_DISK_FORMAT.md §3-4.
// Nonce AEAD = nonce_prefix(8, per file) ‖ counter(4, = offset unit);
// sah karena seluruh file IcoriaDB tidak pernah menimpa offset yang
// sama (immutable + append-only) — dokumentasikan di setiap pemakai.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha512"
	"encoding/binary"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// Suite ID header file (ON_DISK_FORMAT §3).
const (
	SuiteNone   uint16 = 0
	SuiteAESGCM uint16 = 1 // AES-256-GCM + HKDF-SHA-384 (default)
)

// Label HKDF KEK (ENCRYPTION.md §5).
const labelKEK = "icoria/v1/kek"

// DEK kunci data satu file (256-bit). Zeroize setelah dipakai; tidak
// punya String — jangan pernah di-log.
type DEK [32]byte

// Zero menghapus material kunci dari memori (best effort Go).
func (d *DEK) Zero() {
	for i := range d {
		d[i] = 0
	}
}

// NewDEK membangkitkan DEK dari sumber aman produksi atau replayable sim.
func NewDEK(rnd env.Rand) (DEK, error) {
	var d DEK
	if rnd == nil {
		return d, errs.New("IC7002", "DEK butuh sumber Rand", nil)
	}
	if err := rnd.SecureBytes(d[:]); err != nil {
		d.Zero()
		return d, errs.Wrap(err, "IC7002", "acak DEK")
	}
	return d, nil
}

// NewNoncePrefix membuat prefix nonce acak 64-bit. Wajib dipanggil
// sekali per file; tidak boleh memakai sumber rand deterministik
// produksi (simulasi boleh memakai env.NewRand).
func NewNoncePrefix(rnd env.Rand) (uint64, error) {
	if rnd == nil {
		return 0, errs.New("IC7002", "nonce prefix butuh sumber Rand", nil)
	}
	var b [8]byte
	if err := rnd.SecureBytes(b[:]); err != nil {
		return 0, errs.Wrap(err, "IC7002", "acak nonce prefix")
	}
	for binary.BigEndian.Uint64(b[:]) == 0 {
		if err := rnd.SecureBytes(b[:]); err != nil {
			return 0, errs.Wrap(err, "IC7002", "acak nonce prefix")
		}
	}
	return binary.BigEndian.Uint64(b[:]), nil
}

// Keyring membungkus DEK dengan KEK. KEK diturunkan Master Key via
// HKDF-SHA-384 ber-label; Master Key tidak pernah disimpan di data dir.
type Keyring struct {
	kekVer uint32
	kek    [32]byte
	rnd    env.Rand
}

// NewKeyring menurunkan KEK versi kekVer dari master key.
func NewKeyring(master []byte, kekVer uint32, rnd env.Rand) (*Keyring, error) {
	if len(master) != 32 {
		return nil, errs.New("IC7002", "master key harus 32 byte", nil)
	}
	if kekVer == 0 {
		return nil, errs.New("IC7002", "versi KEK harus positif", nil)
	}
	if rnd == nil {
		return nil, errs.New("IC7002", "Keyring butuh sumber Rand", nil)
	}
	k := &Keyring{kekVer: kekVer, rnd: rnd}
	info := make([]byte, 0, len(labelKEK)+4)
	info = append(info, labelKEK...)
	info = binary.BigEndian.AppendUint32(info, kekVer)
	r, err := hkdf.Key(sha512.New384, master, nil, string(info), 32)
	if err != nil {
		return nil, errs.Wrap(err, "IC7002", "hkdf kek")
	}
	copy(k.kek[:], r)
	for i := range r {
		r[i] = 0
	}
	return k, nil
}

// KekVer versi KEK aktif (dicatat header setiap file).
func (k *Keyring) KekVer() uint32 { return k.kekVer }

// Zeroize menghapus KEK dari memori.
func (k *Keyring) Zeroize() {
	for i := range k.kek {
		k.kek[i] = 0
	}
}

// WrapDEK membungkus DEK dengan KEK (AES-256-GCM). Hasil disimpan di
// header file: nonce(12) ‖ ciphertext+tag. AAD mengikat file_id dan
// versi KEK agar blob terbungkus tak bisa dipindah antar file.
func (k *Keyring) WrapDEK(dek *DEK, fileID uint64) ([]byte, error) {
	aead, err := newGCM(k.kek[:])
	if err != nil {
		return nil, err
	}
	var nonce [12]byte
	if err := k.rnd.SecureBytes(nonce[:]); err != nil {
		return nil, errs.Wrap(err, "IC7002", "acak nonce wrap DEK")
	}
	aad := wrapAAD(fileID, k.kekVer)
	out := make([]byte, 0, 12+32+16)
	out = append(out, nonce[:]...)
	return aead.Seal(out, nonce[:], dek[:], aad), nil
}

// UnwrapDEK membuka blob WrapDEK. Tag gagal = IC7001 (tampering).
func (k *Keyring) UnwrapDEK(blob []byte, fileID uint64, kekVer uint32) (DEK, error) {
	var d DEK
	if kekVer != k.kekVer {
		return d, errs.New("IC7002", "versi KEK tidak tersedia", nil)
	}
	if len(blob) != 12+32+16 {
		return d, errs.New("IC7001", "blob DEK terpendek 28 byte", nil)
	}
	aead, err := newGCM(k.kek[:])
	if err != nil {
		return d, err
	}
	plain, err := aead.Open(nil, blob[:12], blob[12:], wrapAAD(fileID, kekVer))
	if err != nil {
		d.Zero()
		return d, errs.New("IC7001", "unwrap DEK gagal: tag AEAD", err)
	}
	if len(plain) != len(d) {
		for i := range plain {
			plain[i] = 0
		}
		return d, errs.New("IC7001", "ukuran DEK hasil unwrap salah", nil)
	}
	copy(d[:], plain)
	for i := range plain {
		plain[i] = 0
	}
	return d, nil
}

// Encrypt satu unit (blok SST, record WAL) dengan DEK file.
// nonce = prefix ‖ counter; pemanggil menjamin counter = offset unit
// dan tidak pernah menimpa offset.
func Encrypt(dek *DEK, prefix uint64, counter uint32, aad, plain []byte) ([]byte, error) {
	aead, err := newGCM(dek[:])
	if err != nil {
		return nil, err
	}
	return aead.Seal(nil, nonce(prefix, counter), plain, aad), nil
}

// Decrypt kebalikan Encrypt. Tag gagal = IC7001 — data tidak boleh
// dipakai sebagian.
func Decrypt(dek *DEK, prefix uint64, counter uint32, aad, ct []byte) ([]byte, error) {
	aead, err := newGCM(dek[:])
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, nonce(prefix, counter), ct, aad)
	if err != nil {
		return nil, errs.New("IC7001", "tag AEAD gagal", err)
	}
	return plain, nil
}

// AAD unit data pada offset tertentu: header file (64 B) ‖ offset —
// blok tidak bisa dipindah atau ditukar antar file/posisi.
func AAD(header []byte, fileID, off uint64, compression byte) []byte {
	aad := make([]byte, 0, len(header)+17)
	aad = append(aad, header...)
	aad = binary.BigEndian.AppendUint64(aad, fileID)
	aad = binary.BigEndian.AppendUint64(aad, off)
	return append(aad, compression)
}

func nonce(prefix uint64, counter uint32) []byte {
	var n [12]byte
	binary.BigEndian.PutUint64(n[:8], prefix)
	binary.BigEndian.PutUint32(n[8:], counter)
	return n[:]
}

func newGCM(key []byte) (cipher.AEAD, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, errs.Wrap(err, "IC7002", "aes")
	}
	g, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, errs.Wrap(err, "IC7002", "gcm")
	}
	return g, nil
}

// wrapAAD AAD pembungkusan DEK: label ‖ file_id ‖ kek_ver.
func wrapAAD(fileID uint64, kekVer uint32) []byte {
	aad := make([]byte, 0, len(labelKEK)+12)
	aad = append(aad, labelKEK...)
	aad = binary.BigEndian.AppendUint64(aad, fileID)
	return binary.BigEndian.AppendUint32(aad, kekVer)
}
