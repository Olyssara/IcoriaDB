package pg

import (
	"encoding/binary"
	"unicode/utf8"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// Param adalah satu pasangan nama/nilai parameter StartupMessage.
type Param struct {
	Name  string
	Value string
}

// StartupMessage adalah pesan StartupMessage protokol 3.0 yang telah
// divalidasi.
type StartupMessage struct {
	Protocol uint32
	Ordered  []Param
	Params   map[string]string
}

// Param mengambil nilai parameter berdasarkan nama.
func (m *StartupMessage) Param(name string) (string, bool) {
	if m == nil {
		return "", false
	}
	v, ok := m.Params[name]
	return v, ok
}

// ParseStartup memvalidasi kode paket dan men-decode parameter startup.
func ParseStartup(p Packet) (*StartupMessage, error) {
	if p.Code != ProtocolVersion30 {
		return nil, protocolErr("versi protokol startup tidak didukung")
	}
	body := p.Body
	pos := 0
	ordered := make([]Param, 0, 8)
	params := make(map[string]string, 8)
	terminated := false
	for pos < len(body) {
		if body[pos] == 0 {
			pos++
			if pos != len(body) {
				return nil, protocolErr("data setelah terminator startup")
			}
			terminated = true
			break
		}
		name, next, ok := readCString(body, pos)
		if !ok {
			return nil, protocolErr("nama parameter startup tidak diakhiri NUL")
		}
		if !validParamName(name) {
			return nil, protocolErr("nama parameter startup tidak valid")
		}
		pos = next
		value, next, ok := readCString(body, pos)
		if !ok {
			return nil, protocolErr("nilai parameter startup tidak diakhiri NUL")
		}
		if len(value) > MaxStartupParamValueLen || !utf8.ValidString(value) {
			return nil, protocolErr("nilai parameter startup tidak valid")
		}
		if _, dup := params[name]; dup {
			return nil, protocolErr("parameter startup ganda")
		}
		if len(ordered) >= MaxStartupParams {
			return nil, protocolErr("terlalu banyak parameter startup")
		}
		params[name] = value
		ordered = append(ordered, Param{Name: name, Value: value})
		pos = next
	}
	if !terminated {
		return nil, protocolErr("paket startup tidak diakhiri terminator")
	}
	return &StartupMessage{
		Protocol: p.Code,
		Ordered:  ordered,
		Params:   params,
	}, nil
}

func readCString(b []byte, start int) (string, int, bool) {
	if start < 0 || start >= len(b) {
		return "", start, false
	}
	for i := start; i < len(b); i++ {
		if b[i] == 0 {
			return string(b[start:i]), i + 1, true
		}
	}
	return "", start, false
}

func validParamName(name string) bool {
	if len(name) == 0 || len(name) > MaxStartupParamNameLen || !utf8.ValidString(name) {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c <= 0x20 || c == 0x7f || c == '=' {
			return false
		}
	}
	return true
}

// EncodeStartupMessage membentuk paket StartupMessage lengkap (termasuk
// field panjang) dari daftar parameter berurutan.
func EncodeStartupMessage(params []Param) ([]byte, error) {
	if len(params) > MaxStartupParams {
		return nil, protocolErr("terlalu banyak parameter startup")
	}
	bodyLen := 1 // terminator akhir
	seen := make(map[string]struct{}, len(params))
	for _, p := range params {
		if !validParamName(p.Name) {
			return nil, protocolErr("nama parameter startup tidak valid")
		}
		if len(p.Value) > MaxStartupParamValueLen || !utf8.ValidString(p.Value) {
			return nil, protocolErr("nilai parameter startup tidak valid")
		}
		if _, dup := seen[p.Name]; dup {
			return nil, protocolErr("parameter startup ganda")
		}
		seen[p.Name] = struct{}{}
		bodyLen += len(p.Name) + 1 + len(p.Value) + 1
	}
	total := 8 + bodyLen
	if total > MaxStartupPacketSize {
		return nil, protocolErr("paket startup terlalu besar")
	}
	out := make([]byte, total)
	binary.BigEndian.PutUint32(out[:4], uint32(total))
	binary.BigEndian.PutUint32(out[4:8], ProtocolVersion30)
	pos := 8
	for _, p := range params {
		pos += copy(out[pos:], p.Name)
		pos++ // NUL
		pos += copy(out[pos:], p.Value)
		pos++ // NUL
	}
	out[pos] = 0
	return out, nil
}

// EncodeSSLRequest membentuk paket SSLRequest (panjang 8).
func EncodeSSLRequest() []byte {
	return encodeRequest(SSLRequestCode)
}

// EncodeGSSENCRequest membentuk paket GSSENCRequest (panjang 8).
func EncodeGSSENCRequest() []byte {
	return encodeRequest(GSSENCRequestCode)
}

func encodeRequest(code uint32) []byte {
	var out [8]byte
	binary.BigEndian.PutUint32(out[:4], 8)
	binary.BigEndian.PutUint32(out[4:], code)
	return out[:]
}

// EncodeCancelRequest membentuk paket CancelRequest (panjang 16) dengan PID
// dan secret key proses backend.
func EncodeCancelRequest(pid, secret uint32) []byte {
	var out [16]byte
	binary.BigEndian.PutUint32(out[:4], 16)
	binary.BigEndian.PutUint32(out[4:8], CancelRequestCode)
	binary.BigEndian.PutUint32(out[8:12], pid)
	binary.BigEndian.PutUint32(out[12:16], secret)
	return out[:]
}

// DecodeCancelRequest memvalidasi packet CancelRequest dan mengembalikan
// PID/secret.
func DecodeCancelRequest(p Packet) (pid, secret uint32, err error) {
	if p.Code != CancelRequestCode || len(p.Body) != 8 {
		return 0, 0, errs.New("IC4001", "paket CancelRequest tidak valid", nil)
	}
	return binary.BigEndian.Uint32(p.Body[:4]), binary.BigEndian.Uint32(p.Body[4:8]), nil
}
