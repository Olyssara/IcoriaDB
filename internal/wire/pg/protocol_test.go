package pg

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/txn"
	"github.com/Olyssara/IcoriaDB/kv"
)

func startupPacket(t *testing.T, params ...Param) []byte {
	t.Helper()
	raw, err := EncodeStartupMessage(params)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestStartup_roundtripDanParameter(t *testing.T) {
	raw := startupPacket(t,
		Param{Name: "user", Value: "alice"},
		Param{Name: "database", Value: "app,db"},
		Param{Name: "application_name", Value: "psql"},
		Param{Name: "empty", Value: ""},
	)
	pkt, err := ReadStartupPacket(bytes.NewReader(raw), 0)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := ParseStartup(pkt)
	if err != nil {
		t.Fatal(err)
	}
	if msg.Protocol != ProtocolVersion30 {
		t.Fatalf("protocol = %d", msg.Protocol)
	}
	if len(msg.Ordered) != 4 || len(msg.Params) != 4 {
		t.Fatalf("jumlah parameter = %d/%d", len(msg.Ordered), len(msg.Params))
	}
	if v, ok := msg.Param("database"); !ok || v != "app,db" {
		t.Fatalf("database = %q, %v", v, ok)
	}
	if v, ok := msg.Param("empty"); !ok || v != "" {
		t.Fatalf("empty = %q, %v", v, ok)
	}
	if _, ok := msg.Param("tidak_ada"); ok {
		t.Fatal("parameter tak ada harusnya false")
	}
	if _, ok := (*StartupMessage)(nil).Param("user"); ok {
		t.Fatal("StartupMessage nil harusnya false")
	}
}

func TestStartup_kodeDanBentukTidakValid(t *testing.T) {
	cases := []struct {
		name string
		pkt  Packet
	}{
		{"versi_lain", Packet{Code: 131072, Body: []byte{0}}},
		{"body_kosong", Packet{Code: ProtocolVersion30, Body: nil}},
		{"tanpa_terminator", Packet{Code: ProtocolVersion30, Body: []byte("user\x00alice\x00")}},
		{"nama_tanpa_nul", Packet{Code: ProtocolVersion30, Body: []byte("user")}},
		{"nilai_hilang", Packet{Code: ProtocolVersion30, Body: []byte("user\x00")}},
		{"nilai_tanpa_nul", Packet{Code: ProtocolVersion30, Body: []byte("user\x00alice")}},
		{"data_setelah_terminator", Packet{Code: ProtocolVersion30, Body: []byte("user\x00alice\x00\x00x")}},
		{"parameter_ganda", Packet{Code: ProtocolVersion30, Body: []byte("user\x00a\x00user\x00b\x00\x00")}},
		{"nama_kosong", Packet{Code: ProtocolVersion30, Body: []byte("\x00value\x00\x00")}},
		{"nama_spasi", Packet{Code: ProtocolVersion30, Body: []byte("user name\x00alice\x00\x00")}},
		{"nama_sama_dengan", Packet{Code: ProtocolVersion30, Body: []byte("user=name\x00alice\x00\x00")}},
		{"nilai_utf8_rusak", Packet{Code: ProtocolVersion30, Body: []byte("user\x00\xff\xfe\x00\x00")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseStartup(tc.pkt); err == nil {
				t.Fatal("harus ditolak")
			} else if !errs.Is(err, "IC4001") {
				t.Fatalf("error harus IC4001, dapat %v", err)
			}
		})
	}
}

func TestStartup_batasPanjangDanJumlah(t *testing.T) {
	hdr := func(length uint32, extra []byte) []byte {
		b := make([]byte, 0, 4+len(extra))
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], length)
		b = append(b, l[:]...)
		return append(b, extra...)
	}
	if _, err := ReadStartupPacket(bytes.NewReader(hdr(7, nil)), 0); !errs.Is(err, "IC4001") {
		t.Fatalf("length 7 harus IC4001, dapat %v", err)
	}
	if _, err := ReadStartupPacket(bytes.NewReader(hdr(MaxStartupPacketSize+1, nil)), 0); !errs.Is(err, "IC4001") {
		t.Fatalf("length besar harus IC4001, dapat %v", err)
	}
	if _, err := ReadStartupPacket(bytes.NewReader(hdr(8, []byte{0, 0, 0})), 0); err == nil {
		t.Fatal("truncated body harus error")
	}

	tooMany := make([]Param, 0, MaxStartupParams+1)
	for i := 0; i <= MaxStartupParams; i++ {
		tooMany = append(tooMany, Param{Name: "p" + string(rune('a'+i%26)) + string(rune('a'+i/26)), Value: "v"})
	}
	if _, err := EncodeStartupMessage(tooMany); !errs.Is(err, "IC4001") {
		t.Fatalf("terlalu banyak parameter harus IC4001, dapat %v", err)
	}
	if _, err := EncodeStartupMessage([]Param{{Name: "user", Value: strings.Repeat("x", MaxStartupParamValueLen+1)}}); !errs.Is(err, "IC4001") {
		t.Fatalf("nilai terlalu panjang harus IC4001, dapat %v", err)
	}
	if _, err := EncodeStartupMessage([]Param{{Name: "user", Value: "a"}, {Name: "user", Value: "b"}}); !errs.Is(err, "IC4001") {
		t.Fatalf("parameter ganda encode harus IC4001, dapat %v", err)
	}
}

