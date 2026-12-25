package crypto

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"crypto/x509"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// SHA256 menghitung digest SHA-256.
func SHA256(data []byte) [32]byte {
	return sha256.Sum256(data)
}

// HMACSHA256 menghitung MAC HMAC-SHA-256.
func HMACSHA256(key, data []byte) [32]byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write(data)
	var out [32]byte
	copy(out[:], m.Sum(nil))
	return out
}

// PBKDF2SHA256 menurunkan kunci dengan PBKDF2-HMAC-SHA-256. Iterasi dan
// panjang kunci wajib positif.
func PBKDF2SHA256(password, salt []byte, iterations, keyLen int) ([]byte, error) {
	if iterations <= 0 || keyLen <= 0 {
		return nil, errs.New("IC7002", "parameter PBKDF2 tidak valid", nil)
	}
	key, err := pbkdf2.Key(sha256.New, string(password), salt, iterations, keyLen)
	if err != nil {
		return nil, errs.Wrap(err, "IC7002", "pbkdf2-hmac-sha256")
	}
	return key, nil
}

// ConstantTimeEqual membandingkan dua byte tanpa membocorkan posisi selisih.
func ConstantTimeEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare(a, b) == 1
}

// XOR32 mengembalikan a XOR b untuk blok 32 byte.
func XOR32(a, b [32]byte) [32]byte {
	var out [32]byte
	for i := range out {
		out[i] = a[i] ^ b[i]
	}
	return out
}

// TLSServerEndPointHash menghitung data channel binding tls-server-end-point
// (RFC 5929) dari DER sertifikat server. Algoritma hash mengikuti algoritma
// tanda tangan sertifikat (SHA-384/SHA-512 bila ada); MD5, SHA-1, Ed25519,
// dan algoritma tak dikenal memakai SHA-256 sesuai konvensi PostgreSQL.
func TLSServerEndPointHash(certDER []byte, sigAlg x509.SignatureAlgorithm) ([]byte, error) {
	if len(certDER) == 0 {
		return nil, errs.New("IC7002", "DER sertifikat kosong", nil)
	}
	var sum []byte
	switch sigAlg {
	case x509.SHA384WithRSA, x509.SHA384WithRSAPSS, x509.ECDSAWithSHA384:
		h := sha512.Sum384(certDER)
		sum = h[:]
	case x509.SHA512WithRSA, x509.SHA512WithRSAPSS, x509.ECDSAWithSHA512:
		h := sha512.Sum512(certDER)
		sum = h[:]
	default:
		h := sha256.Sum256(certDER)
		sum = h[:]
	}
	return append([]byte(nil), sum...), nil
}
