package pg

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"time"

	icrypto "github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
)

type netConnProvider interface {
	NetConn() net.Conn
}

const tlsHandshakeTimeout = 10 * time.Second

// NewTLSUpgrade membangun hook SSLRequest untuk TLS 1.3. requirePQ membatasi
// key exchange ke X25519MLKEM768; tanpa itu Go memilih grup hybrid bila tersedia
// dan tetap mengizinkan klien klasik.
func NewTLSUpgrade(config *tls.Config, requirePQ bool) (TLSUpgradeFunc, error) {
	if config == nil || len(config.Certificates) != 1 || config.GetCertificate != nil || config.GetConfigForClient != nil {
		return nil, errors.New("pg: TLS butuh tepat satu sertifikat statis tanpa callback konfigurasi")
	}
	cert := config.Certificates[0]
	if len(cert.Certificate) == 0 {
		return nil, errors.New("pg: sertifikat TLS kosong")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("pg: parse sertifikat TLS: %w", err)
	}
	binding, err := icrypto.TLSServerEndPointHash(leaf.Raw, leaf.SignatureAlgorithm)
	if err != nil {
		return nil, fmt.Errorf("pg: hash sertifikat TLS: %w", err)
	}
	serverConfig := config.Clone()
	serverConfig.MinVersion = tls.VersionTLS13
	serverConfig.MaxVersion = tls.VersionTLS13
	if requirePQ {
		serverConfig.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	}
	return func(conn env.Conn) (env.Conn, []byte, error) {
		provider, ok := conn.(netConnProvider)
		if !ok || provider.NetConn() == nil {
			return nil, nil, errors.New("pg: TLS memerlukan koneksi net.Conn produksi")
		}
		secure := tls.Server(provider.NetConn(), serverConfig)
		ctx, cancel := context.WithTimeout(context.Background(), tlsHandshakeTimeout)
		defer cancel()
		if err := secure.HandshakeContext(ctx); err != nil {
			_ = secure.Close()
			return nil, nil, fmt.Errorf("pg: TLS handshake: %w", err)
		}
		if requirePQ && secure.ConnectionState().CurveID != tls.X25519MLKEM768 {
			_ = secure.Close()
			return nil, nil, errors.New("pg: TLS tidak menegosiasikan X25519MLKEM768")
		}
		return tlsConn{Conn: secure}, append([]byte(nil), binding...), nil
	}, nil
}

type tlsConn struct {
	*tls.Conn
}

func (c tlsConn) RemoteAddr() string { return c.Conn.RemoteAddr().String() }
