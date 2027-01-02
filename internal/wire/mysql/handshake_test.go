package mysql

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/auth"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
)

func startTest(t *testing.T, pq bool) (string, *tls.Config, <-chan error) {
	t.Helper()
	e, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pem, key, err := crypto.SelfSignedTLSFiles(time.Now(), []string{"127.0.0.1"}, e.Rand())
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	cert, err := tls.X509KeyPair(pem, key)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("sertifikat")
	}
	cred, err := auth.NewDefaultCredentials("uji", e.Rand())
	if err != nil {
		t.Fatal(err)
	}
	l, err := e.Net().Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	done := make(chan error, 1)
	e.Go(func() {
		c, err := l.Accept()
		if err == nil {
			defer func() { _ = c.Close() }()
			_, err = Handshake(c, 7, e.Rand(), &tls.Config{Certificates: []tls.Certificate{cert}}, pq, "alice", cred)
		}
		done <- err
	})
	return l.Addr().String(), &tls.Config{ServerName: "127.0.0.1", RootCAs: roots, MinVersion: tls.VersionTLS13}, done
}

func TestHandshake_login_TLS(t *testing.T) {
	for _, tc := range []struct {
		user, pass string
		ok         bool
	}{
		{"alice", "uji", true}, {"alice", "salah", false}, {"bob", "uji", false}, {"alice", "uji\x00x", false},
	} {
		addr, cfg, done := startTest(t, true)
		c, err := env.RealNet{}.Dial(addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		g, err := readPacket(c, 0)
		if err != nil || g[0] != 10 || !bytes.HasSuffix(g, []byte(plugin+"\x00")) {
			t.Fatal("greeting", err)
		}
		req := make([]byte, 32, 128)
		binary.LittleEndian.PutUint32(req, capabilities)
		req[8] = 45
		if err := send(c, 1, req); err != nil {
			t.Fatal(err)
		}
		s := tls.Client(c.(interface{ NetConn() net.Conn }).NetConn(), cfg)
		if err := s.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		r := append(req, tc.user+"\x00\x20"...)
		r = append(r, make([]byte, 32)...)
		r = append(r, plugin+"\x00"...)
		if err := send(s, 2, r); err != nil {
			t.Fatal(err)
		}
		more, err := readPacket(s, 3)
		if err != nil || !bytes.Equal(more, []byte{1, 4}) || s.ConnectionState().CurveID != tls.X25519MLKEM768 {
			t.Fatal("TLS/auth", err)
		}
		if err := send(s, 4, []byte(tc.pass+"\x00")); err != nil {
			t.Fatal(err)
		}
		result, err := readPacket(s, 5)
		if err != nil {
			t.Fatal(err)
		}
		if (<-done == nil) != tc.ok || (tc.ok && result[0] != 0) || (!tc.ok && !bytes.HasPrefix(result, []byte("\xff\x15\x04#28000"))) {
			t.Fatal("status login salah")
		}
	}
}

func TestHandshake_plaintext_ditolak(t *testing.T) {
	addr, _, done := startTest(t, false)
	c, err := env.RealNet{}.Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := readPacket(c, 0); err != nil {
		t.Fatal(err)
	}
	if err := send(c, 1, make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	if p, err := readPacket(c, 2); err != nil || p[0] != 255 || <-done == nil {
		t.Fatal("plaintext", err)
	}
}

func TestPacket_header_ditolak(t *testing.T) {
	for _, b := range [][]byte{{}, {0, 0, 0, 2}, {1, 0, 0, 1, 1}, {1, 0, 1, 2}, {2, 0, 0, 2, 1}} {
		if _, err := readPacket(bytes.NewReader(b), 2); err == nil {
			t.Fatal("paket tidak valid diterima")
		}
	}
}

func loginPacket() []byte {
	p := binary.LittleEndian.AppendUint32(nil, required)
	p = append(p, make([]byte, 28)...)
	p = append(p, 'a', 0, 32)
	p = append(p, make([]byte, 32)...)
	p = append(p, plugin+"\x00"...)
	return p
}

func TestResponse_perubahanNegosiasi_ditolak(t *testing.T) {
	p := loginPacket()
	if _, ok := response(p, required); !ok {
		t.Fatal("respons valid ditolak")
	}
	if _, ok := response(p, capabilities); ok {
		t.Fatal("perubahan kapabilitas diterima")
	}
	for _, i := range []int{33, 34, len(p) - 2, len(p) - 1} {
		b := bytes.Clone(p)
		b[i] ^= 1
		if _, ok := response(b, required); ok {
			t.Fatalf("mutasi byte %d diterima", i)
		}
	}
}

func FuzzMySQLHandshake(f *testing.F) {
	var buf bytes.Buffer
	p := loginPacket()
	if err := send(&buf, 2, p); err != nil {
		f.Fatal(err)
	}
	f.Add(buf.Bytes())
	f.Fuzz(func(t *testing.T, b []byte) {
		if p, err := readPacket(bytes.NewReader(b), 2); err == nil {
			if name, ok := response(p, required); ok && len(name) == 0 {
				t.Fatal("pengguna kosong")
			}
		}
	})
}
