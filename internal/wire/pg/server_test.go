package pg

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/auth"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

type pipeConn struct {
	r      *io.PipeReader
	w      *io.PipeWriter
	remote string
}

func (c *pipeConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *pipeConn) Write(p []byte) (int, error) { return c.w.Write(p) }
func (c *pipeConn) Close() error {
	_ = c.r.Close()
	return c.w.Close()
}
func (c *pipeConn) RemoteAddr() string { return c.remote }

func pipePair() (client, server env.Conn) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	client = &pipeConn{r: c2sR, w: s2cW, remote: "client:1"}
	server = &pipeConn{r: s2cR, w: c2sW, remote: "server:1"}
	return client, server
}

type acceptResult struct {
	conn *Conn
	err  error
}

func acceptAsync(s *Server, conn env.Conn) <-chan acceptResult {
	ch := make(chan acceptResult, 1)
	go func() {
		c, err := s.Accept(conn)
		ch <- acceptResult{conn: c, err: err}
	}()
	return ch
}

func testCreds(t *testing.T, password string, seed uint64) auth.Credentials {
	t.Helper()
	c, err := auth.NewDefaultCredentials(password, env.NewRand(seed))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func testServer(t *testing.T, opts ServerOptions, creds map[string]auth.Credentials) *Server {
	t.Helper()
	if opts.Auth.Lookup == nil {
		opts.Auth.Lookup = func(user string) (auth.Credentials, bool) {
			c, ok := creds[user]
			return c, ok
		}
	}
	if opts.Auth.Rand == nil {
		opts.Auth.Rand = env.NewRand(99)
	}
	s, err := NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func writeClient(t *testing.T, c env.Conn, b []byte) {
	t.Helper()
	if _, err := c.Write(b); err != nil {
		t.Fatalf("tulis klien: %v", err)
	}
}

func readMsg(t *testing.T, c env.Conn) Msg {
	t.Helper()
	msg, err := ReadMessage(c, MaxAuthMessageSize)
	if err != nil {
		t.Fatalf("baca pesan: %v", err)
	}
	return msg
}

func readAuth(t *testing.T, c env.Conn, wantCode uint32) []byte {
	t.Helper()
	msg := readMsg(t, c)
	if msg.Type != MsgAuthentication {
		t.Fatalf("tipe pesan = %q, mau Authentication", msg.Type)
	}
	if len(msg.Payload) < 4 {
		t.Fatalf("payload auth pendek: %x", msg.Payload)
	}
	code := binary.BigEndian.Uint32(msg.Payload[:4])
	if code != wantCode {
		t.Fatalf("kode auth = %d, mau %d", code, wantCode)
	}
	return msg.Payload[4:]
}

func readError(t *testing.T, c env.Conn) map[byte]string {
	t.Helper()
	msg := readMsg(t, c)
	if msg.Type != MsgErrorResponse {
		t.Fatalf("tipe pesan = %q, mau ErrorResponse", msg.Type)
	}
	return decodeErrorFields(t, msg.Payload)
}

func parseMechanisms(data []byte) []string {
	var out []string
	for len(data) > 0 {
		i := bytes.IndexByte(data, 0)
		if i < 0 || i == 0 {
			break
		}
		out = append(out, string(data[:i]))
		data = data[i+1:]
	}
	return out
}

func sendSASLInitialResponse(t *testing.T, c env.Conn, mechanism string, initial []byte) {
	t.Helper()
	payload := make([]byte, 0, len(mechanism)+1+4+len(initial))
	payload = append(payload, mechanism...)
	payload = append(payload, 0)
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], uint32(len(initial)))
	payload = append(payload, l[:]...)
	payload = append(payload, initial...)
	if err := WriteMessage(c, MsgSASL, payload); err != nil {
		t.Fatalf("tulis SASLInitialResponse: %v", err)
	}
}

