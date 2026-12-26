package crypto

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"strings"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
)

type secureReader struct{ rand env.Rand }

func (r secureReader) Read(p []byte) (int, error) {
	if err := r.rand.SecureBytes(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// SelfSignedTLSFiles membuat pasangan PEM ECDSA P-256 untuk sertifikat server
// lokal. Caller wajib menyimpan private key dengan izin terbatas.
func SelfSignedTLSFiles(now time.Time, hosts []string, rnd env.Rand) (certPEM, keyPEM []byte, err error) {
	if rnd == nil || now.IsZero() || len(hosts) == 0 {
		return nil, nil, errors.New("crypto: waktu, host, dan sumber acak TLS wajib diisi")
	}
	reader := secureReader{rand: rnd}
	key, err := ecdsa.GenerateKey(elliptic.P256(), reader)
	if err != nil {
		return nil, nil, err
	}
	// Go 1.26 deprecates D access; clearing the scalar remains necessary here.
	//lint:ignore SA1019 zeroize the generated private scalar before returning.
	//nolint:staticcheck // access to D is only for zeroization.
	defer key.D.SetInt64(0)
	serialBytes := make([]byte, 16)
	if _, err := io.ReadFull(reader, serialBytes); err != nil {
		return nil, nil, err
	}
	serialBytes[0] &= 0x7f
	serial := new(big.Int).SetBytes(serialBytes)
	for i := range serialBytes {
		serialBytes[i] = 0
	}
	if serial.Sign() == 0 {
		serial.SetInt64(1)
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "IcoriaDB local server"},
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     now.AddDate(1, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	seen := make(map[string]struct{}, len(hosts))
	for _, host := range hosts {
		host = strings.TrimSpace(host)
		if host == "" {
			return nil, nil, errors.New("crypto: host TLS kosong")
		}
		if _, ok := seen[host]; ok {
			continue
		}
		seen[host] = struct{}{}
		if ip := net.ParseIP(host); ip != nil {
			template.IPAddresses = append(template.IPAddresses, ip)
		} else {
			template.DNSNames = append(template.DNSNames, host)
		}
	}
	der, err := x509.CreateCertificate(reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	for i := range keyDER {
		keyDER[i] = 0
	}
	return certPEM, keyPEM, nil
}
