package pg

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/Olyssara/IcoriaDB/internal/auth"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

const maxPreliminaryRequests = 4

// TLSUpgradeFunc meng-upgrade koneksi setelah server menjawab 'S' pada
// SSLRequest. Fungsi harus mengembalikan koneksi terbungkus TLS dan hash
// tls-server-end-point sertifikat server (RFC 5929) untuk SCRAM-PLUS; hash
// kosong berarti PLUS tidak ditawarkan.
type TLSUpgradeFunc func(env.Conn) (env.Conn, []byte, error)

// LookupFunc mengambil verifier SCRAM untuk nama pengguna. found=false
// memicu verifier tiruan agar alur autentikasi dan waktu respons seragam.
type LookupFunc func(user string) (creds auth.Credentials, found bool)

// AuthOptions konfigurasi autentikasi SCRAM server.
type AuthOptions struct {
	Lookup                LookupFunc
	Rand                  env.Rand
	RequireChannelBinding bool
	// DummyIterations iterasi PBKDF2 untuk verifier tiruan pengguna tak
	// dikenal; 0 memakai auth.DefaultIterations.
	DummyIterations int
}

// ServerOptions konfigurasi handshake PostgreSQL.
type ServerOptions struct {
	TLS  TLSUpgradeFunc // nil berarti SSLRequest dijawab 'N'
	Auth AuthOptions
	// Env dipakai pengawas timeout transaksi; nil menonaktifkan pengawas.
	Env env.Env
}

// Server menjalankan handshake PostgreSQL v3 untuk koneksi masuk.
type Server struct {
	opts ServerOptions
}

// NewServer memvalidasi konfigurasi handshake.
func NewServer(opts ServerOptions) (*Server, error) {
	if opts.Auth.Lookup == nil {
		return nil, errs.New("IC5002", "lookup pengguna SCRAM wajib diisi", nil)
	}
	if opts.Auth.Rand == nil {
		return nil, errs.New("IC5002", "SCRAM butuh sumber acak", nil)
	}
	if opts.Auth.DummyIterations == 0 {
		opts.Auth.DummyIterations = auth.DefaultIterations
	}
	if opts.Auth.DummyIterations < auth.MinIterations || opts.Auth.DummyIterations > auth.MaxIterations {
		return nil, errs.New("IC5002", "iterasi tiruan SCRAM tidak valid", nil)
	}
	if opts.Auth.RequireChannelBinding && opts.TLS == nil {
		return nil, errs.New("IC5002", "channel binding diwajibkan tetapi TLS tidak dikonfigurasi", nil)
	}
	return &Server{opts: opts}, nil
}

