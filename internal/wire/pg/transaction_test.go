package pg

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/sql"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

func decodeNoticeFields(t *testing.T, payload []byte) map[byte]string {
	t.Helper()
	fields := make(map[byte]string)
	for i := 0; i < len(payload); {
		if payload[i] == 0 {
			if i != len(payload)-1 {
				t.Fatalf("NoticeResponse punya byte setelah terminator: %x", payload)
			}
			return fields
		}
		code := payload[i]
		i++
		end := bytes.IndexByte(payload[i:], 0)
		if end < 0 {
			t.Fatalf("NoticeResponse field %q tidak ditutup NUL: %x", code, payload)
		}
		fields[code] = string(payload[i : i+end])
		i += end + 1
	}
	t.Fatalf("NoticeResponse tanpa terminator: %x", payload)
	return nil
}

func expectNotice(t *testing.T, h *queryHarness, wantSeverity, wantCode string) map[byte]string {
	t.Helper()
	msg := h.expect(MsgNotice)
	fields := decodeNoticeFields(t, msg.Payload)
	if fields['S'] != wantSeverity || fields['V'] != wantSeverity || fields['C'] != wantCode || fields['M'] == "" {
		t.Fatalf("NoticeResponse = %+v, mau severity=%s code=%s", fields, wantSeverity, wantCode)
	}
	return fields
}

func expectCommand(t *testing.T, h *queryHarness, want string) {
	t.Helper()
	msg := h.expect(MsgCommandComplete)
	if got := decodeCommandTag(t, msg.Payload); got != want {
		t.Fatalf("CommandComplete = %q, mau %q", got, want)
	}
}

func simpleExecute(t *testing.T, h *queryHarness, query, wantTag string, wantStatus byte) {
	t.Helper()
	h.send(qSimple(t, query))
	expectCommand(t, h, wantTag)
	assertReady(t, h.readMsg(), wantStatus)
}

