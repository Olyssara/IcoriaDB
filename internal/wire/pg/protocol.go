// Package pg mengimplementasikan lapisan wire protocol PostgreSQL v3.
//
// Cakupan saat ini: framing pesan, startup/SSLRequest/GSSENCRequest,
// CancelRequest, autentikasi SCRAM-SHA-256/SCRAM-SHA-256-PLUS, Simple dan
// Extended Query dengan pipelining, COPY IN/OUT, SHOW/SET sesi terbatas,
// TLS hybrid, dan pemetaan error ke SQLSTATE. Katalog sistem hanya tersedia
// sebagai subset baca-saja; information_schema belum didukung.
package pg

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/sql"
)

// MsgType adalah byte tipe pesan protokol PostgreSQL v3.
type MsgType byte

// Tipe pesan yang dipakai selama startup/autentikasi.
const (
	MsgAuthentication MsgType = 'R'
	MsgSASL           MsgType = 'p' // PasswordMessage, SASLInitialResponse, SASLResponse
	MsgErrorResponse  MsgType = 'E'
)

// Kode autentikasi (field Int32 pertama payload pesan 'R').
const (
	AuthCodeOk           uint32 = 0
	AuthCodeSASL         uint32 = 10
	AuthCodeSASLContinue uint32 = 11
	AuthCodeSASLFinal    uint32 = 12
)

// Kode permintaan startup/negosiasi.
const (
	ProtocolVersion30 uint32 = 196608 // 3.0
	SSLRequestCode    uint32 = 80877103
	GSSENCRequestCode uint32 = 80877104
	CancelRequestCode uint32 = 80877102
)

// Batas decoder protokol. MaxStartupPacketSize mengikuti batas libpq
// PostgreSQL (10000 byte) agar paket startup tidak dapat memaksa alokasi
// besar sebelum autentikasi.
const (
	MaxStartupPacketSize    = 10_000
	MaxStartupParams        = 128
	MaxStartupParamNameLen  = 256
	MaxStartupParamValueLen = 4096
	MaxAuthMessageSize      = 16 * 1024
	DefaultMaxMessageSize   = 16 << 20
	maxWireMessageLength    = 1 << 30
)

// ErrCancelRequest dikembalikan Accept saat klien mengirim CancelRequest.
// Protokol PostgreSQL tidak mengirim respons untuk paket ini.
var ErrCancelRequest = errors.New("pg: permintaan pembatalan diterima")

func protocolErr(detail string) *errs.Error {
	return errs.New("IC4001", detail, nil)
}

// Packet adalah paket startup tanpa tipe pesan (panjang 4 byte diikuti kode
// permintaan dan body).
type Packet struct {
	Code uint32
	Body []byte
}

// Msg adalah satu pesan backend/frontend biasa (tipe 1 byte, panjang 4 byte,
// payload).
type Msg struct {
	Type    MsgType
	Payload []byte
}

// ReadStartupPacket membaca satu paket startup/negosiasi dari r. maxSize
// adalah panjang paket maksimum termasuk field panjang; nilai <= 0 memakai
// MaxStartupPacketSize.
func ReadStartupPacket(r io.Reader, maxSize int) (Packet, error) {
	if maxSize <= 0 {
		maxSize = MaxStartupPacketSize
	}
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return Packet{}, fmt.Errorf("pg: baca panjang paket startup: %w", err)
	}
	length := int64(binary.BigEndian.Uint32(hdr[:]))
	if length < 8 || length > int64(maxSize) {
		return Packet{}, protocolErr("panjang paket startup tidak valid")
	}
	raw := make([]byte, int(length-4))
	if _, err := io.ReadFull(r, raw); err != nil {
		return Packet{}, fmt.Errorf("pg: baca isi paket startup: %w", err)
	}
	return Packet{
		Code: binary.BigEndian.Uint32(raw[:4]),
		Body: raw[4:],
	}, nil
}

// ReadMessage membaca satu pesan biasa. maxSize adalah nilai field panjang
// maksimum (termasuk 4 byte panjang); nilai <= 0 memakai DefaultMaxMessageSize.
func ReadMessage(r io.Reader, maxSize int) (Msg, error) {
	if maxSize <= 0 {
		maxSize = DefaultMaxMessageSize
	}
	if maxSize < 4 {
		maxSize = 4
	}
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return Msg{}, fmt.Errorf("pg: baca header pesan: %w", err)
	}
	length := int64(binary.BigEndian.Uint32(hdr[1:]))
	if length < 4 || length > int64(maxSize) {
		return Msg{}, protocolErr("panjang pesan tidak valid")
	}
	payloadLen := int(length - 4)
	var payload []byte
	if payloadLen > 0 {
		payload = make([]byte, payloadLen)
		if _, err := io.ReadFull(r, payload); err != nil {
			return Msg{}, fmt.Errorf("pg: baca payload pesan: %w", err)
		}
	}
	return Msg{Type: MsgType(hdr[0]), Payload: payload}, nil
}