// Accept membaca StartupMessage (setelah negosiasi SSL/GSS bila ada),
// menjalankan SCRAM-SHA-256 atau SCRAM-SHA-256-PLUS, mengirim
// AuthenticationOk, dan mengembalikan koneksi siap untuk lapisan query.
// Pada error protokol/autentikasi server mengirim ErrorResponse FATAL bila
// memungkinkan; pemanggil tetap bertanggung jawab menutup koneksi.
func (s *Server) Accept(conn env.Conn) (*Conn, error) {
	if s == nil || conn == nil {
		return nil, errs.New("IC4002", "koneksi tidak tersedia", nil)
	}
	var (
		tlsActive   bool
		channelBind []byte
		preliminary int
		current     = conn
	)
	for {
		pkt, err := ReadStartupPacket(current, MaxStartupPacketSize)
		if err != nil {
			writeErrorIfErrs(current, err)
			return nil, err
		}
		switch pkt.Code {
		case SSLRequestCode:
			if len(pkt.Body) != 0 {
				err := protocolErr("SSLRequest dengan panjang tidak valid")
				writeErrorIfErrs(current, err)
				return nil, err
			}
			if tlsActive {
				err := protocolErr("SSLRequest dikirim setelah TLS aktif")
				writeErrorIfErrs(current, err)
				return nil, err
			}
			preliminary++
			if preliminary > maxPreliminaryRequests {
				err := protocolErr("terlalu banyak permintaan negosiasi")
				writeErrorIfErrs(current, err)
				return nil, err
			}
			if s.opts.TLS == nil {
				if err := writeAll(current, []byte{'N'}); err != nil {
					return nil, fmt.Errorf("pg: tulis respons SSLRequest: %w", err)
				}
				continue
			}
			if err := writeAll(current, []byte{'S'}); err != nil {
				return nil, fmt.Errorf("pg: tulis respons SSLRequest: %w", err)
			}
			upgraded, binding, uerr := s.opts.TLS(current)
			if uerr != nil {
				return nil, errs.Wrap(uerr, "IC4002", "upgrade TLS gagal")
			}
			if upgraded == nil {
				return nil, errs.New("IC4002", "upgrade TLS mengembalikan koneksi nil", nil)
			}
			if len(binding) > 0 && len(binding) > 64 {
				return nil, errs.New("IC5002", "data channel binding terlalu panjang", nil)
			}
			current = upgraded
			tlsActive = true
			channelBind = append([]byte(nil), binding...)

		case GSSENCRequestCode:
			if len(pkt.Body) != 0 {
				err := protocolErr("GSSENCRequest dengan panjang tidak valid")
				writeErrorIfErrs(current, err)
				return nil, err
			}
			preliminary++
			if preliminary > maxPreliminaryRequests {
				err := protocolErr("terlalu banyak permintaan negosiasi")
				writeErrorIfErrs(current, err)
				return nil, err
			}
			if err := writeAll(current, []byte{'N'}); err != nil {
				return nil, fmt.Errorf("pg: tulis respons GSSENCRequest: %w", err)
			}

		case CancelRequestCode:
			if _, _, err := DecodeCancelRequest(pkt); err != nil {
				writeErrorIfErrs(current, err)
				return nil, err
			}
			return nil, ErrCancelRequest

		case ProtocolVersion30:
			startup, err := ParseStartup(pkt)
			if err != nil {
				writeErrorIfErrs(current, err)
				return nil, err
			}
			if err := s.authenticate(current, startup, channelBind); err != nil {
				writeErrorIfErrs(current, err)
				return nil, err
			}
			return &Conn{
				conn:           current,
				startup:        startup,
				tlsActive:      tlsActive,
				channelBinding: channelBind,
				env:            s.opts.Env,
			}, nil

		default:
			err := protocolErr("kode permintaan startup tidak didukung")
			writeErrorIfErrs(current, err)
			return nil, err
		}
	}
}

func (s *Server) authenticate(conn env.Conn, startup *StartupMessage, channelBinding []byte) error {
	user, _ := startup.Param("user")
	if user == "" {
		return errs.New("IC5002", "parameter user wajib ada", nil)
	}
	creds, found := s.opts.Auth.Lookup(user)
	if !found {
		dummy, err := auth.DummyCredentials(s.opts.Auth.DummyIterations, s.opts.Auth.Rand)
		if err != nil {
			return err
		}
		creds = dummy
	}
	scram, err := auth.NewServer(auth.ServerOptions{
		Credentials:           creds,
		ExpectedUser:          user,
		Rand:                  s.opts.Auth.Rand,
		ChannelBinding:        channelBinding,
		RequireChannelBinding: s.opts.Auth.RequireChannelBinding,
	})
	if err != nil {
		return err
	}
	mechanisms := make([]string, 0, 2)
	if len(channelBinding) > 0 {
		mechanisms = append(mechanisms, auth.MechanismSCRAMSHA256PLUS)
	}
	// PostgreSQL, pgx, dan libpq mewajibkan SCRAM-SHA-256 selalu ditawarkan;
	// klien memilih SCRAM-SHA-256-PLUS sendiri bila channel binding tersedia.
	// Opsi tidak melemahkan RequireChannelBinding karena auth.Server menolak
	// mekanisme non-PLUS saat binding diwajibkan. Tanpa TLS, daftar hanya
	// berisi SCRAM-SHA-256 dan auth.Server menolak karena binding wajib.
	mechanisms = append(mechanisms, auth.MechanismSCRAMSHA256)
	if err := WriteAuthRequest(conn, AuthCodeSASL, encodeMechanisms(mechanisms)); err != nil {
		return fmt.Errorf("pg: tulis AuthenticationSASL: %w", err)
	}

	msg, err := ReadMessage(conn, MaxAuthMessageSize)
	if err != nil {
		return err
	}
	if msg.Type != MsgSASL {
		return protocolErr("diharapkan SASLInitialResponse")
	}
	mechanism, initial, err := parseSASLInitialResponse(msg.Payload)
	if err != nil {
		return err
	}
	serverFirst, err := scram.Begin(mechanism, initial)
	if err != nil {
		return err
	}
	if err := WriteAuthRequest(conn, AuthCodeSASLContinue, []byte(serverFirst)); err != nil {
		return fmt.Errorf("pg: tulis AuthenticationSASLContinue: %w", err)
	}

	msg, err = ReadMessage(conn, MaxAuthMessageSize)
	if err != nil {
		return err
	}
	if msg.Type != MsgSASL {
		return protocolErr("diharapkan SASLResponse")
	}
	serverFinal, err := scram.Continue(msg.Payload)
	if err != nil {
		return err
	}
	if err := WriteAuthRequest(conn, AuthCodeSASLFinal, []byte(serverFinal)); err != nil {
		return fmt.Errorf("pg: tulis AuthenticationSASLFinal: %w", err)
	}
	if err := WriteAuthRequest(conn, AuthCodeOk, nil); err != nil {
		return fmt.Errorf("pg: tulis AuthenticationOk: %w", err)
	}
	return nil
}

