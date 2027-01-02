package auth

import (
	"bytes"
	"encoding/base64"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

func testCredentials(t *testing.T, password string) Credentials {
	t.Helper()
	creds, err := NewDefaultCredentials(password, env.NewRand(7))
	if err != nil {
		t.Fatal(err)
	}
	return creds
}

func completeSCRAM(t *testing.T, server *Server, client *Client, plus bool) (string, error) {
	t.Helper()
	mechanism, initial, err := client.FirstMessage(plus)
	if err != nil {
		t.Fatalf("FirstMessage: %v", err)
	}
	serverFirst, err := server.Begin(mechanism, initial)
	if err != nil {
		return "", err
	}
	clientFinal, err := client.HandleServerFirst(serverFirst)
	if err != nil {
		t.Fatalf("HandleServerFirst: %v", err)
	}
	serverFinal, err := server.Continue(clientFinal)
	if err != nil {
		return "", err
	}
	if err := client.VerifyServerFinal(serverFinal); err != nil {
		return "", err
	}
	return serverFinal, nil
}

func TestSCRAM_rfc7677_vektorUji(t *testing.T) {
	salt, err := base64.StdEncoding.DecodeString("W22ZaJ0SNY7soEsUEjb6gQ==")
	if err != nil {
		t.Fatal(err)
	}
	creds, err := DeriveCredentials("pencil", salt, 4096)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(ServerOptions{
		Credentials:  creds,
		ExpectedUser: "user",
		Rand:         env.NewRand(1),
	})
	if err != nil {
		t.Fatal(err)
	}
	s.serverNonce = "%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0"
	s.serverNonceSet = true

	serverFirst, err := s.Begin(MechanismSCRAMSHA256, []byte("n,,n=user,r=rOprNGfwEbeRWgbNEkqO"))
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	wantFirst := "r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096"
	if serverFirst != wantFirst {
		t.Fatalf("server-first = %q, mau %q", serverFirst, wantFirst)
	}
	clientFinal := "c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,p=dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ="
	serverFinal, err := s.Continue([]byte(clientFinal))
	if err != nil {
		t.Fatalf("Continue: %v", err)
	}
	wantFinal := "v=6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4="
	if serverFinal != wantFinal {
		t.Fatalf("server-final = %q, mau %q", serverFinal, wantFinal)
	}
	if _, err := s.Continue([]byte(clientFinal)); !errs.Is(err, "IC4001") {
		t.Fatalf("Continue kedua harus IC4001, dapat %v", err)
	}
}

func TestSCRAM_roundtripNonPlusDanPlus(t *testing.T) {
	creds := testCredentials(t, "rahasia-uji")
	cb := []byte("channel-binding-tls-server-end-point")

	t.Run("non-plus", func(t *testing.T) {
		s, err := NewServer(ServerOptions{
			Credentials:  creds,
			ExpectedUser: "alice",
			Rand:         env.NewRand(11),
		})
		if err != nil {
			t.Fatal(err)
		}
		c, err := NewClient(ClientOptions{
			Username: "alice",
			Password: "rahasia-uji",
			Rand:     env.NewRand(12),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := completeSCRAM(t, s, c, false); err != nil {
			t.Fatalf("roundtrip non-plus: %v", err)
		}
	})

	t.Run("plus", func(t *testing.T) {
		s, err := NewServer(ServerOptions{
			Credentials:           creds,
			ExpectedUser:          "alice",
			Rand:                  env.NewRand(13),
			ChannelBinding:        cb,
			RequireChannelBinding: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !s.ChannelBindingSupported() {
			t.Fatal("server PLUS harus melaporkan channel binding")
		}
		c, err := NewClient(ClientOptions{
			Username:       "alice",
			Password:       "rahasia-uji",
			Rand:           env.NewRand(14),
			ChannelBinding: cb,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := completeSCRAM(t, s, c, true); err != nil {
			t.Fatalf("roundtrip plus: %v", err)
		}
	})

	t.Run("username kosong_seperti_libpq", func(t *testing.T) {
		s, err := NewServer(ServerOptions{
			Credentials:  creds,
			ExpectedUser: "alice",
			Rand:         env.NewRand(15),
		})
		if err != nil {
			t.Fatal(err)
		}
		c, err := NewClient(ClientOptions{
			Username: "",
			Password: "rahasia-uji",
			Rand:     env.NewRand(16),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := completeSCRAM(t, s, c, false); err != nil {
			t.Fatalf("username kosong: %v", err)
		}
	})

	t.Run("username_escape", func(t *testing.T) {
		credsEsc, err := NewDefaultCredentials("pw", env.NewRand(17))
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewServer(ServerOptions{
			Credentials:  credsEsc,
			ExpectedUser: "a,b=c",
			Rand:         env.NewRand(18),
		})
		if err != nil {
			t.Fatal(err)
		}
		c, err := NewClient(ClientOptions{
			Username: "a,b=c",
			Password: "pw",
			Rand:     env.NewRand(19),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := completeSCRAM(t, s, c, false); err != nil {
			t.Fatalf("username escape: %v", err)
		}
	})
}

func TestSCRAM_penandaBintang_tetapMemeriksaProof(t *testing.T) {
	creds := testCredentials(t, "benar")
	for _, tc := range []struct {
		password string
		valid    bool
	}{{"benar", true}, {"salah", false}} {
		s, err := NewServer(ServerOptions{Credentials: creds, ExpectedUser: "alice", Rand: env.NewRand(20)})
		if err != nil {
			t.Fatal(err)
		}
		c, err := NewClient(ClientOptions{Username: "*", Password: tc.password, Rand: env.NewRand(21)})
		if err != nil {
			t.Fatal(err)
		}
		_, err = completeSCRAM(t, s, c, false)
		if (tc.valid && err != nil) || (!tc.valid && !errs.Is(err, "IC5001")) {
			t.Fatalf("valid=%t: %v", tc.valid, err)
		}
	}
}

func TestSCRAM_penolakanKredensialDanChannelBinding(t *testing.T) {
	creds := testCredentials(t, "benar")
	cb := []byte("cb-server")

	t.Run("password_salah", func(t *testing.T) {
		s, err := NewServer(ServerOptions{Credentials: creds, ExpectedUser: "alice", Rand: env.NewRand(20)})
		if err != nil {
			t.Fatal(err)
		}
		c, err := NewClient(ClientOptions{Username: "alice", Password: "salah", Rand: env.NewRand(21)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := completeSCRAM(t, s, c, false); !errs.Is(err, "IC5001") {
			t.Fatalf("password salah harus IC5001, dapat %v", err)
		}
	})

	t.Run("channel_binding_klien_salah", func(t *testing.T) {
		s, err := NewServer(ServerOptions{
			Credentials: creds, ExpectedUser: "alice", Rand: env.NewRand(22), ChannelBinding: cb,
		})
		if err != nil {
			t.Fatal(err)
		}
		c, err := NewClient(ClientOptions{
			Username: "alice", Password: "benar", Rand: env.NewRand(23), ChannelBinding: []byte("cb-lain"),
		})
		if err != nil {
			t.Fatal(err)
		}
		mechanism, initial, err := c.FirstMessage(true)
		if err != nil {
			t.Fatal(err)
		}
		sf, err := s.Begin(mechanism, initial)
		if err != nil {
			t.Fatal(err)
		}
		cf, err := c.HandleServerFirst(sf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Continue(cf); !errs.Is(err, "IC5002") {
			t.Fatalf("channel binding salah harus IC5002, dapat %v", err)
		}
	})

	t.Run("downgrade_y_ditolak_saat_server_plus", func(t *testing.T) {
		s, err := NewServer(ServerOptions{
			Credentials: creds, ExpectedUser: "alice", Rand: env.NewRand(24), ChannelBinding: cb,
		})
		if err != nil {
			t.Fatal(err)
		}
		c, err := NewClient(ClientOptions{
			Username: "alice", Password: "benar", Rand: env.NewRand(25), ChannelBinding: cb,
		})
		if err != nil {
			t.Fatal(err)
		}
		mechanism, initial, err := c.FirstMessage(false)
		if err != nil {
			t.Fatal(err)
		}
		if mechanism != MechanismSCRAMSHA256 || !bytes.HasPrefix(initial, []byte("y,,")) {
			t.Fatalf("mekanisme=%q initial=%q", mechanism, initial)
		}
		if _, err := s.Begin(mechanism, initial); !errs.Is(err, "IC5002") {
			t.Fatalf("downgrade y harus IC5002, dapat %v", err)
		}
	})

	t.Run("y_diterima_saat_server_tanpa_cb", func(t *testing.T) {
		s, err := NewServer(ServerOptions{Credentials: creds, ExpectedUser: "alice", Rand: env.NewRand(26)})
		if err != nil {
			t.Fatal(err)
		}
		c, err := NewClient(ClientOptions{
			Username: "alice", Password: "benar", Rand: env.NewRand(27), ChannelBinding: cb,
		})
		if err != nil {
			t.Fatal(err)
		}
		mechanism, initial, err := c.FirstMessage(false)
		if err != nil {
			t.Fatal(err)
		}
		sf, err := s.Begin(mechanism, initial)
		if err != nil {
			t.Fatal(err)
		}
		cf, err := c.HandleServerFirst(sf)
		if err != nil {
			t.Fatal(err)
		}
		serverFinal, err := s.Continue(cf)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.VerifyServerFinal(serverFinal); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("require_channel_binding_menolak_non_plus", func(t *testing.T) {
		s, err := NewServer(ServerOptions{
			Credentials: creds, ExpectedUser: "alice", Rand: env.NewRand(28),
			ChannelBinding: cb, RequireChannelBinding: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		c, err := NewClient(ClientOptions{Username: "alice", Password: "benar", Rand: env.NewRand(29)})
		if err != nil {
			t.Fatal(err)
		}
		mechanism, initial, err := c.FirstMessage(false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Begin(mechanism, initial); !errs.Is(err, "IC5002") {
			t.Fatalf("require CB harus IC5002, dapat %v", err)
		}
	})

	t.Run("username_beda_ditolak", func(t *testing.T) {
		s, err := NewServer(ServerOptions{Credentials: creds, ExpectedUser: "alice", Rand: env.NewRand(30)})
		if err != nil {
			t.Fatal(err)
		}
		c, err := NewClient(ClientOptions{Username: "bob", Password: "benar", Rand: env.NewRand(31)})
		if err != nil {
			t.Fatal(err)
		}
		mechanism, initial, err := c.FirstMessage(false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Begin(mechanism, initial); !errs.Is(err, "IC5002") {
			t.Fatalf("username beda harus IC5002, dapat %v", err)
		}
	})

	t.Run("plus_tanpa_data_server_dan_mekanisme_asing", func(t *testing.T) {
		s, err := NewServer(ServerOptions{Credentials: creds, Rand: env.NewRand(32)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Begin(MechanismSCRAMSHA256PLUS, []byte("p=tls-server-end-point,,n=alice,r=abc")); !errs.Is(err, "IC5002") {
			t.Fatalf("PLUS tanpa CB harus IC5002, dapat %v", err)
		}
		if _, err := s.Begin("PLAIN", []byte("x")); !errs.Is(err, "IC5002") {
			t.Fatalf("mekanisme asing harus IC5002, dapat %v", err)
		}
		if _, err := s.Continue([]byte("c=biws,r=abc,p=AAAA")); !errs.Is(err, "IC4001") {
			t.Fatalf("Continue sebelum Begin harus IC4001, dapat %v", err)
		}
	})
}

func TestSCRAM_pesanTidakValidDitolak(t *testing.T) {
	creds := testCredentials(t, "pw")
	badFirst := [][]byte{
		nil,
		[]byte("tanpa-koma"),
		[]byte("x,,n=user,r=abc"),
		[]byte("n,a=user,n=user,r=abc"),
		[]byte("p=tls-server-end-point,a=x,n=user,r=abc"),
		[]byte("n,,r=abc"),
		[]byte("n,,n=user"),
		[]byte("n,,n=user,r="),
		[]byte("n,,n=user,r=a,b"),
		[]byte("n,,n=user,r=abc,n=user"),
		[]byte("n,,m=ext,n=user,r=abc"),
		[]byte("n,,n=bad=41,r=abc"),
		[]byte("n,,n=user,r=bad\x00nonce"),
	}
	for _, initial := range badFirst {
		s, err := NewServer(ServerOptions{Credentials: creds, ExpectedUser: "user", Rand: env.NewRand(33)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Begin(MechanismSCRAMSHA256, initial); err == nil {
			t.Fatalf("initial %q harus ditolak", initial)
		} else if !errs.Is(err, "IC4001") && !errs.Is(err, "IC5002") {
			t.Fatalf("initial %q error %v bukan IC4001/IC5002", initial, err)
		}
	}

	// Continue dengan bentuk akhir yang rusak.
	malformedFinal := [][]byte{
		nil,
		[]byte("c=biws"),
		[]byte("c=biws,r=abc"),
		[]byte("c=biws,r=abc,p=!!!"),
		[]byte("c=biws,r=abc,p=AAAA,p=BBBB"),
		[]byte("c=biws,r=abc,p=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="),
	}
	for _, final := range malformedFinal {
		s, err := NewServer(ServerOptions{Credentials: creds, ExpectedUser: "user", Rand: env.NewRand(34)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Begin(MechanismSCRAMSHA256, []byte("n,,n=user,r=clientnonce")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Continue(final); err == nil {
			t.Fatalf("final %q harus ditolak", final)
		}
	}
}

func TestSCRAM_clientMenolakServerTidakValid(t *testing.T) {
	creds := testCredentials(t, "pw")
	c, err := NewClient(ClientOptions{Username: "user", Password: "pw", Rand: env.NewRand(40)})
	if err != nil {
		t.Fatal(err)
	}
	mechanism, initial, err := c.FirstMessage(false)
	if err != nil || mechanism != MechanismSCRAMSHA256 || !bytes.HasPrefix(initial, []byte("n,,")) {
		t.Fatalf("FirstMessage: %q %q %v", mechanism, initial, err)
	}
	badServerFirst := []string{
		"r=short,s=AAAA,i=4096",
		"r=" + c.opts.ClientNonce + ",s=W22ZaJ0SNY7soEsUEjb6gQ==,i=1",
		"r=" + c.opts.ClientNonce + ",s=W22ZaJ0SNY7soEsUEjb6gQ==,i=999999999",
		"r=" + c.opts.ClientNonce + ",s=!!!,i=4096",
		"r=" + c.opts.ClientNonce + ",s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096,m=ext",
	}
	for _, sf := range badServerFirst {
		if _, err := c.HandleServerFirst(sf); err == nil {
			t.Fatalf("server-first %q harus ditolak", sf)
		}
	}

	c2, err := NewClient(ClientOptions{Username: "user", Password: "pw", Rand: env.NewRand(41)})
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(ServerOptions{Credentials: creds, ExpectedUser: "user", Rand: env.NewRand(42)})
	if err != nil {
		t.Fatal(err)
	}
	_, initial2, err := c2.FirstMessage(false)
	if err != nil {
		t.Fatal(err)
	}
	sf, err := s.Begin(MechanismSCRAMSHA256, initial2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c2.HandleServerFirst(sf); err != nil {
		t.Fatal(err)
	}
	wrong := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	if err := c2.VerifyServerFinal("v=" + wrong); !errs.Is(err, "IC5002") {
		t.Fatalf("tanda tangan server salah harus IC5002, dapat %v", err)
	}
}

func TestSCRAM_kredensialDanOpsiValidasi(t *testing.T) {
	if _, err := NewDefaultCredentials("pw", nil); !errs.Is(err, "IC5002") {
		t.Fatalf("rnd nil harus IC5002, dapat %v", err)
	}
	if _, err := NewCredentials("pw", MinIterations-1, env.NewRand(1)); !errs.Is(err, "IC5002") {
		t.Fatalf("iterasi kecil harus IC5002, dapat %v", err)
	}
	shortSalt := make([]byte, MinSaltLen-1)
	if _, err := DeriveCredentials("pw", shortSalt, DefaultIterations); !errs.Is(err, "IC5002") {
		t.Fatalf("salt pendek harus IC5002, dapat %v", err)
	}
	bad := Credentials{Salt: make([]byte, 16), Iterations: 1}
	if err := bad.Validate(); !errs.Is(err, "IC5002") {
		t.Fatalf("Validate iterasi buruk harus IC5002, dapat %v", err)
	}
	if _, err := NewServer(ServerOptions{Credentials: bad, Rand: env.NewRand(1)}); !errs.Is(err, "IC5002") {
		t.Fatalf("NewServer kredensial buruk harus IC5002, dapat %v", err)
	}
	good := testCredentials(t, "pw")
	if _, err := NewServer(ServerOptions{Credentials: good, Rand: nil}); !errs.Is(err, "IC5002") {
		t.Fatalf("NewServer tanpa rand harus IC5002, dapat %v", err)
	}
	if _, err := NewServer(ServerOptions{
		Credentials: good, Rand: env.NewRand(1), RequireChannelBinding: true,
	}); !errs.Is(err, "IC5002") {
		t.Fatalf("require CB tanpa data harus IC5002, dapat %v", err)
	}
	if _, err := NewClient(ClientOptions{Username: "u", Password: "p", ClientNonce: "bad,nonce"}); !errs.Is(err, "IC4001") {
		t.Fatalf("nonce klien tidak valid harus IC4001, dapat %v", err)
	}
	c, err := NewClient(ClientOptions{Username: "u", Password: "p", ClientNonce: "nonce-ok"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.FirstMessage(true); !errs.Is(err, "IC5002") {
		t.Fatalf("PLUS tanpa data klien harus IC5002, dapat %v", err)
	}
	d1, err := DummyCredentials(DefaultIterations, env.NewRand(5))
	if err != nil || d1.Validate() != nil {
		t.Fatalf("DummyCredentials: %v %v", d1, err)
	}
	if bytes.Equal(d1.StoredKey[:], good.StoredKey[:]) {
		t.Fatal("kredensial tiruan tidak boleh sama dengan asli")
	}
}

func TestSCRAM_escapeUnescape(t *testing.T) {
	cases := []struct {
		raw     string
		escaped string
	}{
		{"alice", "alice"},
		{"a,b=c", "a=2Cb=3Dc"},
		{",=", "=2C=3D"},
	}
	for _, tc := range cases {
		if got := escapeSASLName(tc.raw); got != tc.escaped {
			t.Fatalf("escape(%q) = %q, mau %q", tc.raw, got, tc.escaped)
		}
		got, err := unescapeSASLName(tc.escaped)
		if err != nil || got != tc.raw {
			t.Fatalf("unescape(%q) = %q, %v; mau %q", tc.escaped, got, err, tc.raw)
		}
	}
	if _, err := unescapeSASLName("bad=ZZ"); err == nil {
		t.Fatal("escape asing harus error")
	}
}

// FuzzAuth_scramServer memastikan pemroses pesan SCRAM tidak pernah panic
// untuk input acak dan hanya menerima pesan yang valid.
func FuzzAuth_scramServer(f *testing.F) {
	creds, err := NewDefaultCredentials("pencil", env.NewRand(1))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(byte(0), []byte("n,,n=user,r=rOprNGfwEbeRWgbNEkqO"),
		[]byte("c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,p=dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ="))
	f.Add(byte(1), []byte("p=tls-server-end-point,,n=user,r=abc"), []byte("c=biws,r=abc"))
	f.Add(byte(0), []byte("rusak"), []byte("rusak"))
	f.Fuzz(func(t *testing.T, selector byte, initial, final []byte) {
		s, err := NewServer(ServerOptions{
			Credentials:    creds,
			ExpectedUser:   "user",
			Rand:           env.NewRand(uint64(selector) + 1),
			ChannelBinding: []byte("cb"),
		})
		if err != nil {
			t.Fatal(err)
		}
		mechanism := MechanismSCRAMSHA256
		if selector%2 == 1 {
			mechanism = MechanismSCRAMSHA256PLUS
		}
		serverFirst, err := s.Begin(mechanism, initial)
		if err != nil {
			return
		}
		if serverFirst == "" {
			t.Fatal("server-first kosong pada Begin sukses")
		}
		if serverFinal, err := s.Continue(final); err == nil && serverFinal == "" {
			t.Fatal("server-final kosong pada Continue sukses")
		}
	})
}