// WriteMessage menulis satu pesan biasa ke w.
func WriteMessage(w io.Writer, typ MsgType, payload []byte) error {
	if len(payload) > maxWireMessageLength-4 {
		return protocolErr("payload pesan terlalu besar")
	}
	buf := make([]byte, 5+len(payload))
	buf[0] = byte(typ)
	binary.BigEndian.PutUint32(buf[1:5], uint32(4+len(payload)))
	copy(buf[5:], payload)
	return writeAll(w, buf)
}

func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n <= 0 || n > len(b) {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

// WriteAuthRequest menulis pesan Authentication ('R') dengan kode dan data.
func WriteAuthRequest(w io.Writer, code uint32, data []byte) error {
	payload := make([]byte, 4+len(data))
	binary.BigEndian.PutUint32(payload[:4], code)
	copy(payload[4:], data)
	return WriteMessage(w, MsgAuthentication, payload)
}

// WriteError menulis ErrorResponse FATAL yang aman untuk klien (tanpa detail
// internal atau cause).
func WriteError(w io.Writer, err error) error {
	return writeErrorResponse(w, err, "FATAL")
}

// WriteQueryError menulis ErrorResponse ERROR yang aman untuk klien. Dipakai
// lapisan query agar koneksi tetap hidup setelah kesalahan pernyataan.
func WriteQueryError(w io.Writer, err error) error {
	return writeErrorResponse(w, err, "ERROR")
}

func writeErrorResponse(w io.Writer, err error, severity string) error {
	fields := errorResponseFields(err)
	payload := make([]byte, 0, 48+len(fields.message)+len(fields.hint))
	payload = appendField(payload, 'S', severity)
	payload = appendField(payload, 'V', severity)
	payload = appendField(payload, 'C', fields.sqlstate)
	payload = appendField(payload, 'M', fields.message)
	if fields.hint != "" {
		payload = appendField(payload, 'H', fields.hint)
	}
	if fields.position > 0 {
		payload = appendField(payload, 'P', strconv.Itoa(fields.position))
	}
	payload = append(payload, 0)
	return WriteMessage(w, MsgErrorResponse, payload)
}

// writeNoticeResponse menulis NoticeResponse non-fatal (mis. BEGIN di dalam
// transaksi atau COMMIT di luar transaksi). Field yang dikirim aman untuk
// klien: S/V/C/M dan H opsional.
func writeNoticeResponse(w io.Writer, notice sql.Notice) error {
	severity := notice.Severity
	if severity == "" {
		severity = "WARNING"
	}
	code := notice.Code
	if code == "" {
		code = "01000"
	}
	message := notice.Message
	if message == "" {
		message = "peringatan"
	}
	payload := make([]byte, 0, 48+len(message)+len(notice.Hint))
	payload = appendField(payload, 'S', severity)
	payload = appendField(payload, 'V', severity)
	payload = appendField(payload, 'C', code)
	payload = appendField(payload, 'M', message)
	if notice.Hint != "" {
		payload = appendField(payload, 'H', notice.Hint)
	}
	payload = append(payload, 0)
	return WriteMessage(w, MsgNotice, payload)
}

type errorResponseInfo struct {
	sqlstate string
	message  string
	hint     string
	position int
}

func appendField(buf []byte, field byte, value string) []byte {
	buf = append(buf, field)
	buf = append(buf, value...)
	return append(buf, 0)
}

// errorResponseFields memetakan error ke field ErrorResponse yang aman
// dikirim ke klien. Hanya C/M/H/P yang diisi; Detail dan Cause internal
// tidak pernah dikirim.
func errorResponseFields(err error) errorResponseInfo {
	err = sql.NormalizeError(err)
	var out errorResponseInfo
	var ie *errs.Error
	if errors.As(err, &ie) {
		out.sqlstate = ie.SQLState
		out.message = ie.Message
		out.hint = ie.Hint
		out.position = ie.Position
		if def, ok := errs.Get(ie.Code); ok {
			if out.sqlstate == "" {
				out.sqlstate = def.SQLState
			}
			if out.message == "" {
				out.message = def.Msg
			}
		}
	}
	if out.sqlstate == "" {
		out.sqlstate = "XX000"
	}
	if out.message == "" {
		out.message = "kesalahan internal"
	}
	return out
}
