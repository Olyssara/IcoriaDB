// Package auth menyediakan autentikasi SCRAM-SHA-256 dan SCRAM-SHA-256-PLUS
// (RFC 5802/7677) untuk protokol wire. Semua operasi kripto memakai
// internal/crypto.
package auth

import (
	"bytes"
	"encoding/base64"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

const (
	// MechanismSCRAMSHA256 nama mekanisme SASL tanpa channel binding.
	MechanismSCRAMSHA256 = "SCRAM-SHA-256"
	// MechanismSCRAMSHA256PLUS nama mekanisme SASL dengan channel binding
	// tls-server-end-point.
	MechanismSCRAMSHA256PLUS = "SCRAM-SHA-256-PLUS"
	// ChannelBindingTLSServerEndPoint nama channel binding TLS yang didukung.
	ChannelBindingTLSServerEndPoint = "tls-server-end-point"

	// DefaultIterations jumlah iterasi PBKDF2 default untuk kredensial baru.
	DefaultIterations = 4096
	// MinIterations batas bawah iterasi PBKDF2 yang diterima.
	MinIterations = 4096
	// MaxIterations batas atas iterasi PBKDF2 untuk menolak pesan berbahaya.
	MaxIterations = 10_000_000
	// SaltLen panjang salt yang dibangkitkan untuk kredensial baru.
	SaltLen = 16
	// MinSaltLen panjang salt minimum yang diterima.
	MinSaltLen = 16
	// MaxSaltLen panjang salt maksimum yang diterima.
	MaxSaltLen = 1024

	serverNonceBytes    = 18
	minNonceLen         = 1
	maxNonceLen         = 256
	maxCombinedNonceLen = 2 * maxNonceLen
	maxSCRAMMessageLen  = 8192
)

// Credentials menyimpan verifier SCRAM (tanpa password plaintext). Salt,
// StoredKey, dan ServerKey aman disimpan di kredensial server; jangan pernah
// mencatat nilai ini ke log.
type Credentials struct {
	Salt       []byte
	Iterations int
	StoredKey  [32]byte
	ServerKey  [32]byte
}

// Validate memeriksa batas salt dan iterasi kredensial.
func (c Credentials) Validate() error {
	if len(c.Salt) < MinSaltLen || len(c.Salt) > MaxSaltLen {
		return errs.New("IC5002", "panjang salt SCRAM tidak valid", nil)
	}
	if c.Iterations < MinIterations || c.Iterations > MaxIterations {
		return errs.New("IC5002", "iterasi SCRAM tidak valid", nil)
	}
	return nil
}

func validateSaltIterations(salt []byte, iterations int) error {
	if len(salt) < MinSaltLen || len(salt) > MaxSaltLen {
		return errs.New("IC5002", "panjang salt SCRAM tidak valid", nil)
	}
	if iterations < MinIterations || iterations > MaxIterations {
		return errs.New("IC5002", "iterasi SCRAM tidak valid", nil)
	}
	return nil
}

// DeriveCredentials menurunkan verifier SCRAM-SHA-256 dari password dan salt.
func DeriveCredentials(password string, salt []byte, iterations int) (Credentials, error) {
	var out Credentials
	if err := validateSaltIterations(salt, iterations); err != nil {
		return out, err
	}
	salted, err := crypto.PBKDF2SHA256([]byte(password), salt, iterations, 32)
	if err != nil {
		return out, errs.Wrap(err, "IC5002", "turunan kunci SCRAM")
	}
	clientKey := crypto.HMACSHA256(salted, []byte("Client Key"))
	out.Salt = append([]byte(nil), salt...)
	out.Iterations = iterations
	out.StoredKey = crypto.SHA256(clientKey[:])
	out.ServerKey = crypto.HMACSHA256(salted, []byte("Server Key"))
	zeroBytes(salted)
	zero32(&clientKey)
	return out, nil
}

// NewCredentials membangkitkan salt acak lalu menurunkan verifier SCRAM.
func NewCredentials(password string, iterations int, rnd env.Rand) (Credentials, error) {
	var out Credentials
	if rnd == nil {
		return out, errs.New("IC5002", "SCRAM butuh sumber acak", nil)
	}
	if iterations < MinIterations || iterations > MaxIterations {
		return out, errs.New("IC5002", "iterasi SCRAM tidak valid", nil)
	}
	salt := make([]byte, SaltLen)
	if err := rnd.SecureBytes(salt); err != nil {
		return out, errs.Wrap(err, "IC5002", "acak salt SCRAM")
	}
	return DeriveCredentials(password, salt, iterations)
}

// NewDefaultCredentials membuat kredensial dengan DefaultIterations.
func NewDefaultCredentials(password string, rnd env.Rand) (Credentials, error) {
	return NewCredentials(password, DefaultIterations, rnd)
}

// DummyCredentials membuat verifier acak untuk pengguna yang tidak ada agar
// alur autentikasi tetap seragam dan tidak membocorkan keberadaan pengguna.
func DummyCredentials(iterations int, rnd env.Rand) (Credentials, error) {
	var out Credentials
	if rnd == nil {
		return out, errs.New("IC5002", "SCRAM butuh sumber acak", nil)
	}
	if iterations < MinIterations || iterations > MaxIterations {
		return out, errs.New("IC5002", "iterasi SCRAM tidak valid", nil)
	}
	salt := make([]byte, SaltLen)
	if err := rnd.SecureBytes(salt); err != nil {
		return out, errs.Wrap(err, "IC5002", "acak salt tiruan SCRAM")
	}
	out.Salt = salt
	out.Iterations = iterations
	if err := rnd.SecureBytes(out.StoredKey[:]); err != nil {
		return Credentials{}, errs.Wrap(err, "IC5002", "acak stored key tiruan")
	}
	if err := rnd.SecureBytes(out.ServerKey[:]); err != nil {
		return Credentials{}, errs.Wrap(err, "IC5002", "acak server key tiruan")
	}
	return out, nil
}

// ServerOptions konfigurasi server SCRAM.
type ServerOptions struct {
	// Credentials verifier pengguna yang terautentikasi.
	Credentials Credentials
	// ExpectedUser pengguna dari StartupMessage; bila kosong, nama dari
	// pesan pertama SCRAM dipakai. Bila keduanya ada, nama SCRAM harus cocok.
	ExpectedUser string
	// Rand sumber nonce server; wajib.
	Rand env.Rand
	// ChannelBinding data tls-server-end-point (hash sertifikat DER). Bila
	// kosong, mekanisme -PLUS tidak ditawarkan.
	ChannelBinding []byte
	// RequireChannelBinding menolak mekanisme tanpa channel binding.
	RequireChannelBinding bool
}

type serverState uint8

const (
	serverIdle serverState = iota
	serverFirstSent
	serverDone
)

// Server mesin autentikasi SCRAM satu koneksi. Server tidak aman dipakai
// ulang setelah Continue dipanggil.
type Server struct {
	opts            ServerOptions
	creds           Credentials
	state           serverState
	expectedCbind   []byte
	clientFirstBare string
	serverFirst     string
	combinedNonce   string
	serverNonce     string
	serverNonceSet  bool // khusus pengujian deterministik
}

// NewServer memvalidasi opsi dan membuat server SCRAM.
func NewServer(opts ServerOptions) (*Server, error) {
	if err := opts.Credentials.Validate(); err != nil {
		return nil, err
	}
	if opts.Rand == nil {
		return nil, errs.New("IC5002", "SCRAM butuh sumber acak", nil)
	}
	if opts.RequireChannelBinding && len(opts.ChannelBinding) == 0 {
		return nil, errs.New("IC5002", "channel binding diwajibkan tetapi data tidak tersedia", nil)
	}
	creds := opts.Credentials
	creds.Salt = append([]byte(nil), opts.Credentials.Salt...)
	cb := append([]byte(nil), opts.ChannelBinding...)
	return &Server{
		opts:          opts,
		creds:         creds,
		expectedCbind: cb,
	}, nil
}

// ChannelBindingSupported melaporkan apakah server punya data channel binding
// sehingga dapat menawarkan SCRAM-SHA-256-PLUS.
func (s *Server) ChannelBindingSupported() bool {
	return s != nil && len(s.expectedCbind) > 0
}

// Begin memproses SASLInitialResponse klien dan mengembalikan server-first
// message. Mekanisme harus SCRAM-SHA-256 atau SCRAM-SHA-256-PLUS.
func (s *Server) Begin(mechanism string, initialResponse []byte) (string, error) {
	if s == nil || s.state != serverIdle {
		return "", errs.New("IC4001", "urutan pesan SCRAM tidak valid", nil)
	}
	if len(initialResponse) == 0 || len(initialResponse) > maxSCRAMMessageLen {
		return "", errs.New("IC4001", "pesan pertama SCRAM tidak valid", nil)
	}
	plus := false
	switch mechanism {
	case MechanismSCRAMSHA256:
		if s.opts.RequireChannelBinding {
			return "", errs.New("IC5002", "mekanisme tanpa channel binding ditolak", nil)
		}
	case MechanismSCRAMSHA256PLUS:
		if !s.ChannelBindingSupported() {
			return "", errs.New("IC5002", "channel binding tidak tersedia", nil)
		}
		plus = true
	default:
		return "", errs.New("IC5002", "mekanisme SASL tidak didukung", nil)
	}

	gs2Header, flag, clientFirstBare, err := parseGS2Header(initialResponse)
	if err != nil {
		return "", err
	}
	if plus {
		if flag != "p="+ChannelBindingTLSServerEndPoint {
			return "", errs.New("IC5002", "channel binding PLUS tidak sesuai", nil)
		}
	} else {
		if strings.HasPrefix(flag, "p=") {
			return "", errs.New("IC5002", "mekanisme tidak mendukung channel binding", nil)
		}
		if flag == "y" && s.ChannelBindingSupported() {
			return "", errs.New("IC5002", "downgrade channel binding ditolak", nil)
		}
	}
	attrs, err := parseAttrs(string(clientFirstBare))
	if err != nil {
		return "", err
	}
	if _, mandatory := attrs["m"]; mandatory {
		return "", errs.New("IC5002", "ekstensi wajib SCRAM tidak didukung", nil)
	}
	userAttr, okUser := attrs["n"]
	clientNonce, okNonce := attrs["r"]
	if !okUser || !okNonce || !validNonce(clientNonce) {
		return "", errs.New("IC4001", "pesan pertama SCRAM tidak lengkap", nil)
	}
	username, err := unescapeSASLName(userAttr)
	if err != nil || !utf8.ValidString(username) {
		return "", errs.New("IC4001", "nama pengguna SCRAM tidak valid", nil)
	}
	// node-postgres memakai n=* seperti libpq memakai n= kosong. Verifier
	// tetap milik user StartupMessage dan clientFirstBare tetap utuh.
	if username != "" && username != "*" && s.opts.ExpectedUser != "" && username != s.opts.ExpectedUser {
		return "", errs.New("IC5002", "nama pengguna SCRAM tidak cocok", nil)
	}

	cbData := []byte(nil)
	if plus {
		cbData = s.expectedCbind
	}
	expected := make([]byte, 0, len(gs2Header)+len(cbData))
	expected = append(expected, gs2Header...)
	expected = append(expected, cbData...)

	serverNonce := ""
	if s.serverNonceSet {
		serverNonce = s.serverNonce
	} else {
		var raw [serverNonceBytes]byte
		if err := s.opts.Rand.SecureBytes(raw[:]); err != nil {
			return "", errs.Wrap(err, "IC5002", "acak nonce server SCRAM")
		}
		serverNonce = base64.RawStdEncoding.EncodeToString(raw[:])
	}
	if !validNonce(serverNonce) {
		return "", errs.New("IC5002", "nonce server SCRAM tidak valid", nil)
	}
	combined := clientNonce + serverNonce
	if len(combined) > maxCombinedNonceLen {
		return "", errs.New("IC4001", "nonce gabungan terlalu panjang", nil)
	}
	serverFirst := "r=" + combined +
		",s=" + base64.StdEncoding.EncodeToString(s.creds.Salt) +
		",i=" + strconv.Itoa(s.creds.Iterations)

	s.expectedCbind = expected
	s.clientFirstBare = string(clientFirstBare)
	s.serverFirst = serverFirst
	s.combinedNonce = combined
	s.state = serverFirstSent
	return serverFirst, nil
}

// Continue memproses client-final-message dan mengembalikan server-final
// message berisi tanda tangan server. Proof yang salah menghasilkan IC5001.
func (s *Server) Continue(clientFinal []byte) (string, error) {
	if s == nil || s.state != serverFirstSent {
		return "", errs.New("IC4001", "urutan pesan SCRAM tidak valid", nil)
	}
	if len(clientFinal) == 0 || len(clientFinal) > maxSCRAMMessageLen {
		return "", errs.New("IC4001", "pesan akhir SCRAM tidak valid", nil)
	}
	cbind, nonce, proof, withoutProof, err := parseClientFinal(clientFinal)
	if err != nil {
		return "", err
	}
	if !crypto.ConstantTimeEqual(cbind, s.expectedCbind) {
		return "", errs.New("IC5002", "channel binding client tidak cocok", nil)
	}
	if nonce != s.combinedNonce {
		return "", errs.New("IC5002", "nonce client tidak cocok", nil)
	}
	authMessage := s.clientFirstBare + "," + s.serverFirst + "," + withoutProof
	sig := crypto.HMACSHA256(s.creds.StoredKey[:], []byte(authMessage))
	var proofArr [32]byte
	copy(proofArr[:], proof)
	clientKey := crypto.XOR32(proofArr, sig)
	stored := crypto.SHA256(clientKey[:])
	if !crypto.ConstantTimeEqual(stored[:], s.creds.StoredKey[:]) {
		zero32(&clientKey)
		return "", errs.New("IC5001", "", nil)
	}
	serverSig := crypto.HMACSHA256(s.creds.ServerKey[:], []byte(authMessage))
	zero32(&clientKey)
	s.state = serverDone
	return "v=" + base64.StdEncoding.EncodeToString(serverSig[:]), nil
}

// parseGS2Header memisahkan GS2 header, flag, dan client-first-message-bare.
func parseGS2Header(msg []byte) (header []byte, flag string, rest []byte, err error) {
	i1 := bytes.IndexByte(msg, ',')
	if i1 <= 0 {
		return nil, "", nil, errs.New("IC4001", "header GS2 tidak valid", nil)
	}
	i2Rel := bytes.IndexByte(msg[i1+1:], ',')
	if i2Rel < 0 {
		return nil, "", nil, errs.New("IC4001", "header GS2 tidak valid", nil)
	}
	i2 := i1 + 1 + i2Rel
	flag = string(msg[:i1])
	authzid := string(msg[i1+1 : i2])
	if authzid != "" {
		return nil, "", nil, errs.New("IC5002", "authzid SCRAM tidak didukung", nil)
	}
	switch flag {
	case "n", "y":
	case "p=" + ChannelBindingTLSServerEndPoint:
	default:
		return nil, "", nil, errs.New("IC4001", "header GS2 tidak valid", nil)
	}
	if i2+1 >= len(msg) {
		return nil, "", nil, errs.New("IC4001", "pesan pertama SCRAM kosong", nil)
	}
	return append([]byte(nil), msg[:i2+1]...), flag, msg[i2+1:], nil
}

func validAttrKey(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func parseAttrs(raw string) (map[string]string, error) {
	if len(raw) == 0 || len(raw) > maxSCRAMMessageLen {
		return nil, errs.New("IC4001", "atribut SCRAM tidak valid", nil)
	}
	parts := strings.Split(raw, ",")
	attrs := make(map[string]string, len(parts))
	for _, part := range parts {
		if len(part) < 2 || part[1] != '=' || !validAttrKey(part[0]) {
			return nil, errs.New("IC4001", "atribut SCRAM tidak valid", nil)
		}
		key := part[:1]
		if _, dup := attrs[key]; dup {
			return nil, errs.New("IC4001", "atribut SCRAM ganda", nil)
		}
		attrs[key] = part[2:]
	}
	return attrs, nil
}

func parseClientFinal(msg []byte) (cbind []byte, nonce string, proof []byte, withoutProof string, err error) {
	s := string(msg)
	parts := strings.Split(s, ",")
	if len(parts) < 3 {
		return nil, "", nil, "", errs.New("IC4001", "pesan akhir SCRAM tidak lengkap", nil)
	}
	last := parts[len(parts)-1]
	if !strings.HasPrefix(last, "p=") {
		return nil, "", nil, "", errs.New("IC4001", "proof SCRAM harus di akhir", nil)
	}
	withoutProof = strings.Join(parts[:len(parts)-1], ",")
	attrs, err := parseAttrs(withoutProof)
	if err != nil {
		return nil, "", nil, "", err
	}
	if _, dupP := attrs["p"]; dupP {
		return nil, "", nil, "", errs.New("IC4001", "atribut proof SCRAM ganda", nil)
	}
	if _, mandatory := attrs["m"]; mandatory {
		return nil, "", nil, "", errs.New("IC5002", "ekstensi wajib SCRAM tidak didukung", nil)
	}
	cAttr, okC := attrs["c"]
	rAttr, okR := attrs["r"]
	if !okC || !okR || rAttr == "" || cAttr == "" {
		return nil, "", nil, "", errs.New("IC4001", "pesan akhir SCRAM tidak lengkap", nil)
	}
	cbind, err = base64.StdEncoding.DecodeString(cAttr)
	if err != nil {
		return nil, "", nil, "", errs.New("IC4001", "channel binding SCRAM tidak valid", nil)
	}
	proof, err = base64.StdEncoding.DecodeString(last[2:])
	if err != nil || len(proof) != 32 {
		return nil, "", nil, "", errs.New("IC4001", "proof SCRAM tidak valid", nil)
	}
	return cbind, rAttr, proof, withoutProof, nil
}

func validNonce(n string) bool {
	return validNonceChars(n, minNonceLen, maxNonceLen)
}

func validCombinedNonce(n string) bool {
	return validNonceChars(n, minNonceLen, maxCombinedNonceLen)
}

func validNonceChars(n string, minLen, maxLen int) bool {
	if len(n) < minLen || len(n) > maxLen {
		return false
	}
	for i := 0; i < len(n); i++ {
		c := n[i]
		if c < 0x21 || c > 0x7e || c == ',' {
			return false
		}
	}
	return true
}

func unescapeSASLName(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '=' {
			b.WriteByte(s[i])
			continue
		}
		if i+2 >= len(s) {
			return "", errs.New("IC4001", "escape nama pengguna SCRAM tidak valid", nil)
		}
		switch s[i+1 : i+3] {
		case "2C":
			b.WriteByte(',')
		case "3D":
			b.WriteByte('=')
		default:
			return "", errs.New("IC4001", "escape nama pengguna SCRAM tidak valid", nil)
		}
		i += 2
	}
	return b.String(), nil
}

func escapeSASLName(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ',':
			b.WriteString("=2C")
		case '=':
			b.WriteString("=3D")
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func zero32(b *[32]byte) {
	for i := range b {
		b[i] = 0
	}
}
