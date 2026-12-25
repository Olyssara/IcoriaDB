package auth

import (
	"encoding/base64"
	"strconv"
	"strings"

	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// ClientOptions konfigurasi klien SCRAM-SHA-256.
type ClientOptions struct {
	Username string
	Password string
	// ClientNonce opsional; bila kosong dibangkitkan dari Rand.
	ClientNonce string
	Rand        env.Rand
	// ChannelBinding data tls-server-end-point untuk -PLUS.
	ChannelBinding []byte
}

type clientState uint8

const (
	clientIdle clientState = iota
	clientFirstSent
	clientServerFirstProcessed
	clientDone
)

// Client mesin klien SCRAM satu sesi untuk pengujian dan klien internal.
type Client struct {
	opts            ClientOptions
	state           clientState
	plus            bool
	gs2Header       string
	clientFirstBare string
	serverFirst     string
	combinedNonce   string
	clientKey       [32]byte
	serverKey       [32]byte
	authMessage     string
}

// NewClient memvalidasi opsi dan membuat klien SCRAM.
func NewClient(opts ClientOptions) (*Client, error) {
	if opts.ClientNonce == "" {
		if opts.Rand == nil {
			return nil, errs.New("IC5002", "nonce klien SCRAM tidak tersedia", nil)
		}
		var raw [serverNonceBytes]byte
		if err := opts.Rand.SecureBytes(raw[:]); err != nil {
			return nil, errs.Wrap(err, "IC5002", "acak nonce klien SCRAM")
		}
		opts.ClientNonce = base64.RawStdEncoding.EncodeToString(raw[:])
	}
	if !validNonce(opts.ClientNonce) {
		return nil, errs.New("IC4001", "nonce klien SCRAM tidak valid", nil)
	}
	opts.ChannelBinding = append([]byte(nil), opts.ChannelBinding...)
	return &Client{opts: opts}, nil
}

// FirstMessage menghasilkan nama mekanisme dan SASLInitialResponse untuk
// server. plus hanya boleh true bila ChannelBinding tersedia.
func (c *Client) FirstMessage(plus bool) (string, []byte, error) {
	if c == nil || c.state != clientIdle {
		return "", nil, errs.New("IC4001", "urutan pesan SCRAM tidak valid", nil)
	}
	mechanism := MechanismSCRAMSHA256
	switch {
	case plus:
		if len(c.opts.ChannelBinding) == 0 {
			return "", nil, errs.New("IC5002", "channel binding PLUS tanpa data", nil)
		}
		mechanism = MechanismSCRAMSHA256PLUS
		c.gs2Header = "p=" + ChannelBindingTLSServerEndPoint + ",,"
	case len(c.opts.ChannelBinding) > 0:
		// Klien mendukung channel binding tetapi memilih mekanisme non-PLUS.
		c.gs2Header = "y,,"
	default:
		c.gs2Header = "n,,"
	}
	c.plus = plus
	c.clientFirstBare = "n=" + escapeSASLName(c.opts.Username) + ",r=" + c.opts.ClientNonce
	initial := make([]byte, 0, len(c.gs2Header)+len(c.clientFirstBare))
	initial = append(initial, c.gs2Header...)
	initial = append(initial, c.clientFirstBare...)
	c.state = clientFirstSent
	return mechanism, initial, nil
}

// HandleServerFirst memproses server-first-message dan mengembalikan
// client-final-message.
func (c *Client) HandleServerFirst(serverFirst string) ([]byte, error) {
	if c == nil || c.state != clientFirstSent || len(serverFirst) > maxSCRAMMessageLen {
		return nil, errs.New("IC4001", "urutan pesan SCRAM tidak valid", nil)
	}
	attrs, err := parseAttrs(serverFirst)
	if err != nil {
		return nil, err
	}
	if _, mandatory := attrs["m"]; mandatory {
		return nil, errs.New("IC5002", "ekstensi wajib SCRAM tidak didukung", nil)
	}
	combined, okR := attrs["r"]
	saltAttr, okS := attrs["s"]
	iterAttr, okI := attrs["i"]
	if !okR || !okS || !okI || !validCombinedNonce(combined) {
		return nil, errs.New("IC4001", "server-first SCRAM tidak valid", nil)
	}
	if !strings.HasPrefix(combined, c.opts.ClientNonce) || len(combined) <= len(c.opts.ClientNonce) {
		return nil, errs.New("IC5002", "nonce server SCRAM tidak valid", nil)
	}
	salt, err := base64.StdEncoding.DecodeString(saltAttr)
	if err != nil {
		return nil, errs.New("IC4001", "salt server SCRAM tidak valid", nil)
	}
	iterations, err := strconv.Atoi(iterAttr)
	if err != nil {
		return nil, errs.New("IC4001", "iterasi server SCRAM tidak valid", nil)
	}
	if err := validateSaltIterations(salt, iterations); err != nil {
		return nil, err
	}
	salted, err := crypto.PBKDF2SHA256([]byte(c.opts.Password), salt, iterations, 32)
	if err != nil {
		return nil, errs.Wrap(err, "IC5002", "turunan kunci klien SCRAM")
	}
	clientKey := crypto.HMACSHA256(salted, []byte("Client Key"))
	storedKey := crypto.SHA256(clientKey[:])
	serverKey := crypto.HMACSHA256(salted, []byte("Server Key"))
	zeroBytes(salted)
	c.clientKey = clientKey
	c.serverKey = serverKey
	zero32(&clientKey)

	cb := []byte(c.gs2Header)
	if c.plus {
		cb = append(cb, c.opts.ChannelBinding...)
	}
	withoutProof := "c=" + base64.StdEncoding.EncodeToString(cb) + ",r=" + combined
	authMessage := c.clientFirstBare + "," + serverFirst + "," + withoutProof
	sig := crypto.HMACSHA256(storedKey[:], []byte(authMessage))
	proof := crypto.XOR32(c.clientKey, sig)
	clientFinal := withoutProof + ",p=" + base64.StdEncoding.EncodeToString(proof[:])
	c.authMessage = authMessage
	c.state = clientServerFirstProcessed
	return []byte(clientFinal), nil
}

// VerifyServerFinal memvalidasi server-final-message sehingga server tidak
// dapat dipalsukan; server yang gagal diverifikasi mengembalikan IC5002.
func (c *Client) VerifyServerFinal(serverFinal string) error {
	if c == nil || c.state != clientServerFirstProcessed || len(serverFinal) > maxSCRAMMessageLen {
		return errs.New("IC4001", "urutan pesan SCRAM tidak valid", nil)
	}
	defer func() {
		zero32(&c.clientKey)
		zero32(&c.serverKey)
		c.state = clientDone
	}()
	attrs, err := parseAttrs(serverFinal)
	if err != nil {
		return err
	}
	if _, mandatory := attrs["m"]; mandatory {
		return errs.New("IC5002", "ekstensi wajib SCRAM tidak didukung", nil)
	}
	vAttr, ok := attrs["v"]
	if !ok {
		return errs.New("IC4001", "server-final SCRAM tidak lengkap", nil)
	}
	got, err := base64.StdEncoding.DecodeString(vAttr)
	if err != nil || len(got) != 32 {
		return errs.New("IC4001", "tanda tangan server SCRAM tidak valid", nil)
	}
	want := crypto.HMACSHA256(c.serverKey[:], []byte(c.authMessage))
	if !crypto.ConstantTimeEqual(got, want[:]) {
		return errs.New("IC5002", "tanda tangan server SCRAM tidak cocok", nil)
	}
	return nil
}