// runSCRAMClient menjalankan sisi klien SCRAM setelah AuthenticationSASL
// diterima sampai AuthenticationOk, dan mengembalikan data mekanisme.
func runSCRAMClient(t *testing.T, c env.Conn, username, password string, plus bool, cb []byte, seed uint64) []string {
	t.Helper()
	data := readAuth(t, c, AuthCodeSASL)
	mechs := parseMechanisms(data)
	client, err := auth.NewClient(auth.ClientOptions{
		Username:       username,
		Password:       password,
		Rand:           env.NewRand(seed),
		ChannelBinding: cb,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	mech, initial, err := client.FirstMessage(plus)
	if err != nil {
		t.Fatalf("FirstMessage: %v", err)
	}
	sendSASLInitialResponse(t, c, mech, initial)
	serverFirst := readAuth(t, c, AuthCodeSASLContinue)
	clientFinal, err := client.HandleServerFirst(string(serverFirst))
	if err != nil {
		t.Fatalf("HandleServerFirst: %v", err)
	}
	if err := WriteMessage(c, MsgSASL, clientFinal); err != nil {
		t.Fatalf("tulis SASLResponse: %v", err)
	}
	serverFinal := readAuth(t, c, AuthCodeSASLFinal)
	if err := client.VerifyServerFinal(string(serverFinal)); err != nil {
		t.Fatalf("VerifyServerFinal: %v", err)
	}
	if data := readAuth(t, c, AuthCodeOk); len(data) != 0 {
		t.Fatalf("AuthenticationOk membawa data %x", data)
	}
	return mechs
}

func TestServer_startupSCRAMNonPlusTanpaTLS(t *testing.T) {
	creds := map[string]auth.Credentials{"alice": testCreds(t, "rahasia", 1)}
	srv := testServer(t, ServerOptions{}, creds)
	client, server := pipePair()
	defer func() { _ = client.Close(); _ = server.Close() }()
	res := acceptAsync(srv, server)

	writeClient(t, client, EncodeSSLRequest())
	one := make([]byte, 1)
	if _, err := io.ReadFull(client, one); err != nil || one[0] != 'N' {
		t.Fatalf("respons SSL = %q, %v; mau N", one, err)
	}
	writeClient(t, client, EncodeGSSENCRequest())
	if _, err := io.ReadFull(client, one); err != nil || one[0] != 'N' {
		t.Fatalf("respons GSSENC = %q, %v; mau N", one, err)
	}
	writeClient(t, client, startupPacket(t,
		Param{Name: "user", Value: "alice"},
		Param{Name: "database", Value: "app"},
	))
	mechs := runSCRAMClient(t, client, "alice", "rahasia", false, nil, 2)
	if len(mechs) != 1 || mechs[0] != auth.MechanismSCRAMSHA256 {
		t.Fatalf("mekanisme = %v", mechs)
	}
	got := <-res
	if got.err != nil {
		t.Fatalf("Accept: %v", got.err)
	}
	if got.conn.User() != "alice" {
		t.Fatalf("user = %q", got.conn.User())
	}
	if v, ok := got.conn.Param("database"); !ok || v != "app" {
		t.Fatalf("database = %q, %v", v, ok)
	}
	if got.conn.TLSActive() || len(got.conn.ChannelBinding()) != 0 {
		t.Fatal("koneksi non-TLS tidak boleh melaporkan TLS/channel binding")
	}
	params := got.conn.Params()
	params["user"] = "diubah"
	if got.conn.User() != "alice" {
		t.Fatal("Params harus mengembalikan salinan")
	}
	if got.conn.RemoteAddr() != "server:1" {
		t.Fatalf("remote = %q", got.conn.RemoteAddr())
	}
}

func TestServer_startupSCRAMPlusDanTawaranMekanisme(t *testing.T) {
	creds := map[string]auth.Credentials{"alice": testCreds(t, "rahasia", 3)}
	cb := bytes.Repeat([]byte{0xa5}, 32)

	t.Run("plus_wajib", func(t *testing.T) {
		var calls int
		var hookConn env.Conn
		srv := testServer(t, ServerOptions{
			TLS: func(c env.Conn) (env.Conn, []byte, error) {
				calls++
				hookConn = c
				return c, cb, nil
			},
			Auth: AuthOptions{RequireChannelBinding: true},
		}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		writeClient(t, client, EncodeSSLRequest())
		one := make([]byte, 1)
		if _, err := io.ReadFull(client, one); err != nil || one[0] != 'S' {
			t.Fatalf("respons SSL = %q, %v; mau S", one, err)
		}
		writeClient(t, client, startupPacket(t, Param{Name: "user", Value: "alice"}))
		mechs := runSCRAMClient(t, client, "alice", "rahasia", true, cb, 4)
		if len(mechs) != 2 || mechs[0] != auth.MechanismSCRAMSHA256PLUS || mechs[1] != auth.MechanismSCRAMSHA256 {
			t.Fatalf("mekanisme = %v", mechs)
		}
		got := <-res
		if got.err != nil {
			t.Fatalf("Accept: %v", got.err)
		}
		if calls != 1 || hookConn != server {
			t.Fatalf("hook calls=%d connsama=%v", calls, hookConn == server)
		}
		if !got.conn.TLSActive() || !bytes.Equal(got.conn.ChannelBinding(), cb) {
			t.Fatal("koneksi harus TLS aktif dengan channel binding sesuai")
		}
		cbCopy := got.conn.ChannelBinding()
		cbCopy[0] ^= 0xff
		if !bytes.Equal(got.conn.ChannelBinding(), cb) {
			t.Fatal("ChannelBinding harus mengembalikan salinan")
		}
	})

	t.Run("tawarkan_dua_mekanisme_pilih_nonplus", func(t *testing.T) {
		srv := testServer(t, ServerOptions{
			TLS: func(c env.Conn) (env.Conn, []byte, error) { return c, cb, nil },
		}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		writeClient(t, client, EncodeSSLRequest())
		one := make([]byte, 1)
		if _, err := io.ReadFull(client, one); err != nil || one[0] != 'S' {
			t.Fatalf("respons SSL = %q, %v; mau S", one, err)
		}
		writeClient(t, client, startupPacket(t, Param{Name: "user", Value: "alice"}))
		mechs := runSCRAMClient(t, client, "alice", "rahasia", false, nil, 5)
		if len(mechs) != 2 || mechs[0] != auth.MechanismSCRAMSHA256PLUS || mechs[1] != auth.MechanismSCRAMSHA256 {
			t.Fatalf("mekanisme = %v", mechs)
		}
		if got := <-res; got.err != nil {
			t.Fatalf("Accept: %v", got.err)
		}
	})
}

func TestServer_authGagalMengirimErrorResponse(t *testing.T) {
	creds := map[string]auth.Credentials{"alice": testCreds(t, "benar", 6)}
	cb := bytes.Repeat([]byte{0x3c}, 32)

	t.Run("password_salah", func(t *testing.T) {
		srv := testServer(t, ServerOptions{}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		writeClient(t, client, startupPacket(t, Param{Name: "user", Value: "alice"}))
		_ = readAuth(t, client, AuthCodeSASL)
		cl, _ := auth.NewClient(auth.ClientOptions{Username: "alice", Password: "salah", Rand: env.NewRand(7)})
		mech, initial, _ := cl.FirstMessage(false)
		sendSASLInitialResponse(t, client, mech, initial)
		sf := readAuth(t, client, AuthCodeSASLContinue)
		cf, err := cl.HandleServerFirst(string(sf))
		if err != nil {
			t.Fatal(err)
		}
		if err := WriteMessage(client, MsgSASL, cf); err != nil {
			t.Fatal(err)
		}
		fields := readError(t, client)
		if fields['C'] != "28P01" || fields['S'] != "FATAL" {
			t.Fatalf("fields = %v", fields)
		}
		if got := <-res; !errs.Is(got.err, "IC5001") {
			t.Fatalf("Accept error = %v, mau IC5001", got.err)
		}
	})

	t.Run("pengguna_tidak_dikenal_tetap_SCRAM", func(t *testing.T) {
		srv := testServer(t, ServerOptions{}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		writeClient(t, client, startupPacket(t, Param{Name: "user", Value: "hantu"}))
		_ = readAuth(t, client, AuthCodeSASL)
		cl, _ := auth.NewClient(auth.ClientOptions{Username: "hantu", Password: "apa saja", Rand: env.NewRand(8)})
		mech, initial, _ := cl.FirstMessage(false)
		sendSASLInitialResponse(t, client, mech, initial)
		sf := readAuth(t, client, AuthCodeSASLContinue)
		if !strings.Contains(string(sf), ",s=") || !strings.Contains(string(sf), ",i=4096") {
			t.Fatalf("server-first tiruan tidak wajar: %q", sf)
		}
		cf, err := cl.HandleServerFirst(string(sf))
		if err != nil {
			t.Fatal(err)
		}
		if err := WriteMessage(client, MsgSASL, cf); err != nil {
			t.Fatal(err)
		}
		fields := readError(t, client)
		if fields['C'] != "28P01" {
			t.Fatalf("fields = %v", fields)
		}
		if got := <-res; !errs.Is(got.err, "IC5001") {
			t.Fatalf("Accept error = %v, mau IC5001", got.err)
		}
	})

	t.Run("tanpa_user", func(t *testing.T) {
		srv := testServer(t, ServerOptions{}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		writeClient(t, client, startupPacket(t, Param{Name: "database", Value: "app"}))
		fields := readError(t, client)
		if fields['C'] != "28000" {
			t.Fatalf("fields = %v", fields)
		}
		if got := <-res; !errs.Is(got.err, "IC5002") {
			t.Fatalf("Accept error = %v", got.err)
		}
	})

	t.Run("channel_binding_wajib_tapi_tanpa_TLS", func(t *testing.T) {
		srv := testServer(t, ServerOptions{
			TLS:  func(c env.Conn) (env.Conn, []byte, error) { return c, cb, nil },
			Auth: AuthOptions{RequireChannelBinding: true},
		}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		writeClient(t, client, startupPacket(t, Param{Name: "user", Value: "alice"}))
		fields := readError(t, client)
		if fields['C'] != "28000" {
			t.Fatalf("fields = %v", fields)
		}
		if got := <-res; !errs.Is(got.err, "IC5002") {
			t.Fatalf("Accept error = %v", got.err)
		}
	})

	t.Run("nama_SCRAM_beda", func(t *testing.T) {
		srv := testServer(t, ServerOptions{}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		writeClient(t, client, startupPacket(t, Param{Name: "user", Value: "alice"}))
		_ = readAuth(t, client, AuthCodeSASL)
		cl, _ := auth.NewClient(auth.ClientOptions{Username: "bob", Password: "benar", Rand: env.NewRand(9)})
		mech, initial, _ := cl.FirstMessage(false)
		sendSASLInitialResponse(t, client, mech, initial)
		fields := readError(t, client)
		if fields['C'] != "28000" {
			t.Fatalf("fields = %v", fields)
		}
		if got := <-res; !errs.Is(got.err, "IC5002") {
			t.Fatalf("Accept error = %v", got.err)
		}
	})

	t.Run("pesan_klien_salah", func(t *testing.T) {
		srv := testServer(t, ServerOptions{}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		writeClient(t, client, startupPacket(t, Param{Name: "user", Value: "alice"}))
		_ = readAuth(t, client, AuthCodeSASL)
		if err := WriteMessage(client, MsgType('Q'), []byte("SELECT 1")); err != nil {
			t.Fatal(err)
		}
		fields := readError(t, client)
		if fields['C'] != "08P01" {
			t.Fatalf("fields = %v", fields)
		}
		if got := <-res; !errs.Is(got.err, "IC4001") {
			t.Fatalf("Accept error = %v", got.err)
		}
	})

	t.Run("format_SASL_awal_rusak", func(t *testing.T) {
		cases := [][]byte{
			[]byte("tanpa-nul"),
			{0},
			append([]byte(auth.MechanismSCRAMSHA256), 0, 0, 0, 0),
			append([]byte(auth.MechanismSCRAMSHA256), 0, 0, 0, 0, 1, 'x'),
			append([]byte(auth.MechanismSCRAMSHA256), 0, 0xff, 0xff, 0xff, 0xff),
			append([]byte("SCRAM SHA"), 0, 0, 0, 0, 0),
		}
		for _, bad := range cases {
			srv := testServer(t, ServerOptions{}, creds)
			client, server := pipePair()
			res := acceptAsync(srv, server)
			writeClient(t, client, startupPacket(t, Param{Name: "user", Value: "alice"}))
			_ = readAuth(t, client, AuthCodeSASL)
			if err := WriteMessage(client, MsgSASL, bad); err != nil {
				t.Fatal(err)
			}
			fields := readError(t, client)
			if fields['C'] != "08P01" {
				t.Fatalf("payload %q fields=%v", bad, fields)
			}
			if got := <-res; !errs.Is(got.err, "IC4001") {
				t.Fatalf("payload %q error=%v", bad, got.err)
			}
			_ = client.Close()
			_ = server.Close()
		}
	})
}

func TestServer_negosiasiDanBatas(t *testing.T) {
	creds := map[string]auth.Credentials{"alice": testCreds(t, "pw", 10)}

	t.Run("cancel_request", func(t *testing.T) {
		srv := testServer(t, ServerOptions{}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		writeClient(t, client, EncodeCancelRequest(7, 9))
		if got := <-res; !errors.Is(got.err, ErrCancelRequest) {
			t.Fatalf("error = %v, mau ErrCancelRequest", got.err)
		}
	})

	t.Run("cancel_request_pendek", func(t *testing.T) {
		srv := testServer(t, ServerOptions{}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		raw := []byte{0, 0, 0, 12, 0x04, 0xd2, 0x16, 0x2e, 0, 0, 0, 1}
		writeClient(t, client, raw)
		fields := readError(t, client)
		if fields['C'] != "08P01" {
			t.Fatalf("fields = %v", fields)
		}
		if got := <-res; !errs.Is(got.err, "IC4001") {
			t.Fatalf("error = %v", got.err)
		}
	})

	t.Run("ssl_request_panjang_salah", func(t *testing.T) {
		srv := testServer(t, ServerOptions{}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		raw := []byte{0, 0, 0, 9, 0x04, 0xd2, 0x16, 0x2f, 0}
		writeClient(t, client, raw)
		fields := readError(t, client)
		if fields['C'] != "08P01" {
			t.Fatalf("fields = %v", fields)
		}
		if got := <-res; !errs.Is(got.err, "IC4001") {
			t.Fatalf("error = %v", got.err)
		}
	})

	t.Run("terlalu_banyak_negosiasi", func(t *testing.T) {
		srv := testServer(t, ServerOptions{}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		one := make([]byte, 1)
		for i := 0; i < maxPreliminaryRequests; i++ {
			writeClient(t, client, EncodeSSLRequest())
			if _, err := io.ReadFull(client, one); err != nil || one[0] != 'N' {
				t.Fatalf("iter %d: respons %q, %v", i, one, err)
			}
		}
		writeClient(t, client, EncodeSSLRequest())
		fields := readError(t, client)
		if fields['C'] != "08P01" {
			t.Fatalf("fields = %v", fields)
		}
		if got := <-res; !errs.Is(got.err, "IC4001") {
			t.Fatalf("error = %v", got.err)
		}
	})

	t.Run("versi_tidak_didukung", func(t *testing.T) {
		srv := testServer(t, ServerOptions{}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		raw := []byte{0, 0, 0, 9, 0, 2, 0, 0, 0}
		writeClient(t, client, raw)
		fields := readError(t, client)
		if fields['C'] != "08P01" {
			t.Fatalf("fields = %v", fields)
		}
		if got := <-res; !errs.Is(got.err, "IC4001") {
			t.Fatalf("error = %v", got.err)
		}
	})

	t.Run("startup_rusak", func(t *testing.T) {
		srv := testServer(t, ServerOptions{}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		bad, _ := EncodeStartupMessage([]Param{{Name: "user", Value: "alice"}})
		// ganti terminator akhir menjadi data tambahan -> ParseStartup menolak
		bad = append(bad, 0)
		binary.BigEndian.PutUint32(bad[:4], uint32(len(bad)))
		writeClient(t, client, bad)
		fields := readError(t, client)
		if fields['C'] != "08P01" {
			t.Fatalf("fields = %v", fields)
		}
		if got := <-res; !errs.Is(got.err, "IC4001") {
			t.Fatalf("error = %v", got.err)
		}
	})

	t.Run("tls_upgrade_gagal", func(t *testing.T) {
		boom := errors.New("tls gagal")
		srv := testServer(t, ServerOptions{
			TLS: func(env.Conn) (env.Conn, []byte, error) { return nil, nil, boom },
		}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		writeClient(t, client, EncodeSSLRequest())
		one := make([]byte, 1)
		if _, err := io.ReadFull(client, one); err != nil || one[0] != 'S' {
			t.Fatalf("respons %q, %v", one, err)
		}
		got := <-res
		if !errs.Is(got.err, "IC4002") || !errors.Is(got.err, boom) {
			t.Fatalf("error = %v", got.err)
		}
	})

	t.Run("tls_upgrade_koneksi_nil", func(t *testing.T) {
		srv := testServer(t, ServerOptions{
			TLS: func(env.Conn) (env.Conn, []byte, error) { return nil, nil, nil },
		}, creds)
		client, server := pipePair()
		defer func() { _ = client.Close(); _ = server.Close() }()
		res := acceptAsync(srv, server)
		writeClient(t, client, EncodeSSLRequest())
		one := make([]byte, 1)
		if _, err := io.ReadFull(client, one); err != nil || one[0] != 'S' {
			t.Fatalf("respons %q, %v", one, err)
		}
		if got := <-res; !errs.Is(got.err, "IC4002") {
			t.Fatalf("error = %v", got.err)
		}
	})
}

func TestServer_validasiKonfigurasi(t *testing.T) {
	creds := testCreds(t, "pw", 11)
	lookup := func(string) (auth.Credentials, bool) { return creds, true }
	cases := []struct {
		name string
		opts ServerOptions
	}{
		{"lookup_nil", ServerOptions{Auth: AuthOptions{Rand: env.NewRand(1)}}},
		{"rand_nil", ServerOptions{Auth: AuthOptions{Lookup: lookup}}},
		{"dummy_iterasi_kecil", ServerOptions{Auth: AuthOptions{Lookup: lookup, Rand: env.NewRand(1), DummyIterations: 1}}},
		{"dummy_iterasi_besar", ServerOptions{Auth: AuthOptions{Lookup: lookup, Rand: env.NewRand(1), DummyIterations: auth.MaxIterations + 1}}},
		{"wajib_cb_tanpa_tls", ServerOptions{Auth: AuthOptions{Lookup: lookup, Rand: env.NewRand(1), RequireChannelBinding: true}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewServer(tc.opts); !errs.Is(err, "IC5002") {
				t.Fatalf("error = %v, mau IC5002", err)
			}
		})
	}
	var nilServer *Server
	if _, err := nilServer.Accept(nil); !errs.Is(err, "IC4002") {
		t.Fatalf("server nil error = %v", err)
	}
	var nilConn *Conn
	if nilConn.User() != "" || nilConn.TLSActive() || len(nilConn.ChannelBinding()) != 0 ||
		nilConn.RemoteAddr() != "" || nilConn.Close() != nil || len(nilConn.Params()) != 0 {
		t.Fatal("Conn nil harus aman")
	}
}

func TestServer_ConnBacaTulisSetelahAuth(t *testing.T) {
	creds := map[string]auth.Credentials{"alice": testCreds(t, "rahasia", 12)}
	srv := testServer(t, ServerOptions{}, creds)
	client, server := pipePair()
	defer func() { _ = client.Close(); _ = server.Close() }()
	res := acceptAsync(srv, server)
	writeClient(t, client, startupPacket(t, Param{Name: "user", Value: "alice"}))
	runSCRAMClient(t, client, "alice", "rahasia", false, nil, 13)
	got := <-res
	if got.err != nil {
		t.Fatal(got.err)
	}
	writeErr := make(chan error, 1)
	go func() { writeErr <- got.conn.WriteMessage(MsgSASL, []byte("uji")) }()
	msg := readMsg(t, client)
	if err := <-writeErr; err != nil {
		t.Fatal(err)
	}
	if msg.Type != MsgSASL || string(msg.Payload) != "uji" {
		t.Fatalf("msg = %+v", msg)
	}
	go func() { writeErr <- got.conn.WriteError(errs.New("IC4002", "putus", nil)) }()
	fields := readError(t, client)
	if err := <-writeErr; err != nil {
		t.Fatal(err)
	}
	if fields['C'] != "08006" {
		t.Fatalf("fields = %v", fields)
	}
}

func TestServer_bacaPesanKlienError(t *testing.T) {
	creds := map[string]auth.Credentials{"alice": testCreds(t, "rahasia", 14)}
	srv := testServer(t, ServerOptions{}, creds)
	client, server := pipePair()
	defer func() { _ = client.Close(); _ = server.Close() }()
	res := acceptAsync(srv, server)
	writeClient(t, client, startupPacket(t, Param{Name: "user", Value: "alice"}))
	_ = readAuth(t, client, AuthCodeSASL)
	// Klien menutup koneksi di tengah autentikasi: Accept harus mengembalikan
	// error I/O, bukan panic.
	_ = client.Close()
	if got := <-res; got.err == nil {
		t.Fatal("Accept harus gagal saat koneksi ditutup")
	}
}