func TestProtocol_messageFraming(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteMessage(&buf, MsgSASL, []byte("halo")); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 9 || buf.Bytes()[0] != byte(MsgSASL) {
		t.Fatalf("frame = %x", buf.Bytes())
	}
	msg, err := ReadMessage(&buf, 0)
	if err != nil {
		t.Fatal(err)
	}
	if msg.Type != MsgSASL || string(msg.Payload) != "halo" {
		t.Fatalf("msg = %+v", msg)
	}

	var authBuf bytes.Buffer
	if err := WriteAuthRequest(&authBuf, AuthCodeOk, nil); err != nil {
		t.Fatal(err)
	}
	got, err := ReadMessage(&authBuf, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Type != MsgAuthentication || len(got.Payload) != 4 ||
		binary.BigEndian.Uint32(got.Payload) != AuthCodeOk {
		t.Fatalf("auth ok = %+v", got)
	}

	// Panjang field kurang dari 4 dan melebihi batas harus ditolak sebelum
	// alokasi payload.
	bad := []byte{'R', 0, 0, 0, 3}
	if _, err := ReadMessage(bytes.NewReader(bad), 0); !errs.Is(err, "IC4001") {
		t.Fatalf("length 3 harus IC4001, dapat %v", err)
	}
	over := []byte{'R', 0, 0, 0, 20}
	if _, err := ReadMessage(bytes.NewReader(over), 16); !errs.Is(err, "IC4001") {
		t.Fatalf("length > max harus IC4001, dapat %v", err)
	}
	if _, err := ReadMessage(bytes.NewReader([]byte{'R', 0, 0, 0, 8, 1}), 0); err == nil {
		t.Fatal("payload terpotong harus error")
	}
	if err := WriteMessage(&buf, MsgSASL, make([]byte, maxWireMessageLength)); !errs.Is(err, "IC4001") {
		t.Fatalf("payload terlalu besar harus IC4001, dapat %v", err)
	}
}

func TestProtocol_permintaanNegosiasi(t *testing.T) {
	if got := EncodeSSLRequest(); !bytes.Equal(got, []byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}) {
		t.Fatalf("SSLRequest = %x", got)
	}
	if got := EncodeGSSENCRequest(); !bytes.Equal(got, []byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x30}) {
		t.Fatalf("GSSENCRequest = %x", got)
	}
	cancel := EncodeCancelRequest(42, 0xdeadbeef)
	pkt, err := ReadStartupPacket(bytes.NewReader(cancel), 0)
	if err != nil {
		t.Fatal(err)
	}
	pid, secret, err := DecodeCancelRequest(pkt)
	if err != nil || pid != 42 || secret != 0xdeadbeef {
		t.Fatalf("cancel = %d,%x,%v", pid, secret, err)
	}
	if _, _, err := DecodeCancelRequest(Packet{Code: CancelRequestCode, Body: []byte{1, 2, 3}}); !errs.Is(err, "IC4001") {
		t.Fatalf("cancel pendek harus IC4001, dapat %v", err)
	}
}

func TestProtocol_writeErrorAman(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteError(&buf, errs.New("IC5001", "detail internal rahasia", nil)); err != nil {
		t.Fatal(err)
	}
	msg, err := ReadMessage(&buf, 0)
	if err != nil {
		t.Fatal(err)
	}
	if msg.Type != MsgErrorResponse {
		t.Fatalf("tipe = %q", msg.Type)
	}
	fields := decodeErrorFields(t, msg.Payload)
	if fields['S'] != "FATAL" || fields['V'] != "FATAL" || fields['C'] != "28P01" {
		t.Fatalf("fields = %v", fields)
	}
	if fields['M'] != "kata sandi salah" || strings.Contains(fields['M'], "detail") {
		t.Fatalf("pesan tidak aman: %q", fields['M'])
	}
	if fields['D'] != "" {
		t.Fatal("ErrorResponse tidak boleh membawa detail internal")
	}

	// Error non-errs dipetakan aman ke XX000.
	buf.Reset()
	if err := WriteError(&buf, errors.New("rahasia")); err != nil {
		t.Fatal(err)
	}
	msg, err = ReadMessage(&buf, 0)
	if err != nil {
		t.Fatal(err)
	}
	fields = decodeErrorFields(t, msg.Payload)
	if fields['C'] != "XX000" || strings.Contains(fields['M'], "rahasia") {
		t.Fatalf("fields fallback = %v", fields)
	}
}

