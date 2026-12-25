package crypto

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/hex"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCrypto_sha256KAT(t *testing.T) {
	got := SHA256([]byte("abc"))
	want := mustHex(t, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad")
	if !bytes.Equal(got[:], want) {
		t.Fatalf("SHA256(abc) = %x, mau %x", got, want)
	}
}

func TestCrypto_hmacSHA256KAT(t *testing.T) {
	// RFC 4231 test case 2.
	got := HMACSHA256([]byte("Jefe"), []byte("what do ya want for nothing?"))
	want := mustHex(t, "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843")
	if !bytes.Equal(got[:], want) {
		t.Fatalf("HMACSHA256 = %x, mau %x", got, want)
	}
}

func TestCrypto_pbkdf2SHA256KAT(t *testing.T) {
	cases := []struct {
		iter int
		want string
	}{
		{1, "120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b"},
		{2, "ae4d0c95af6b46d32d0adff928f06dd02a303f8ef3c251dfd6e2d85a95474c43"},
		{4096, "c5e478d59288c841aa530db6845c4c8d962893a001ce4e11a4963873aa98134a"},
	}
	for _, tc := range cases {
		got, err := PBKDF2SHA256([]byte("password"), []byte("salt"), tc.iter, 32)
		if err != nil {
			t.Fatalf("iter %d: %v", tc.iter, err)
		}
		if !bytes.Equal(got, mustHex(t, tc.want)) {
			t.Fatalf("iter %d = %x, mau %s", tc.iter, got, tc.want)
		}
	}
	if _, err := PBKDF2SHA256([]byte("p"), []byte("s"), 0, 32); !errs.Is(err, "IC7002") {
		t.Fatalf("iterasi nol harus error, dapat %v", err)
	}
	if _, err := PBKDF2SHA256([]byte("p"), []byte("s"), 1, 0); !errs.Is(err, "IC7002") {
		t.Fatalf("panjang nol harus error, dapat %v", err)
	}
}

func TestCrypto_constantTimeEqualDanXOR(t *testing.T) {
	if !ConstantTimeEqual([]byte("abc"), []byte("abc")) {
		t.Fatal("byte sama harus true")
	}
	if ConstantTimeEqual([]byte("abc"), []byte("abd")) || ConstantTimeEqual([]byte("ab"), []byte("abc")) {
		t.Fatal("byte beda harus false")
	}
	var a, b [32]byte
	for i := range a {
		a[i] = byte(i)
		b[i] = byte(0xff - i)
	}
	x := XOR32(a, b)
	for i := range x {
		if x[i] != a[i]^b[i] {
			t.Fatalf("XOR32[%d] = %d", i, x[i])
		}
	}
}

func TestCrypto_tlsServerEndPointHash_algoritmaSertifikat(t *testing.T) {
	der := []byte("sertifikat-dummy-der")
	sum256 := sha256.Sum256(der)
	sum384 := sha512.Sum384(der)
	sum512 := sha512.Sum512(der)
	cases := []struct {
		alg  x509.SignatureAlgorithm
		want []byte
	}{
		{x509.SHA256WithRSA, sum256[:]},
		{x509.SHA384WithRSA, sum384[:]},
		{x509.ECDSAWithSHA384, sum384[:]},
		{x509.SHA512WithRSAPSS, sum512[:]},
		{x509.ECDSAWithSHA512, sum512[:]},
		{x509.MD5WithRSA, sum256[:]},
		{x509.SHA1WithRSA, sum256[:]},
		{x509.PureEd25519, sum256[:]},
		{x509.UnknownSignatureAlgorithm, sum256[:]},
	}
	for _, tc := range cases {
		got, err := TLSServerEndPointHash(der, tc.alg)
		if err != nil {
			t.Fatalf("alg %v: %v", tc.alg, err)
		}
		if !bytes.Equal(got, tc.want) {
			t.Fatalf("alg %v = %x, mau %x", tc.alg, got, tc.want)
		}
	}
	if _, err := TLSServerEndPointHash(nil, x509.SHA256WithRSA); !errs.Is(err, "IC7002") {
		t.Fatalf("DER kosong harus error, dapat %v", err)
	}
}
