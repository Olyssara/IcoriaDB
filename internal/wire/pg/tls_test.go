package pg

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/auth"
	icrypto "github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
)

type testTLSConn struct {
	net.Conn
}

func (c testTLSConn) RemoteAddr() string { return c.Conn.RemoteAddr().String() }
func (c testTLSConn) NetConn() net.Conn  { return c.Conn }

func testTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
}

func TestNewTLSUpgrade_requiresHybridGroup(t *testing.T) {
	config := testTLSConfig(t)
	upgrade, err := NewTLSUpgrade(config, true)
	if err != nil {
		t.Fatal(err)
	}
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	type result struct {
		conn    env.Conn
		binding []byte
		err     error
	}
	resultCh := make(chan result, 1)
	go func() {
		conn, binding, err := upgrade(testTLSConn{serverConn})
		resultCh <- result{conn: conn, binding: binding, err: err}
	}()
	client := tls.Client(clientConn, &tls.Config{
		ServerName:       "localhost",
		RootCAs:          mustPool(t, config.Certificates[0].Certificate[0]),
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
	})
	err = client.Handshake()
	if err != nil {
		t.Fatal(err)
	}
	if got := client.ConnectionState().CurveID; got != tls.X25519MLKEM768 {
		t.Fatalf("grup TLS = %v; mau X25519MLKEM768", got)
	}
	t.Cleanup(func() { _ = client.Close() })
	got := <-resultCh
	if got.err != nil {
		t.Fatal(got.err)
	}
	t.Cleanup(func() { _ = got.conn.Close() })
	if len(got.binding) == 0 {
		t.Fatal("channel binding kosong")
	}
}

func TestNewTLSUpgrade_rejectsSimulatedConn(t *testing.T) {
	upgrade, err := NewTLSUpgrade(testTLSConfig(t), false)
	if err != nil {
		t.Fatal(err)
	}
	_, simulated := pipePair()
	t.Cleanup(func() { _ = simulated.Close() })
	_, _, err = upgrade(simulated)
	if err == nil {
		t.Fatal("koneksi simulasi seharusnya ditolak")
	}
}

func TestNewTLSUpgrade_requiresHybrid_rejectsClassicalClient(t *testing.T) {
	config := testTLSConfig(t)
	upgrade, err := NewTLSUpgrade(config, true)
	if err != nil {
		t.Fatal(err)
	}
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	resultCh := make(chan error, 1)
	go func() {
		_, _, err := upgrade(testTLSConn{serverConn})
		resultCh <- err
	}()
	client := tls.Client(clientConn, &tls.Config{
		ServerName:       "localhost",
		RootCAs:          mustPool(t, config.Certificates[0].Certificate[0]),
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
	})
	if err := client.Handshake(); err == nil {
		t.Fatal("server menerima klien tanpa grup hybrid")
	}
	if err := <-resultCh; err == nil {
		t.Fatal("server tidak menolak handshake klasik")
	}
}

func TestNewTLSUpgrade_allowsClassicalWhenPQOptional(t *testing.T) {
	config := testTLSConfig(t)
	upgrade, err := NewTLSUpgrade(config, false)
	if err != nil {
		t.Fatal(err)
	}
	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	resultCh := make(chan error, 1)
	go func() {
		conn, _, err := upgrade(testTLSConn{serverConn})
		if conn != nil {
			_ = conn.Close()
		}
		resultCh <- err
	}()
	client := tls.Client(clientConn, &tls.Config{
		ServerName:       "localhost",
		RootCAs:          mustPool(t, config.Certificates[0].Certificate[0]),
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519},
	})
	if err := client.Handshake(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if err := <-resultCh; err != nil {
		t.Fatal(err)
	}
}

func TestNewTLSUpgrade_hybridTLSPlusSCRAMPlusEndToEnd(t *testing.T) {
	config := testTLSConfig(t)
	upgrade, err := NewTLSUpgrade(config, true)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(config.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	binding, err := icrypto.TLSServerEndPointHash(leaf.Raw, leaf.SignatureAlgorithm)
	if err != nil {
		t.Fatal(err)
	}
	creds := map[string]auth.Credentials{"alice": testCreds(t, "rahasia", 41)}
	server := testServer(t, ServerOptions{
		TLS:  upgrade,
		Auth: AuthOptions{RequireChannelBinding: true},
	}, creds)
	netServer, netClient := net.Pipe()
	serverConn := testTLSConn{netServer}
	clientConn := testTLSConn{netClient}
	t.Cleanup(func() { _ = clientConn.Close() })
	result := acceptAsync(server, serverConn)

	if _, err := clientConn.Write(EncodeSSLRequest()); err != nil {
		t.Fatal(err)
	}
	response := make([]byte, 1)
	if _, err := io.ReadFull(clientConn, response); err != nil || response[0] != 'S' {
		t.Fatalf("SSLRequest response=%q err=%v", response, err)
	}
	client := tls.Client(netClient, &tls.Config{
		ServerName:       "localhost",
		RootCAs:          mustPool(t, config.Certificates[0].Certificate[0]),
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
	})
	if err := client.Handshake(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if got := client.ConnectionState().CurveID; got != tls.X25519MLKEM768 {
		t.Fatalf("grup TLS = %v; mau X25519MLKEM768", got)
	}
	clientEnv := testTLSConn{client}
	startup, err := EncodeStartupMessage([]Param{{Name: "user", Value: "alice"}, {Name: "database", Value: "appdb"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clientEnv.Write(startup); err != nil {
		t.Fatal(err)
	}
	if mechs := runSCRAMClient(t, clientEnv, "alice", "rahasia", true, binding, 42); len(mechs) != 2 || mechs[0] != auth.MechanismSCRAMSHA256PLUS || mechs[1] != auth.MechanismSCRAMSHA256 {
		t.Fatalf("mekanisme SASL = %v", mechs)
	}
	if got := <-result; got.err != nil {
		t.Fatal(got.err)
	}
}

func mustPool(t *testing.T, certDER []byte) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		t.Fatal(err)
	}
	pool.AddCert(cert)
	return pool
}