func TestQuery_transaksiSimpleLifecycleDanNotice(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, "BEGIN"))
	expectCommand(t, h, "BEGIN")
	assertReady(t, h.readMsg(), 'T')

	// BEGIN kedua hanya peringatan dan tidak mengubah status.
	h.send(qSimple(t, "BEGIN"))
	expectNotice(t, h, "WARNING", "25001")
	expectCommand(t, h, "BEGIN")
	assertReady(t, h.readMsg(), 'T')

	simpleExecute(t, h, "INSERT INTO items (id, nama, aktif) VALUES (4, 'empat', true)", "INSERT 0 1", 'T')
	simpleExecute(t, h, "COMMIT", "COMMIT", 'I')
	// Data sudah terlihat setelah commit.
	h.send(qSimple(t, "SELECT id FROM items WHERE id = 4"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"4"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')

	// COMMIT/ROLLBACK di luar transaksi hanya peringatan.
	for _, src := range []string{"COMMIT", "END", "ROLLBACK", "ABORT"} {
		h.send(qSimple(t, src))
		expectNotice(t, h, "WARNING", "25P01")
		switch src {
		case "END":
			expectCommand(t, h, "COMMIT")
		case "ABORT":
			expectCommand(t, h, "ROLLBACK")
		default:
			expectCommand(t, h, src)
		}
		assertReady(t, h.readMsg(), 'I')
	}

	// START TRANSACTION dan ROLLBACK.
	h.send(qSimple(t, "START TRANSACTION READ ONLY"))
	expectCommand(t, h, "START TRANSACTION")
	assertReady(t, h.readMsg(), 'T')
	h.send(qSimple(t, "SHOW transaction_isolation"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"read committed"})
	expectCommand(t, h, "SHOW")
	assertReady(t, h.readMsg(), 'T')
	h.send(qSimple(t, "ROLLBACK"))
	expectCommand(t, h, "ROLLBACK")
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_transaksiStatusEGagal(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	simpleExecute(t, h, "BEGIN", "BEGIN", 'T')
	simpleExecute(t, h, "INSERT INTO items (id, nama, aktif) VALUES (9, 'sembilan', true)", "INSERT 0 1", 'T')

	h.send(qSimple(t, "INSERT INTO items (id, nama, aktif) VALUES (9, 'duplikat', false)"))
	fields := h.readError()
	if fields['S'] != "ERROR" || fields['C'] != "23505" {
		t.Fatalf("error duplikat = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'E')

	// Selain ROLLBACK/COMMIT semua ditolak 25P02 dan status tetap E.
	h.send(qSimple(t, "SELECT 1"))
	fields = h.readError()
	if fields['S'] != "ERROR" || fields['C'] != "25P02" {
		t.Fatalf("SELECT saat E = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'E')

	// COMMIT pada status E melakukan rollback dengan tag ROLLBACK.
	h.send(qSimple(t, "COMMIT"))
	expectCommand(t, h, "ROLLBACK")
	assertReady(t, h.readMsg(), 'I')

	h.send(qSimple(t, "SELECT count(*) FROM items WHERE id = 9"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"0"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_transaksiSimpleMultiAtomik(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	// Dua INSERT dalam satu Simple Query; yang kedua gagal sehingga yang
	// pertama harus ikut di-rollback.
	h.send(qSimple(t, `
		INSERT INTO items (id, nama, aktif) VALUES (10, 'sepuluh', true);
		INSERT INTO items (id, nama, aktif) VALUES (10, 'duplikat', false)`))
	expectCommand(t, h, "INSERT 0 1")
	fields := h.readError()
	if fields['S'] != "ERROR" || fields['C'] != "23505" {
		t.Fatalf("error multi = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(qSimple(t, "SELECT count(*) FROM items WHERE id = 10"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"0"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')

	// DDL dan DML dalam satu Simple Query multi-pernyataan kini atomik.
	h.send(qSimple(t, `
		INSERT INTO items (id, nama, aktif) VALUES (11, 'sebelas', true);
		CREATE TABLE tx_multi_ddl (id INT)`))
	expectCommand(t, h, "INSERT 0 1")
	expectCommand(t, h, "CREATE TABLE")
	assertReady(t, h.readMsg(), 'I')
	h.send(qSimple(t, "SELECT count(*) FROM items WHERE id = 11"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"1"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')
	h.send(qSimple(t, "SELECT count(*) FROM tx_multi_ddl"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"0"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_transaksiDdlEksplisitCommit(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	simpleExecute(t, h, "BEGIN", "BEGIN", 'T')
	h.send(qSimple(t, "CREATE TABLE tx_ddl (id INT)"))
	expectCommand(t, h, "CREATE TABLE")
	assertReady(t, h.readMsg(), 'T')
	simpleExecute(t, h, "COMMIT", "COMMIT", 'I')
	h.send(qSimple(t, "SELECT count(*) FROM tx_ddl"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"0"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_transaksiSetDibatalkanRollback(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, "SET application_name TO 'awal'"))
	expectCommand(t, h, "SET")
	if msg := h.expect(MsgParameterStatus); !bytes.Contains(msg.Payload, []byte("awal")) {
		t.Fatalf("ParameterStatus = %x", msg.Payload)
	}
	assertReady(t, h.readMsg(), 'I')

	simpleExecute(t, h, "BEGIN", "BEGIN", 'T')
	h.send(qSimple(t, "SET application_name TO 'dalam'"))
	expectCommand(t, h, "SET")
	if msg := h.expect(MsgParameterStatus); !bytes.Contains(msg.Payload, []byte("dalam")) {
		t.Fatalf("ParameterStatus = %x", msg.Payload)
	}
	assertReady(t, h.readMsg(), 'T')

	// ROLLBACK mengembalikan nilai SET dan mengirim ParameterStatus baru.
	h.send(qSimple(t, "ROLLBACK"))
	sawStatus := false
	for {
		msg := h.readMsg()
		switch msg.Type {
		case MsgParameterStatus:
			if bytes.Contains(msg.Payload, []byte("application_name")) && bytes.Contains(msg.Payload, []byte("awal")) {
				sawStatus = true
			}
		case MsgCommandComplete:
			if tag := decodeCommandTag(t, msg.Payload); tag != "ROLLBACK" {
				t.Fatalf("tag = %q", tag)
			}
		case MsgReadyForQuery:
			if len(msg.Payload) != 1 || msg.Payload[0] != 'I' {
				t.Fatalf("ReadyForQuery = %x", msg.Payload)
			}
			if !sawStatus {
				t.Fatal("ParameterStatus pemulihan application_name tidak dikirim")
			}
			goto rolledBack
		default:
			t.Fatalf("pesan tak terduga saat ROLLBACK: %q", msg.Type)
		}
	}
rolledBack:
	h.send(qSimple(t, "SHOW application_name"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"awal"})
	expectCommand(t, h, "SHOW")
	assertReady(t, h.readMsg(), 'I')

	// SET yang di-commit dipertahankan.
	simpleExecute(t, h, "BEGIN", "BEGIN", 'T')
	h.send(qSimple(t, "SET application_name TO 'commit'"))
	expectCommand(t, h, "SET")
	h.expect(MsgParameterStatus)
	assertReady(t, h.readMsg(), 'T')
	simpleExecute(t, h, "COMMIT", "COMMIT", 'I')
	h.send(qSimple(t, "SHOW application_name"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"commit"})
	expectCommand(t, h, "SHOW")
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_transaksiExtendedImplisitSampaiSync(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	insert := `INSERT INTO items (id, nama, aktif) VALUES (20, 'dua puluh', true)`
	h.send(
		qParse(t, "s_tx1", insert, nil),
		qBind(t, "p_tx1", "s_tx1", nil, nil, nil),
		qExecute(t, "p_tx1", 0),
		qParse(t, "s_tx2", insert, nil),
		qBind(t, "p_tx2", "s_tx2", nil, nil, nil),
		qExecute(t, "p_tx2", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	expectCommand(t, h, "INSERT 0 1")
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	fields := h.readError()
	if fields['S'] != "ERROR" || fields['C'] != "23505" {
		t.Fatalf("error extended = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(qSimple(t, "SELECT count(*) FROM items WHERE id = 20"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"0"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')

	// Dua Execute sukses dalam satu pipeline Extended di-commit bersama Sync.
	h.send(
		qParse(t, "s_ok1", `INSERT INTO items (id, nama, aktif) VALUES (21, 'a', true)`, nil),
		qParse(t, "s_ok2", `INSERT INTO items (id, nama, aktif) VALUES (22, 'b', true)`, nil),
		qBind(t, "p_ok1", "s_ok1", nil, nil, nil),
		qBind(t, "p_ok2", "s_ok2", nil, nil, nil),
		qExecute(t, "p_ok1", 0),
		qExecute(t, "p_ok2", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	h.expect(MsgBindComplete)
	expectCommand(t, h, "INSERT 0 1")
	expectCommand(t, h, "INSERT 0 1")
	assertReady(t, h.readMsg(), 'I')
	h.send(qSimple(t, "SELECT count(*) FROM items WHERE id IN (21, 22)"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"2"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_transaksiExtendedEksplisit(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	// BEGIN lewat Extended membuka transaksi eksplisit, ReadyForQuery T.
	h.send(
		qParse(t, "s_begin", "BEGIN", nil),
		qBind(t, "p_begin", "s_begin", nil, nil, nil),
		qExecute(t, "p_begin", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	expectCommand(t, h, "BEGIN")
	assertReady(t, h.readMsg(), 'T')

	// INSERT dalam transaksi eksplisit: Sync tidak meng-commit.
	h.send(
		qParse(t, "s_ins", `INSERT INTO items (id, nama, aktif) VALUES (30, 'tiga puluh', true)`, nil),
		qBind(t, "p_ins", "s_ins", nil, nil, nil),
		qExecute(t, "p_ins", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	expectCommand(t, h, "INSERT 0 1")
	assertReady(t, h.readMsg(), 'T')

	// COMMIT lewat Extended.
	h.send(
		qParse(t, "s_commit", "COMMIT", nil),
		qBind(t, "p_commit", "s_commit", nil, nil, nil),
		qExecute(t, "p_commit", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	expectCommand(t, h, "COMMIT")
	assertReady(t, h.readMsg(), 'I')

	h.send(qSimple(t, "SELECT count(*) FROM items WHERE id = 30"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"1"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_transaksiPortalDitutupPreparedTetap(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	simpleExecute(t, h, "BEGIN", "BEGIN", 'T')
	h.send(
		qParse(t, "s_sel", `SELECT id FROM items WHERE id = $1`, []uint32{OIDInt8}),
		qBind(t, "p_tx", "s_sel", []int16{0}, []BindParam{textParam("1")}, nil),
		qExecute(t, "p_tx", 1),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"1"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'T')

	// COMMIT menutup portal tetapi prepared statement tetap.
	simpleExecute(t, h, "COMMIT", "COMMIT", 'I')

	h.send(qExecute(t, "p_tx", 0), EncodeSync())
	fields := h.readError()
	if fields['S'] != "ERROR" || fields['C'] != "42P01" {
		t.Fatalf("portal setelah COMMIT = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(qDescribe(t, 'S', "s_sel"), EncodeSync())
	oids := decodeParameterDescription(t, h.expect(MsgParameterDescription).Payload)
	if len(oids) != 1 || oids[0] != OIDInt8 {
		t.Fatalf("ParameterDescription = %v", oids)
	}
	fieldsRD := decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fieldsRD) != 1 || fieldsRD[0].Name != "id" {
		t.Fatalf("RowDescription = %+v", fieldsRD)
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(
		qBind(t, "p_baru", "s_sel", []int16{0}, []BindParam{textParam("2")}, nil),
		qExecute(t, "p_baru", 0),
		EncodeSync(),
	)
	h.expect(MsgBindComplete)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"2"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_transaksiRollbackSaatTerminateDanPutus(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	other, err := sql.NewSession(session.Catalog(), session.Store())
	if err != nil {
		t.Fatal(err)
	}

	// Terminate mengakhiri transaksi dan me-rollback tulisan.
	h, _ := startQueryHarness(t, session)
	simpleExecute(t, h, "BEGIN", "BEGIN", 'T')
	simpleExecute(t, h, "INSERT INTO items (id, nama, aktif) VALUES (40, 'putus', true)", "INSERT 0 1", 'T')
	h.send(EncodeTerminate())
	if err := h.waitDone(); err != nil {
		t.Fatalf("Serve setelah Terminate = %v", err)
	}
	h.stop()
	res, err := other.ExecuteSQL(context.Background(), "SELECT count(*) FROM items WHERE id = 40", sql.Postgres)
	if err != nil || len(res.Rows) != 1 || res.Rows[0][0].Int != 0 {
		t.Fatalf("data setelah Terminate = %+v, err=%v", res, err)
	}

	// EOF koneksi tanpa Terminate juga me-rollback.
	h2, _ := startQueryHarness(t, session)
	h2.send(qSimple(t, "BEGIN"))
	expectCommand(t, h2, "BEGIN")
	assertReady(t, h2.readMsg(), 'T')
	h2.send(qSimple(t, "INSERT INTO items (id, nama, aktif) VALUES (41, 'eof', true)"))
	expectCommand(t, h2, "INSERT 0 1")
	assertReady(t, h2.readMsg(), 'T')
	_ = h2.client.Close()
	if err := h2.waitDone(); err != nil {
		t.Fatalf("Serve setelah EOF = %v", err)
	}
	h2.stop()
	res, err = other.ExecuteSQL(context.Background(), "SELECT count(*) FROM items WHERE id = 41", sql.Postgres)
	if err != nil || len(res.Rows) != 1 || res.Rows[0][0].Int != 0 {
		t.Fatalf("data setelah EOF = %+v, err=%v", res, err)
	}
}

func TestQuery_transaksiCopyFromDibatalkanRollback(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	simpleExecute(t, h, "BEGIN", "BEGIN", 'T')
	h.send(qSimple(t, `COPY items (id, nama) FROM STDIN`))
	expectCopyInResponse(t, h, 0, 2)
	writeClient(t, h.client, mustEncodeCopyData(t, []byte("50\tcopy\n")))
	writeClient(t, h.client, EncodeCopyDone())
	expectCopyCommandComplete(t, h, "COPY 1")
	assertReady(t, h.readMsg(), 'T')
	simpleExecute(t, h, "ROLLBACK", "ROLLBACK", 'I')

	h.send(qSimple(t, `SELECT count(*) FROM items WHERE id = 50`))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"0"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_transaksiSetImplisitRollback(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, `SET application_name TO 'awal'`))
	expectCommand(t, h, "SET")
	h.expect(MsgParameterStatus)
	assertReady(t, h.readMsg(), 'I')

	// SET lalu error dalam Simple multi harus memulihkan nilai sesi.
	h.send(qSimple(t, `SET application_name TO 'sementara'; INSERT INTO items (id, nama, aktif) VALUES (1, 'duplikat', true)`))
	expectCommand(t, h, "SET")
	if msg := h.expect(MsgParameterStatus); !bytes.Contains(msg.Payload, []byte("sementara")) {
		t.Fatalf("ParameterStatus SET = %x", msg.Payload)
	}
	// Rollback implisit mengirim nilai lama sebelum ErrorResponse.
	if msg := h.expect(MsgParameterStatus); !bytes.Contains(msg.Payload, []byte("awal")) {
		t.Fatalf("ParameterStatus rollback = %x", msg.Payload)
	}
	fields := h.readError()
	if fields['C'] != "23505" {
		t.Fatalf("error = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(qSimple(t, "SHOW application_name"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"awal"})
	expectCommand(t, h, "SHOW")
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_transaksiExtendedStatusEPortal(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	simpleExecute(t, h, "BEGIN", "BEGIN", 'T')
	h.send(
		qParse(t, "s_e", "SELECT id FROM items WHERE id = 1", nil),
		qBind(t, "p_e", "s_e", nil, nil, nil),
		qExecute(t, "p_e", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"1"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'T')

	// Gagalkan transaksi lewat Simple Query.
	h.send(qSimple(t, "INSERT INTO items (id, nama, aktif) VALUES (1, 'dup', true)"))
	fields := h.readError()
	if fields['C'] != "23505" {
		t.Fatalf("error = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'E')

	// Portal yang sudah selesai pun harus ditolak 25P02 pada status E.
	h.send(qExecute(t, "p_e", 0), EncodeSync())
	fields = h.readError()
	if fields['S'] != "ERROR" || fields['C'] != "25P02" {
		t.Fatalf("Execute portal saat E = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'E')

	// COMMIT lewat Extended pada status E melakukan rollback.
	h.send(
		qParse(t, "s_c", "COMMIT", nil),
		qBind(t, "p_c", "s_c", nil, nil, nil),
		qExecute(t, "p_c", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	expectCommand(t, h, "ROLLBACK")
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_transaksiExtendedNotice(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	simpleExecute(t, h, "BEGIN", "BEGIN", 'T')
	h.send(
		qParse(t, "s_b", "BEGIN", nil),
		qBind(t, "p_b", "s_b", nil, nil, nil),
		qExecute(t, "p_b", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	expectNotice(t, h, "WARNING", "25001")
	expectCommand(t, h, "BEGIN")
	assertReady(t, h.readMsg(), 'T')

	h.send(
		qParse(t, "s_rb", "ROLLBACK", nil),
		qBind(t, "p_rb", "s_rb", nil, nil, nil),
		qExecute(t, "p_rb", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	expectCommand(t, h, "ROLLBACK")
	assertReady(t, h.readMsg(), 'I')

	h.send(
		qParse(t, "s_c2", "COMMIT", nil),
		qBind(t, "p_c2", "s_c2", nil, nil, nil),
		qExecute(t, "p_c2", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	expectNotice(t, h, "WARNING", "25P01")
	expectCommand(t, h, "COMMIT")
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_transaksiDdlExtendedPipelineAtomik(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	// DDL lalu DML dalam satu pipeline Extended kini di-commit atomik saat
	// Sync.
	h.send(
		qParse(t, "s_ddlp", "CREATE TABLE tx_pipeline (id INT)", nil),
		qBind(t, "p_ddlp", "s_ddlp", nil, nil, nil),
		qExecute(t, "p_ddlp", 0),
		qParse(t, "s_dmlp", "INSERT INTO items (id, nama, aktif) VALUES (60, 'x', true)", nil),
		qBind(t, "p_dmlp", "s_dmlp", nil, nil, nil),
		qExecute(t, "p_dmlp", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	expectCommand(t, h, "CREATE TABLE")
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	expectCommand(t, h, "INSERT 0 1")
	assertReady(t, h.readMsg(), 'I')

	h.send(qSimple(t, "SELECT count(*) FROM tx_pipeline"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"0"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')
	h.send(qSimple(t, "SELECT count(*) FROM items WHERE id = 60"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"1"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')

	// DDL tunggal dalam Extended tetap berhasil setelah Sync.
	h.send(
		qParse(t, "s_ddlok", "CREATE TABLE tx_pipeline_ok (id INT)", nil),
		qBind(t, "p_ddlok", "s_ddlok", nil, nil, nil),
		qExecute(t, "p_ddlok", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	expectCommand(t, h, "CREATE TABLE")
	assertReady(t, h.readMsg(), 'I')
	h.send(qSimple(t, "SELECT count(*) FROM tx_pipeline_ok"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"0"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')
}

func expectParameterStatus(t *testing.T, h *queryHarness, wantName, wantValue string) {
	t.Helper()
	msg := h.expect(MsgParameterStatus)
	p := msg.Payload
	i := bytes.IndexByte(p, 0)
	if i <= 0 || p[len(p)-1] != 0 || string(p[:i]) != wantName || string(p[i+1:len(p)-1]) != wantValue {
		t.Fatalf("ParameterStatus = %q, mau %s=%s", p, wantName, wantValue)
	}
}

func TestQuery_transaksiSavepointWire(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	// SET di luar transaksi.
	h.send(qSimple(t, "SET application_name TO 'awal'"))
	expectCommand(t, h, "SET")
	expectParameterStatus(t, h, "application_name", "awal")
	assertReady(t, h.readMsg(), 'I')

	simpleExecute(t, h, "BEGIN", "BEGIN", 'T')
	simpleExecute(t, h, "INSERT INTO items (id, nama, aktif) VALUES (10, 'sepuluh', true)", "INSERT 0 1", 'T')
	simpleExecute(t, h, "SAVEPOINT s", "SAVEPOINT", 'T')

	h.send(qSimple(t, "SET application_name TO 'dalam'"))
	expectCommand(t, h, "SET")
	expectParameterStatus(t, h, "application_name", "dalam")
	assertReady(t, h.readMsg(), 'T')

	// Error membuat status E; ROLLBACK TO memulihkan status T sekaligus SET.
	h.send(qSimple(t, "INSERT INTO items (id, nama, aktif) VALUES (10, 'duplikat', false)"))
	fields := h.readError()
	if fields['S'] != "ERROR" || fields['C'] != "23505" {
		t.Fatalf("error duplikat = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'E')

	h.send(qSimple(t, "ROLLBACK TO SAVEPOINT s"))
	expectCommand(t, h, "ROLLBACK")
	expectParameterStatus(t, h, "application_name", "awal")
	assertReady(t, h.readMsg(), 'T')

	h.send(qSimple(t, "SELECT count(*) FROM items WHERE id = 10"))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"1"})
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'T')

	simpleExecute(t, h, "RELEASE SAVEPOINT s", "RELEASE", 'T')
	simpleExecute(t, h, "COMMIT", "COMMIT", 'I')

	h.send(qSimple(t, "ROLLBACK TO SAVEPOINT s"))
	fields = h.readError()
	if fields['S'] != "ERROR" || fields['C'] != "25P01" {
		t.Fatalf("ROLLBACK TO di luar transaksi = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'I')
}

type pgTestClock struct {
	mu      sync.Mutex
	t       time.Time
	waiters []pgClockWaiter
}

type pgClockWaiter struct {
	target time.Time
	ch     chan time.Time
}

func newPGTestClock() *pgTestClock {
	return &pgTestClock{t: time.Unix(1_700_000_000, 0).UTC()}
}

func (c *pgTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *pgTestClock) Since(t time.Time) time.Duration { return c.Now().Sub(t) }

func (c *pgTestClock) Sleep(d time.Duration) { c.Advance(d) }

func (c *pgTestClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	target := c.t.Add(d)
	ch := make(chan time.Time, 1)
	if !c.t.Before(target) {
		ch <- c.t
		return ch
	}
	c.waiters = append(c.waiters, pgClockWaiter{target: target, ch: ch})
	return ch
}

func (c *pgTestClock) waiterCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

func (c *pgTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	kept := c.waiters[:0]
	for _, w := range c.waiters {
		if !c.t.Before(w.target) {
			select {
			case w.ch <- c.t:
			default:
			}
			continue
		}
		kept = append(kept, w)
	}
	c.waiters = kept
}

type pgTestEnv struct {
	*env.RealEnv
	clock env.Clock
}

func (e *pgTestEnv) Clock() env.Clock { return e.clock }

func TestQuery_transaksiPengawasIdleFatal(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	realEnv, err := env.NewRealWithFS(vfs.NewMem())
	if err != nil {
		t.Fatal(err)
	}
	clk := newPGTestClock()
	testEnv := &pgTestEnv{RealEnv: realEnv, clock: clk}
	cfg := sql.DefaultSessionTxnConfig()
	cfg.Clock = clk
	cfg.IdleTimeout = 100 * time.Millisecond
	cfg.Limits.MaxAge = 10 * time.Second
	if err := session.SetTransactionConfig(cfg); err != nil {
		t.Fatal(err)
	}

	client, server := pipePair()
	conn := &Conn{
		conn: server,
		startup: &StartupMessage{Params: map[string]string{
			"application_name": "uji",
			"user":             "alice",
			"database":         "appdb",
		}},
		env: testEnv,
	}
	session.SetRuntimeInfo("alice", "appdb", "PostgreSQL "+ServerVersion)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- conn.Serve(ctx, session) }()
	h := &queryHarness{t: t, client: client, server: server, cancel: cancel, done: done}
	h.readStartup()

	simpleExecute(t, h, "BEGIN", "BEGIN", 'T')
	simpleExecute(t, h, "INSERT INTO items (id, nama, aktif) VALUES (20, 'dua puluh', true)", "INSERT 0 1", 'T')

	// ReadyForQuery sudah terbaca, tetapi defer penanda pesan selesai dapat
	// belum berjalan. Tunggu handler benar-benar idle sebelum memajukan jam.
	deadline := time.Now().Add(2 * time.Second)
	for session.WireActive() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if session.WireActive() {
		t.Fatal("handler masih menandai pesan aktif")
	}
	// Tunggu pengawas mendaftarkan timer pertamanya agar Advance tidak
	// mendahului goroutine pengawas.
	for clk.waiterCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if clk.waiterCount() == 0 {
		t.Fatal("pengawas tidak pernah mendaftarkan timer")
	}
	clk.Advance(100 * time.Millisecond)
	deadline = time.Now().Add(2 * time.Second)
	for session.TransactionStatus() != 'I' && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if session.TransactionStatus() != 'I' {
		t.Fatal("pengawas tidak me-rollback transaksi idle")
	}

	h.send(qSimple(t, "SELECT 1"))
	fields := h.readError()
	if fields['S'] != "FATAL" || fields['C'] != "25P03" {
		t.Fatalf("error pengawas = %+v", fields)
	}
	_ = h.waitDone()
	h.stop()
	if err := realEnv.WaitTimeout(3 * time.Second); err != nil {
		t.Fatalf("goroutine pengawas bocor: %v", err)
	}
}

func TestQuery_transaksiSerializableWire(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	simpleExecute(t, h, "BEGIN ISOLATION LEVEL SERIALIZABLE", "BEGIN", 'T')
	simpleExecute(t, h, "COMMIT", "COMMIT", 'I')
}