func encodeMechanisms(mechanisms []string) []byte {
	var buf bytes.Buffer
	for _, m := range mechanisms {
		buf.WriteString(m)
		buf.WriteByte(0)
	}
	buf.WriteByte(0)
	return buf.Bytes()
}

func parseSASLInitialResponse(payload []byte) (mechanism string, initial []byte, err error) {
	i := bytes.IndexByte(payload, 0)
	if i <= 0 || i > 64 {
		return "", nil, protocolErr("nama mekanisme SASL tidak valid")
	}
	mechanism = string(payload[:i])
	for j := 0; j < len(mechanism); j++ {
		c := mechanism[j]
		if c < 0x21 || c > 0x7e {
			return "", nil, protocolErr("nama mekanisme SASL tidak valid")
		}
	}
	rest := payload[i+1:]
	if len(rest) < 4 {
		return "", nil, protocolErr("panjang respons awal SASL tidak valid")
	}
	n := int32(binary.BigEndian.Uint32(rest[:4]))
	data := rest[4:]
	if n == -1 {
		if len(data) != 0 {
			return "", nil, protocolErr("data respons awal SASL tidak valid")
		}
		return mechanism, nil, nil
	}
	if n < 0 || int64(n) != int64(len(data)) {
		return "", nil, protocolErr("panjang respons awal SASL tidak sesuai")
	}
	return mechanism, data, nil
}

func writeErrorIfErrs(conn env.Conn, err error) {
	var ie *errs.Error
	if !errors.As(err, &ie) {
		return
	}
	_ = WriteError(conn, ie)
}

// Conn adalah koneksi PostgreSQL yang telah lulus startup dan autentikasi.
type Conn struct {
	conn           env.Conn
	startup        *StartupMessage
	tlsActive      bool
	channelBinding []byte
	env            env.Env
}

// User mengembalikan nama pengguna dari StartupMessage.
func (c *Conn) User() string {
	v, _ := c.Param("user")
	return v
}

// Param mengambil satu parameter startup.
func (c *Conn) Param(name string) (string, bool) {
	if c == nil || c.startup == nil {
		return "", false
	}
	return c.startup.Param(name)
}

// Params mengembalikan salinan seluruh parameter startup.
func (c *Conn) Params() map[string]string {
	out := make(map[string]string)
	if c == nil || c.startup == nil {
		return out
	}
	for k, v := range c.startup.Params {
		out[k] = v
	}
	return out
}

// TLSActive melaporkan apakah koneksi telah di-upgrade TLS.
func (c *Conn) TLSActive() bool {
	return c != nil && c.tlsActive
}

// ChannelBinding mengembalikan salinan hash tls-server-end-point yang
// dipakai autentikasi SCRAM-PLUS (kosong bila tanpa TLS/channel binding).
func (c *Conn) ChannelBinding() []byte {
	if c == nil {
		return nil
	}
	return append([]byte(nil), c.channelBinding...)
}

// RemoteAddr meneruskan alamat peer koneksi.
func (c *Conn) RemoteAddr() string {
	if c == nil || c.conn == nil {
		return ""
	}
	return c.conn.RemoteAddr()
}

// Close menutup koneksi.
func (c *Conn) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// ReadMessage membaca satu pesan dengan batas DefaultMaxMessageSize.
func (c *Conn) ReadMessage() (Msg, error) {
	return ReadMessage(c.conn, DefaultMaxMessageSize)
}

// ReadMessageMax membaca satu pesan dengan batas panjang tertentu.
func (c *Conn) ReadMessageMax(maxSize int) (Msg, error) {
	return ReadMessage(c.conn, maxSize)
}

// WriteMessage menulis satu pesan biasa.
func (c *Conn) WriteMessage(typ MsgType, payload []byte) error {
	return WriteMessage(c.conn, typ, payload)
}

// WriteError menulis ErrorResponse FATAL yang aman untuk klien.
func (c *Conn) WriteError(err error) error {
	return WriteError(c.conn, err)
}