func TestProtocol_writeErrorHintPositionTanpaDetail(t *testing.T) {
	var buf bytes.Buffer
	ie := errs.New("IC3001", "detail internal rahasia", errors.New("cause internal"))
	ie.Hint = "periksa sintaks SQL"
	ie.Position = 7
	if err := WriteQueryError(&buf, ie); err != nil {
		t.Fatal(err)
	}
	msg, err := ReadMessage(&buf, 0)
	if err != nil {
		t.Fatal(err)
	}
	fields := decodeErrorFields(t, msg.Payload)
	if fields['S'] != "ERROR" || fields['C'] != "42601" || fields['M'] != "kesalahan sintaks" {
		t.Fatalf("fields = %v", fields)
	}
	if fields['H'] != "periksa sintaks SQL" || fields['P'] != "7" {
		t.Fatalf("hint/position = %v", fields)
	}
	if fields['D'] != "" || strings.Contains(fields['M'], "rahasia") || strings.Contains(fields['M'], "cause") {
		t.Fatalf("detail internal bocor: %v", fields)
	}
}

func TestProtocol_writeQueryErrorMemetakanSentinel(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		state string
		msg   string
	}{
		{"context batal", context.Canceled, "57014", "query dibatalkan"},
		{"write conflict", txn.ErrWriteConflict, "40001", "ulangi transaksi"},
		{"serialization", txn.ErrSerializationFailure, "40001", "ulangi transaksi"},
		{"deadlock", txn.ErrDeadlock, "40P01", "deadlock terdeteksi"},
		{"lock timeout", txn.ErrLockNotAvailable, "55P03", "timeout kunci"},
		{"txn terlalu besar", txn.ErrTxnTooLarge, "54000", "transaksi terlalu besar"},
		{"txn tertutup", txn.ErrTxnClosed, "25000", "transaksi tidak aktif"},
		{"kv tertutup", kv.ErrClosed, "08006", "koneksi gagal"},
		{"kv write stall", kv.ErrWriteStall, "53400", "timeout write stall"},
		{"tak dikenal", errors.New("rahasia"), "XX000", "kesalahan internal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := WriteQueryError(&buf, tc.err); err != nil {
				t.Fatal(err)
			}
			msg, err := ReadMessage(&buf, 0)
			if err != nil {
				t.Fatal(err)
			}
			fields := decodeErrorFields(t, msg.Payload)
			if fields['S'] != "ERROR" || fields['C'] != tc.state || fields['M'] != tc.msg {
				t.Fatalf("fields = %v, mau C=%s M=%q", fields, tc.state, tc.msg)
			}
			if strings.Contains(fields['M'], "rahasia") {
				t.Fatalf("pesan tidak aman: %q", fields['M'])
			}
		})
	}
}

func decodeErrorFields(t *testing.T, payload []byte) map[byte]string {
	t.Helper()
	out := make(map[byte]string)
	for i := 0; i < len(payload); {
		f := payload[i]
		i++
		if f == 0 {
			if i != len(payload) {
				t.Fatalf("data setelah terminator ErrorResponse")
			}
			return out
		}
		j := bytes.IndexByte(payload[i:], 0)
		if j < 0 {
			t.Fatalf("field %q tanpa terminator", f)
		}
		out[f] = string(payload[i : i+j])
		i += j + 1
	}
	t.Fatal("ErrorResponse tanpa terminator")
	return nil
}

func FuzzWireDecoder(f *testing.F) {
	seedStartup, _ := EncodeStartupMessage([]Param{
		{Name: "user", Value: "alice"},
		{Name: "database", Value: "app"},
	})
	f.Add(seedStartup, ProtocolVersion30, []byte("n,,n=user,r=abc"))
	f.Add([]byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}, SSLRequestCode, []byte("p=SCRAM-SHA-256\x00\x00\x00\x00\x00"))
	f.Add([]byte("rusak"), uint32(0), []byte{0, 13})
	f.Add([]byte{}, ProtocolVersion30, []byte("R\x00\x00\x00\x08\x00\x00\x00\x0a"))

	f.Fuzz(func(t *testing.T, raw []byte, code uint32, msgRaw []byte) {
		if _, err := ReadStartupPacket(bytes.NewReader(raw), MaxStartupPacketSize); err != nil {
			var ie *errs.Error
			if errors.As(err, &ie) && ie.Code != "IC4001" {
				t.Fatalf("kode error ReadStartupPacket = %s", ie.Code)
			}
		}
		if len(raw) > 4096 {
			raw = raw[:4096]
		}
		if _, err := ParseStartup(Packet{Code: code, Body: raw}); err != nil {
			if !errs.Is(err, "IC4001") {
				t.Fatalf("ParseStartup error bukan IC4001: %v", err)
			}
		} else if code != ProtocolVersion30 {
			t.Fatalf("ParseStartup menerima kode %d", code)
		}
		if len(msgRaw) > 4096 {
			msgRaw = msgRaw[:4096]
		}
		msg, err := ReadMessage(bytes.NewReader(msgRaw), MaxAuthMessageSize)
		if err == nil && msg.Type == MsgSASL {
			if _, _, perr := parseSASLInitialResponse(msg.Payload); perr != nil && !errs.Is(perr, "IC4001") {
				t.Fatalf("parseSASLInitialResponse error bukan IC4001: %v", perr)
			}
		}
		if _, _, err := parseSASLInitialResponse(raw); err != nil && !errs.Is(err, "IC4001") {
			t.Fatalf("parseSASLInitialResponse(raw) error bukan IC4001: %v", err)
		}
	})
}
