package pg

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/sql"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/kv"
)

func newPGTestSession(t *testing.T) (*sql.Session, func()) {
	t.Helper()
	fs := vfs.NewMem()
	db, err := kv.Open("data", &kv.Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	c, err := sql.OpenCatalog(&sql.KVStore{DB: db})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	s, err := sql.NewSession(c, &sql.KVStore{DB: db})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	ctx := context.Background()
	stmts := []string{
		`CREATE TABLE items (
			id INT PRIMARY KEY,
			nama TEXT,
			aktif BOOL,
			harga NUMERIC(10,2),
			data BYTEA,
			dibuat TIMESTAMP,
			kode UUID
		)`,
		`INSERT INTO items VALUES
			(1, 'satu', true, 12.50, '\x0102', '2026-01-02 03:04:05', '12345678-1234-5678-1234-567812345678'),
			(2, 'dua', false, -7.25, '\x00ff', '2025-12-31 23:59:59.5', '00000000-0000-0000-0000-000000000002'),
			(3, 'tiga', true, 0.00, '\x', NULL, NULL)`,
	}
	for _, src := range stmts {
		if _, err := s.ExecuteSQL(ctx, src, sql.Postgres); err != nil {
			_ = db.Close()
			t.Fatalf("setup SQL %q: %v", src, err)
		}
	}
	// CastValue TEXT->BYTEA di lapisan SQL menyimpan byte literal apa adanya;
	// gunakan parameter BYTEA API untuk memastikan data benar-benar biner.
	fix, err := s.Prepare(`UPDATE items SET data = $1 WHERE id = $2`, sql.Postgres)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	for _, row := range []struct {
		id  int64
		raw []byte
	}{
		{1, []byte{0x01, 0x02}},
		{2, []byte{0x00, 0xff}},
		{3, []byte{}},
	} {
		if _, err := fix.Execute(ctx, sql.NewBytesValue(row.raw), sql.NewIntValue(row.id)); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	return s, func() { _ = db.Close() }
}

type pgField struct {
	Name     string
	TableOID uint32
	AttrNum  int16
	TypeOID  uint32
	TypeSize int16
	TypeMod  int32
	Format   int16
}

type pgCell struct {
	Null bool
	Data []byte
}

func decodeRowDescription(t *testing.T, payload []byte) []pgField {
	t.Helper()
	if len(payload) < 2 {
		t.Fatalf("RowDescription pendek: %x", payload)
	}
	n := int(binary.BigEndian.Uint16(payload[:2]))
	pos := 2
	out := make([]pgField, n)
	for i := 0; i < n; i++ {
		j := bytes.IndexByte(payload[pos:], 0)
		if j < 0 {
			t.Fatalf("nama kolom %d tanpa NUL", i)
		}
		out[i].Name = string(payload[pos : pos+j])
		pos += j + 1
		if pos+18 > len(payload) {
			t.Fatalf("metadata kolom %d terpotong", i)
		}
		out[i].TableOID = binary.BigEndian.Uint32(payload[pos : pos+4])
		out[i].AttrNum = int16(binary.BigEndian.Uint16(payload[pos+4 : pos+6]))
		out[i].TypeOID = binary.BigEndian.Uint32(payload[pos+6 : pos+10])
		out[i].TypeSize = int16(binary.BigEndian.Uint16(payload[pos+10 : pos+12]))
		out[i].TypeMod = int32(binary.BigEndian.Uint32(payload[pos+12 : pos+16]))
		out[i].Format = int16(binary.BigEndian.Uint16(payload[pos+16 : pos+18]))
		pos += 18
	}
	if pos != len(payload) {
		t.Fatalf("data berlebih RowDescription: %d", len(payload)-pos)
	}
	return out
}

func decodeDataRowPayload(t *testing.T, payload []byte) []pgCell {
	t.Helper()
	if len(payload) < 2 {
		t.Fatalf("DataRow pendek: %x", payload)
	}
	n := int(binary.BigEndian.Uint16(payload[:2]))
	pos := 2
	out := make([]pgCell, n)
	for i := 0; i < n; i++ {
		if pos+4 > len(payload) {
			t.Fatalf("panjang kolom %d terpotong", i)
		}
		l := int32(binary.BigEndian.Uint32(payload[pos : pos+4]))
		pos += 4
		if l == -1 {
			out[i] = pgCell{Null: true}
			continue
		}
		if l < 0 || int(l) > len(payload)-pos {
			t.Fatalf("panjang kolom %d tidak valid: %d", i, l)
		}
		out[i] = pgCell{Data: append([]byte(nil), payload[pos:pos+int(l)]...)}
		pos += int(l)
	}
	if pos != len(payload) {
		t.Fatalf("data berlebih DataRow: %d", len(payload)-pos)
	}
	return out
}

func decodeParameterDescription(t *testing.T, payload []byte) []uint32 {
	t.Helper()
	if len(payload) < 2 {
		t.Fatalf("ParameterDescription pendek: %x", payload)
	}
	n := int(binary.BigEndian.Uint16(payload[:2]))
	if len(payload) != 2+4*n {
		t.Fatalf("panjang ParameterDescription = %d untuk %d parameter", len(payload), n)
	}
	out := make([]uint32, n)
	for i := 0; i < n; i++ {
		out[i] = binary.BigEndian.Uint32(payload[2+4*i : 6+4*i])
	}
	return out
}

func decodeCommandTag(t *testing.T, payload []byte) string {
	t.Helper()
	if len(payload) == 0 || payload[len(payload)-1] != 0 {
		t.Fatalf("CommandComplete bukan C-string: %x", payload)
	}
	if bytes.IndexByte(payload[:len(payload)-1], 0) >= 0 {
		t.Fatalf("CommandComplete mengandung NUL di tengah")
	}
	return string(payload[:len(payload)-1])
}

func rowTexts(t *testing.T, cells []pgCell) []string {
	t.Helper()
	out := make([]string, len(cells))
	for i, c := range cells {
		if c.Null {
			out[i] = "NULL"
		} else {
			out[i] = string(c.Data)
		}
	}
	return out
}

func assertStrings(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("nilai = %v, mau %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("nilai[%d] = %q, mau %q (semua: %v)", i, got[i], want[i], got)
		}
	}
}

func assertReady(t *testing.T, msg Msg, want byte) {
	t.Helper()
	if msg.Type != MsgReadyForQuery {
		t.Fatalf("tipe pesan = %q, mau ReadyForQuery", msg.Type)
	}
	if len(msg.Payload) != 1 || msg.Payload[0] != want {
		t.Fatalf("status ReadyForQuery = %x, mau %q", msg.Payload, want)
	}
}

type queryHarness struct {
	t        *testing.T
	client   env.Conn
	server   env.Conn
	cancel   context.CancelFunc
	done     chan error
	finished bool
}

func startQueryHarness(t *testing.T, session *sql.Session) (*queryHarness, map[string]string) {
	t.Helper()
	client, server := pipePair()
	conn := &Conn{
		conn: server,
		startup: &StartupMessage{Params: map[string]string{
			"application_name": "uji",
			"user":             "alice",
			"database":         "appdb",
		}},
	}
	session.SetRuntimeInfo("alice", "appdb", "PostgreSQL "+ServerVersion)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- conn.Serve(ctx, session) }()
	h := &queryHarness{t: t, client: client, server: server, cancel: cancel, done: done}
	params := h.readStartup()
	return h, params
}

func (h *queryHarness) readStartup() map[string]string {
	h.t.Helper()
	params := make(map[string]string)
	var sawKey bool
	for {
		msg := h.readMsg()
		switch msg.Type {
		case MsgParameterStatus:
			p := msg.Payload
			i := bytes.IndexByte(p, 0)
			if i <= 0 || len(p) < i+2 || p[len(p)-1] != 0 {
				h.t.Fatalf("ParameterStatus tidak valid: %x", p)
			}
			name := string(p[:i])
			rest := p[i+1 : len(p)-1]
			if bytes.IndexByte(rest, 0) >= 0 {
				h.t.Fatalf("ParameterStatus nilai mengandung NUL: %x", p)
			}
			params[name] = string(rest)
		case MsgBackendKeyData:
			if len(msg.Payload) != 8 {
				h.t.Fatalf("panjang BackendKeyData = %d", len(msg.Payload))
			}
			sawKey = true
		case MsgReadyForQuery:
			assertReady(h.t, msg, 'I')
			if !sawKey {
				h.t.Fatal("ReadyForQuery awal tanpa BackendKeyData")
			}
			return params
		default:
			h.t.Fatalf("pesan startup tak terduga: %q %x", msg.Type, msg.Payload)
		}
	}
}

func (h *queryHarness) readMsg() Msg {
	h.t.Helper()
	msg, err := ReadMessage(h.client, DefaultMaxMessageSize)
	if err != nil {
		h.t.Fatalf("baca pesan server: %v", err)
	}
	return msg
}

func (h *queryHarness) expect(typ MsgType) Msg {
	h.t.Helper()
	msg := h.readMsg()
	if msg.Type != typ {
		h.t.Fatalf("tipe pesan = %q (%x), mau %q", msg.Type, msg.Payload, typ)
	}
	return msg
}

func (h *queryHarness) readError() map[byte]string {
	h.t.Helper()
	msg := h.expect(MsgErrorResponse)
	return decodeErrorFields(h.t, msg.Payload)
}

func (h *queryHarness) send(parts ...[]byte) {
	h.t.Helper()
	writeClient(h.t, h.client, bytes.Join(parts, nil))
}

func (h *queryHarness) waitDone() error {
	h.t.Helper()
	select {
	case err := <-h.done:
		h.finished = true
		return err
	case <-time.After(3 * time.Second):
		h.t.Fatal("Serve tidak berhenti")
		return nil
	}
}

func (h *queryHarness) stop() {
	h.cancel()
	_ = h.client.Close()
	_ = h.server.Close()
	if h.finished {
		return
	}
	select {
	case err := <-h.done:
		h.finished = true
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
			h.t.Logf("Serve berhenti dengan error: %v", err)
		}
	case <-time.After(3 * time.Second):
		h.t.Errorf("Serve tidak berhenti saat cleanup")
	}
}

func qSimple(t *testing.T, query string) []byte {
	t.Helper()
	b, err := EncodeSimpleQuery(query)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func qParse(t *testing.T, stmt, query string, oids []uint32) []byte {
	t.Helper()
	b, err := EncodeParse(stmt, query, oids)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func qBind(t *testing.T, portal, stmt string, paramFormats []int16, params []BindParam, resultFormats []int16) []byte {
	t.Helper()
	b, err := EncodeBind(portal, stmt, paramFormats, params, resultFormats)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func qDescribe(t *testing.T, target byte, name string) []byte {
	t.Helper()
	b, err := EncodeDescribe(target, name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func qExecute(t *testing.T, portal string, maxRows uint32) []byte {
	t.Helper()
	b, err := EncodeExecute(portal, maxRows)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func qClose(t *testing.T, target byte, name string) []byte {
	t.Helper()
	b, err := EncodeClose(target, name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func textParam(s string) BindParam { return BindParam{Value: []byte(s)} }

func TestQuery_serveStartupParameters(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, params := startQueryHarness(t, session)
	defer h.stop()

	if params["server_version"] != ServerVersion {
		t.Fatalf("server_version = %q", params["server_version"])
	}
	if params["server_encoding"] != "UTF8" || params["client_encoding"] != "UTF8" {
		t.Fatalf("encoding = %q/%q", params["server_encoding"], params["client_encoding"])
	}
	if params["TimeZone"] != "UTC" || params["integer_datetimes"] != "on" {
		t.Fatalf("parameter runtime = %+v", params)
	}
	if params["application_name"] != "uji" {
		t.Fatalf("application_name = %q", params["application_name"])
	}

	h.send(EncodeTerminate())
	if err := h.waitDone(); err != nil {
		t.Fatalf("Serve setelah Terminate = %v", err)
	}
}

func TestQuery_simpleMultiStatement(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, `SELECT id, nama, aktif FROM items WHERE id <= 2 ORDER BY id;
		INSERT INTO items (id, nama, aktif) VALUES (4, 'empat', false);
		SELECT count(*) AS jumlah FROM items`))

	fields := decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 3 {
		t.Fatalf("jumlah kolom = %d", len(fields))
	}
	wantOIDs := []uint32{OIDInt8, OIDText, OIDBool}
	wantNames := []string{"id", "nama", "aktif"}
	for i := range fields {
		if fields[i].Name != wantNames[i] || fields[i].TypeOID != wantOIDs[i] || fields[i].Format != 0 {
			t.Fatalf("field %d = %+v", i, fields[i])
		}
	}
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"1", "satu", "t"})
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"2", "dua", "f"})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 2" {
		t.Fatalf("tag = %q", tag)
	}
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "INSERT 0 1" {
		t.Fatalf("tag INSERT = %q", tag)
	}
	fields = decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 1 || fields[0].Name != "jumlah" || fields[0].TypeOID != OIDInt8 {
		t.Fatalf("RowDescription count = %+v", fields)
	}
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"4"})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 1" {
		t.Fatalf("tag count = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_simpleTypesDanNull(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, `SELECT aktif, harga, data, dibuat, kode FROM items WHERE id = 1`))
	fields := decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	wantOIDs := []uint32{OIDBool, OIDNumeric, OIDBytea, OIDTimestamp, OIDUUID}
	for i, want := range wantOIDs {
		if fields[i].TypeOID != want {
			t.Fatalf("OID kolom %d = %d, mau %d", i, fields[i].TypeOID, want)
		}
	}
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{
		"t", "12.5", `\x0102`, "2026-01-02 03:04:05", "12345678-1234-5678-1234-567812345678",
	})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 1" {
		t.Fatalf("tag = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')

	// NULL tetap memiliki tipe statis dari Describe.
	h.send(qSimple(t, `SELECT CAST(NULL AS INT) AS n, CAST(NULL AS TEXT) AS s`))
	fields = decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 2 || fields[0].TypeOID != OIDInt8 || fields[1].TypeOID != OIDText {
		t.Fatalf("RowDescription NULL = %+v", fields)
	}
	cells := decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)
	if len(cells) != 2 || !cells[0].Null || !cells[1].Null {
		t.Fatalf("DataRow NULL = %+v", cells)
	}
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 1" {
		t.Fatalf("tag = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_sessionInformationFunctions(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, `SELECT version(), current_database(), current_user`))
	fields := decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 3 || fields[0].TypeOID != OIDText || fields[1].TypeOID != OIDText || fields[2].TypeOID != OIDText {
		t.Fatalf("metadata fungsi informasi = %+v", fields)
	}
	row := rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload))
	if strings.Join(row, "|") != "PostgreSQL 16.0 (IcoriaDB)|appdb|alice" {
		t.Fatalf("nilai fungsi informasi = %v", row)
	}
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 1" {
		t.Fatalf("tag = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_informationSchema(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, `SELECT table_schema, table_name FROM information_schema.tables WHERE table_name = 'items'`))
	fields := decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 2 || fields[0].TypeOID != OIDText || fields[1].TypeOID != OIDText {
		t.Fatalf("metadata information_schema.tables = %+v", fields)
	}
	if got := rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)); strings.Join(got, ".") != "public.items" {
		t.Fatalf("tabel information_schema = %v", got)
	}
	if got := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); got != "SELECT 1" {
		t.Fatalf("tag = %q", got)
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(qSimple(t, `SELECT column_name, data_type FROM information_schema.columns WHERE table_name = 'items' AND column_name = 'harga'`))
	fields = decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 2 || fields[0].TypeOID != OIDText || fields[1].TypeOID != OIDText {
		t.Fatalf("metadata information_schema.columns = %+v", fields)
	}
	if got := rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)); strings.Join(got, ".") != "harga.numeric" {
		t.Fatalf("kolom information_schema = %v", got)
	}
	if got := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); got != "SELECT 1" {
		t.Fatalf("tag = %q", got)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_rewritePSQLTableList(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, rewritePSQLTableList(`SELECT n.nspname as "Schema",
  c.relname as "Name",
  CASE c.relkind WHEN 'r' THEN 'table' WHEN 'v' THEN 'view' WHEN 'm' THEN 'materialized view' WHEN 'i' THEN 'index' WHEN 'S' THEN 'sequence' WHEN 't' THEN 'TOAST table' WHEN 'f' THEN 'foreign table' WHEN 'p' THEN 'partitioned table' WHEN 'I' THEN 'partitioned index' END as "Type",
  pg_catalog.pg_get_userbyid(c.relowner) as "Owner"
FROM pg_catalog.pg_class c
     LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
     LEFT JOIN pg_catalog.pg_am am ON am.oid = c.relam
WHERE c.relkind IN ('r','p','')
      AND n.nspname <> 'pg_catalog'
      AND n.nspname !~ '^pg_toast'
      AND n.nspname <> 'information_schema'
  AND pg_catalog.pg_table_is_visible(c.oid)
ORDER BY 1,2;`)))
	fields := decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 4 {
		t.Fatalf("kolom hasil \\dt = %+v", fields)
	}
	if got := rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)); strings.Join(got, ".") != "public.items.table.alice" {
		t.Fatalf("baris hasil \\dt = %v", got)
	}
	if got := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); got != "SELECT 1" {
		t.Fatalf("tag = %q", got)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestRewritePSQLTableList(t *testing.T) {
	query := `SELECT n.nspname as "Schema",
  c.relname as "Name",
  CASE c.relkind WHEN 'r' THEN 'table' WHEN 'v' THEN 'view' WHEN 'm' THEN 'materialized view' WHEN 'i' THEN 'index' WHEN 'S' THEN 'sequence' WHEN 't' THEN 'TOAST table' WHEN 'f' THEN 'foreign table' WHEN 'p' THEN 'partitioned table' WHEN 'I' THEN 'partitioned index' END as "Type",
  pg_catalog.pg_get_userbyid(c.relowner) as "Owner"
FROM pg_catalog.pg_class c
     LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
     LEFT JOIN pg_catalog.pg_am am ON am.oid = c.relam
WHERE c.relkind IN ('r','p','')
      AND n.nspname <> 'pg_catalog'
      AND n.nspname !~ '^pg_toast'
      AND n.nspname <> 'information_schema'
  AND pg_catalog.pg_table_is_visible(c.oid)
ORDER BY 1,2;`
	want := `SELECT table_schema AS "Schema", table_name AS "Name", 'table' AS "Type", current_user AS "Owner"
FROM information_schema.tables
WHERE table_schema <> 'pg_catalog' AND table_schema <> 'information_schema' AND table_schema = 'public'
ORDER BY 1,2`
	if got := rewritePSQLTableList(query); got != want {
		t.Fatalf("rewritePSQLTableList mismatch:\n%s", got)
	}
	if got := rewritePSQLTableList("  " + strings.ReplaceAll(query, "\n", "\n    ") + "  "); got != want {
		t.Fatalf("rewritePSQLTableList bergantung indentasi:\n%s", got)
	}
	ordinary := `SELECT * FROM pg_catalog.pg_tables`
	if got := rewritePSQLTableList(ordinary); got != ordinary {
		t.Fatalf("query di luar subset diubah: %q", got)
	}
	relation := `SELECT c.oid,
  n.nspname,
  c.relname
FROM pg_catalog.pg_class c
     LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE c.relname OPERATOR(pg_catalog.~) '^(items)$' COLLATE pg_catalog.default
  AND pg_catalog.pg_table_is_visible(c.oid)
ORDER BY 2, 3`
	wantRelation := `SELECT oid, nspname, relname FROM pg_catalog.icoria_relations WHERE true AND nspname = 'public' AND relname = 'items' ORDER BY 2, 3`
	if got := rewritePSQLTableList(relation); got != wantRelation {
		t.Fatalf("lookup \u005cd tidak ditulis ulang:\n%s", got)
	}
	indexLookup := `SELECT c2.relname, i.indisprimary, i.indisunique, i.indisclustered, i.indisvalid, pg_catalog.pg_get_indexdef(i.indexrelid, 0, true), pg_catalog.pg_get_constraintdef(con.oid, true), contype, condeferrable, condeferred, i.indisreplident, c2.reltablespace FROM pg_catalog.pg_class c, pg_catalog.pg_class c2, pg_catalog.pg_index i LEFT JOIN pg_catalog.pg_constraint con ON (conrelid = i.indrelid AND conindid = i.indexrelid AND contype IN ('p','u','x')) WHERE c.oid = 'items' AND c.oid = i.indrelid AND i.indexrelid = c2.oid ORDER BY i.indisprimary DESC, c2.relname`
	if got := rewritePSQLQuery(indexLookup); !strings.Contains(got, "FROM pg_catalog.icoria_index_detail WHERE tablename = 'items'") {
		t.Fatalf("lookup indeks \\d tidak ditulis ulang:\n%s", got)
	}
}

func TestRewritePSQLTableList_variasiRelkind(t *testing.T) {
	base := `SELECT n.nspname as "Schema", c.relname as "Name",
  CASE c.relkind WHEN 'r' THEN 'table' WHEN 'i' THEN 'index' END as "Type",
  pg_catalog.pg_get_userbyid(c.relowner) as "Owner"
FROM pg_catalog.pg_class c
     LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN (%s)
  AND pg_catalog.pg_table_is_visible(c.oid)
ORDER BY 1,2;`

	all := rewritePSQLTableList(strings.Replace(base, "%s", "'r','p','v','m','S','f',''", 1))
	if !strings.Contains(all, "FROM information_schema.tables") {
		t.Fatalf("daftar relasi umum tidak memakai tabel katalog: %s", all)
	}
	indexes := rewritePSQLTableList(strings.Replace(base, "%s", "'i','I',''", 1))
	if !strings.Contains(indexes, "FROM pg_catalog.icoria_index_detail") || !strings.Contains(indexes, `AS "Table"`) {
		t.Fatalf("daftar indeks tidak ditulis ulang: %s", indexes)
	}
	for _, kind := range []string{"'S',''", "'v',''", "'m',''", "'f',''"} {
		got := rewritePSQLTableList(strings.Replace(base, "%s", kind, 1))
		if !strings.Contains(got, "WHERE false") || strings.Contains(got, "information_schema.tables") {
			t.Fatalf("relkind %s seharusnya kosong: %s", kind, got)
		}
	}
	ordinary := strings.Replace(base, "pg_catalog.pg_table_is_visible(c.oid)", "c.relname = 'x'", 1)
	if got := rewritePSQLTableList(ordinary); got != ordinary {
		t.Fatalf("query tanpa pola psql diubah: %s", got)
	}
}

func TestRewritePSQLQuery_constraint(t *testing.T) {
	check := `SELECT r.conname, pg_catalog.pg_get_constraintdef(r.oid, true)
FROM pg_catalog.pg_constraint r
WHERE r.conrelid = 'items' AND r.contype = 'c'
ORDER BY 1;`
	if got := rewritePSQLQuery(check); !strings.Contains(got, "FROM pg_catalog.icoria_constraint_detail WHERE tablename = 'items' AND contype = 'c'") {
		t.Fatalf("query CHECK tidak ditulis ulang: %s", got)
	}
	unknown := `SELECT r.conname FROM pg_catalog.pg_constraint r WHERE r.contype = 'c'`
	if got := rewritePSQLQuery(unknown); !strings.Contains(got, "WHERE false") {
		t.Fatalf("query CHECK tanpa tabel seharusnya kosong: %s", got)
	}
	localFK := `SELECT true as sametable, conname,
  pg_catalog.pg_get_constraintdef(r.oid, true) as condef,
  conrelid::pg_catalog.regclass AS ontable
FROM pg_catalog.pg_constraint r
WHERE r.conrelid = 'child' AND r.contype = 'f'
     AND conparentid = 0
ORDER BY conname`
	got := rewritePSQLQuery(localFK)
	if !strings.Contains(got, "true AS sametable") || !strings.Contains(got, "WHERE tablename = 'child' AND contype = 'f'") {
		t.Fatalf("query FK lokal tidak ditulis ulang: %s", got)
	}
	referenced := `SELECT conname, conrelid::pg_catalog.regclass AS ontable,
       pg_catalog.pg_get_constraintdef(oid, true) AS condef
  FROM pg_catalog.pg_constraint c
 WHERE confrelid IN (SELECT pg_catalog.pg_partition_ancestors('parent')
                     UNION ALL VALUES ('parent'::pg_catalog.regclass))
       AND contype = 'f' AND conparentid = 0
ORDER BY conname;`
	got = rewritePSQLQuery(referenced)
	if !strings.Contains(got, "tablename AS ontable") || !strings.Contains(got, "WHERE ontable = 'parent' AND contype = 'f'") {
		t.Fatalf("query FK referensi tidak ditulis ulang: %s", got)
	}
	trigger := `SELECT t.tgname, t.tgenabled FROM pg_catalog.pg_trigger t WHERE t.tgrelid = 'child'`
	if got = rewritePSQLQuery(trigger); !strings.Contains(got, "WHERE false") {
		t.Fatalf("query trigger seharusnya kosong: %s", got)
	}
}

func TestQuery_showSetSessionSetting(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, `SET application_name TO 'uji-klien'`))
	if got := h.expect(MsgCommandComplete); decodeCommandTag(t, got.Payload) != "SET" {
		t.Fatalf("SET tag = %q", decodeCommandTag(t, got.Payload))
	}
	if got := h.expect(MsgParameterStatus); string(got.Payload) == "" {
		t.Fatal("ParameterStatus kosong setelah SET")
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(qSimple(t, `SHOW application_name`))
	fields := decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 1 || fields[0].Name != "application_name" || fields[0].TypeOID != OIDText {
		t.Fatalf("SHOW RowDescription = %+v", fields)
	}
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"uji-klien"})
	if got := h.expect(MsgCommandComplete); decodeCommandTag(t, got.Payload) != "SHOW" {
		t.Fatalf("SHOW tag = %q", decodeCommandTag(t, got.Payload))
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_extendedShowSetSessionSetting(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(
		qParse(t, "s_set", `SET application_name TO 'uji-extended'`, nil),
		qDescribe(t, 'S', "s_set"),
		qBind(t, "p_set", "s_set", nil, nil, nil),
		qExecute(t, "p_set", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgParameterDescription)
	h.expect(MsgNoData)
	h.expect(MsgBindComplete)
	status := h.expect(MsgParameterStatus).Payload
	if string(status) != "application_name\x00uji-extended\x00" {
		t.Fatalf("ParameterStatus = %q", status)
	}
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SET" {
		t.Fatalf("SET tag = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(
		qParse(t, "s_show", `SHOW application_name`, nil),
		qDescribe(t, 'S', "s_show"),
		qBind(t, "p_show", "s_show", nil, nil, nil),
		qExecute(t, "p_show", 1),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgParameterDescription)
	if fields := decodeRowDescription(t, h.expect(MsgRowDescription).Payload); len(fields) != 1 || fields[0].TypeOID != OIDText {
		t.Fatalf("SHOW statement metadata = %+v", fields)
	}
	h.expect(MsgBindComplete)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"uji-extended"})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SHOW" {
		t.Fatalf("SHOW tag = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_simpleEmptyDanPemulihanError(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, " ; -- hanya komentar"))
	h.expect(MsgEmptyQuery)
	assertReady(t, h.readMsg(), 'I')

	h.send(qSimple(t, `SELECT 1; SELECT * FROM tabel_hilang; SELECT 2`))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"1"})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 1" {
		t.Fatalf("tag = %q", tag)
	}
	fields := h.readError()
	if fields['S'] != "ERROR" || fields['V'] != "ERROR" || fields['C'] != "42P01" {
		t.Fatalf("ErrorResponse = %+v", fields)
	}
	if !strings.Contains(fields['M'], "tabel tidak ada") {
		t.Fatalf("pesan error = %q", fields['M'])
	}
	assertReady(t, h.readMsg(), 'I')

	// Koneksi tetap hidup setelah ErrorResponse severity ERROR.
	h.send(qSimple(t, `SELECT 2`))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"2"})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 1" {
		t.Fatalf("tag = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_simpleSQLPrepared(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, `PREPARE q (INT) AS SELECT nama FROM items WHERE id = $1;
		EXECUTE q (1);
		DEALLOCATE PREPARE q`))
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "PREPARE" {
		t.Fatalf("tag = %q", tag)
	}
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"satu"})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "EXECUTE" {
		t.Fatalf("tag = %q", tag)
	}
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "DEALLOCATE" {
		t.Fatalf("tag = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_extendedTextPipelineDescribeMaxRows(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	query := `SELECT id, nama, aktif FROM items WHERE id >= $1 AND aktif = $2 ORDER BY id`
	h.send(
		qParse(t, "s_pilih", query, []uint32{OIDInt8, OIDBool}),
		qDescribe(t, 'S', "s_pilih"),
		qBind(t, "p1", "s_pilih", []int16{0}, []BindParam{textParam("1"), textParam("t")}, nil),
		qDescribe(t, 'P', "p1"),
		qExecute(t, "p1", 1),
		qExecute(t, "p1", 0),
		qExecute(t, "p1", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	oids := decodeParameterDescription(t, h.expect(MsgParameterDescription).Payload)
	if len(oids) != 2 || oids[0] != OIDInt8 || oids[1] != OIDBool {
		t.Fatalf("ParameterDescription = %v", oids)
	}
	fields := decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 3 || fields[0].Name != "id" || fields[0].TypeOID != OIDInt8 ||
		fields[1].TypeOID != OIDText || fields[2].TypeOID != OIDBool {
		t.Fatalf("RowDescription statement = %+v", fields)
	}
	h.expect(MsgBindComplete)
	portalFields := decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	for i := range portalFields {
		if portalFields[i].Format != 0 {
			t.Fatalf("format portal kolom %d = %d", i, portalFields[i].Format)
		}
	}
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"1", "satu", "t"})
	h.expect(MsgPortalSuspended)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"3", "tiga", "t"})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 2" {
		t.Fatalf("tag = %q", tag)
	}
	// Execute ulang portal yang sudah selesai dalam transaksi yang sama
	// mengembalikan tag yang sama.
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 2" {
		t.Fatalf("tag execute ulang = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')

	// Sync menutup transaksi implisit sekaligus portalnya.
	h.send(qExecute(t, "p1", 0), EncodeSync())
	fieldsErr := h.readError()
	if fieldsErr['S'] != "ERROR" || fieldsErr['C'] != "42P01" {
		t.Fatalf("portal setelah Sync = %+v", fieldsErr)
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(qClose(t, 'P', "p1"), qClose(t, 'S', "s_pilih"), qClose(t, 'S', "tidak_ada"), EncodeSync())
	h.expect(MsgCloseComplete)
	h.expect(MsgCloseComplete)
	h.expect(MsgCloseComplete)
	assertReady(t, h.readMsg(), 'I')

	h.send(qBind(t, "p2", "s_pilih", nil, nil, nil), EncodeSync())
	fieldsErr = h.readError()
	if fieldsErr['S'] != "ERROR" || fieldsErr['C'] != "42P01" {
		t.Fatalf("error statement hilang = %+v", fieldsErr)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_extendedBinaryFormat(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	var idParam [8]byte
	binary.BigEndian.PutUint64(idParam[:], 1)
	query := `SELECT id, aktif, harga, data, dibuat, kode FROM items WHERE id = $1`
	h.send(
		qParse(t, "s_bin", query, []uint32{OIDInt8}),
		qBind(t, "p_bin", "s_bin",
			[]int16{1},
			[]BindParam{{Value: idParam[:]}},
			[]int16{1}),
		qDescribe(t, 'P', "p_bin"),
		qExecute(t, "p_bin", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	fields := decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 6 {
		t.Fatalf("jumlah kolom = %d", len(fields))
	}
	for i := range fields {
		if fields[i].Format != 1 {
			t.Fatalf("format kolom %d = %d, mau 1", i, fields[i].Format)
		}
	}
	cells := decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)
	if len(cells) != 6 {
		t.Fatalf("jumlah sel = %d", len(cells))
	}
	if len(cells[0].Data) != 8 || binary.BigEndian.Uint64(cells[0].Data) != 1 {
		t.Fatalf("id biner = %x", cells[0].Data)
	}
	if len(cells[1].Data) != 1 || cells[1].Data[0] != 1 {
		t.Fatalf("bool biner = %x", cells[1].Data)
	}
	numText, err := decodeNumericBinary(cells[2].Data)
	if err != nil || numText != "12.5" {
		t.Fatalf("numeric biner = %q, %v", numText, err)
	}
	if !bytes.Equal(cells[3].Data, []byte{0x01, 0x02}) {
		t.Fatalf("bytea biner = %x", cells[3].Data)
	}
	wantTS := int64(1767323045_000_000) - pgEpochMicros
	if got := int64(binary.BigEndian.Uint64(cells[4].Data)); got != wantTS {
		t.Fatalf("timestamp biner = %d, mau %d", got, wantTS)
	}
	wantUUID := []byte{0x12, 0x34, 0x56, 0x78, 0x12, 0x34, 0x56, 0x78, 0x12, 0x34, 0x56, 0x78, 0x12, 0x34, 0x56, 0x78}
	if !bytes.Equal(cells[5].Data, wantUUID) {
		t.Fatalf("uuid biner = %x", cells[5].Data)
	}
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 1" {
		t.Fatalf("tag = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_extendedBinaryParameterInt4DanNumeric(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	var i4 [4]byte
	binary.BigEndian.PutUint32(i4[:], 42)
	h.send(
		qParse(t, "s_i4", `SELECT $1 AS n`, []uint32{OIDInt4}),
		qBind(t, "p_i4", "s_i4", []int16{1}, []BindParam{{Value: i4[:]}}, nil),
		qExecute(t, "p_i4", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"42"})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 1" {
		t.Fatalf("tag = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')

	numBin, err := encodeNumericBinary("12.34")
	if err != nil {
		t.Fatal(err)
	}
	h.send(
		qParse(t, "s_num", `SELECT CAST($1 AS NUMERIC) AS n`, []uint32{OIDNumeric}),
		qBind(t, "p_num", "s_num", []int16{1}, []BindParam{{Value: numBin}}, nil),
		qExecute(t, "p_num", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"12.34"})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 1" {
		t.Fatalf("tag = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_extendedDMLDescribeNoDataInference(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	// Parameter tanpa OID eksplisit disimpulkan dari skema.
	h.send(
		qParse(t, "s_ins", `INSERT INTO items (id, nama, aktif) VALUES ($1, $2, $3) RETURNING id, nama`, nil),
		qDescribe(t, 'S', "s_ins"),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	oids := decodeParameterDescription(t, h.expect(MsgParameterDescription).Payload)
	wantOIDs := []uint32{OIDInt8, OIDText, OIDBool}
	if len(oids) != len(wantOIDs) {
		t.Fatalf("OIDs = %v", oids)
	}
	for i := range wantOIDs {
		if oids[i] != wantOIDs[i] {
			t.Fatalf("OID parameter %d = %d, mau %d", i, oids[i], wantOIDs[i])
		}
	}
	fields := decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 2 || fields[0].Name != "id" || fields[0].TypeOID != OIDInt8 ||
		fields[1].Name != "nama" || fields[1].TypeOID != OIDText {
		t.Fatalf("RowDescription RETURNING = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(
		qBind(t, "p_ins", "s_ins", nil,
			[]BindParam{textParam("9"), textParam("sembilan"), textParam("t")}, nil),
		qDescribe(t, 'P', "p_ins"),
		qExecute(t, "p_ins", 0),
		qExecute(t, "p_ins", 0),
		EncodeSync(),
	)
	h.expect(MsgBindComplete)
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"9", "sembilan"})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "INSERT 0 1" {
		t.Fatalf("tag INSERT = %q", tag)
	}
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "INSERT 0 1" {
		t.Fatalf("tag Execute ulang = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(
		qParse(t, "s_upd", `UPDATE items SET nama = $1 WHERE id = $2`, nil),
		qDescribe(t, 'S', "s_upd"),
		qBind(t, "p_upd", "s_upd", nil, []BindParam{textParam("baru"), textParam("9")}, nil),
		qDescribe(t, 'P', "p_upd"),
		qExecute(t, "p_upd", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	oids = decodeParameterDescription(t, h.expect(MsgParameterDescription).Payload)
	if len(oids) != 2 || oids[0] != OIDText || oids[1] != OIDInt8 {
		t.Fatalf("OIDs UPDATE = %v", oids)
	}
	h.expect(MsgNoData)
	h.expect(MsgBindComplete)
	h.expect(MsgNoData)
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "UPDATE 1" {
		t.Fatalf("tag UPDATE = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')

	// DML tanpa RETURNING tetap tanpa RowDescription.
	h.send(
		qParse(t, "s_del", `DELETE FROM items WHERE id = $1`, []uint32{OIDInt8}),
		qBind(t, "p_del", "s_del", nil, []BindParam{textParam("9")}, nil),
		qExecute(t, "p_del", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "DELETE 1" {
		t.Fatalf("tag DELETE = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_extendedError_flushSebelumSync(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	// asyncpg menunggu jawaban Parse/Describe sebelum memutuskan untuk Bind.
	h.send(
		qParse(t, "bad", "SELECT * FROM missing_table", nil),
		qDescribe(t, 'S', "bad"),
		EncodeFlush(),
	)
	if fields := h.readError(); fields['C'] != "42P01" {
		t.Fatalf("error sebelum Sync = %+v", fields)
	}
	// Flush tidak boleh mengakhiri siklus atau mengaktifkan kembali Parse.
	h.send(qParse(t, "ok", "SELECT 1", nil), EncodeSync())
	assertReady(t, h.readMsg(), 'I')
	h.send(qParse(t, "ok", "SELECT 1", nil), EncodeSync())
	h.expect(MsgParseComplete)
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_extendedErrorSkipSampaiSync(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	// Parse rusak: Bind/Execute setelahnya diabaikan sampai Sync.
	h.send(
		qParse(t, "", `SELECT FROM`, nil),
		qBind(t, "", "", nil, nil, nil),
		qExecute(t, "", 0),
		EncodeSync(),
	)
	fields := h.readError()
	if fields['S'] != "ERROR" || fields['C'] != "42601" {
		t.Fatalf("error Parse = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'I')

	// Nilai parameter teks tidak valid untuk INT.
	h.send(
		qParse(t, "s_e", `SELECT id FROM items WHERE id = $1`, []uint32{OIDInt8}),
		qBind(t, "p_e", "s_e", nil, []BindParam{textParam("abc")}, nil),
		qExecute(t, "p_e", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	fields = h.readError()
	if fields['S'] != "ERROR" || fields['C'] != "22P02" {
		t.Fatalf("error parameter = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'I')

	// Jumlah parameter Bind salah -> pelanggaran protokol 08P01.
	h.send(
		qBind(t, "p_bad", "s_e", nil, nil, nil),
		EncodeSync(),
	)
	fields = h.readError()
	if fields['S'] != "ERROR" || fields['C'] != "08P01" {
		t.Fatalf("error Bind count = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'I')

	// Koneksi tetap dapat memproses query baru.
	h.send(qSimple(t, `SELECT count(*) FROM items`))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"3"})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 1" {
		t.Fatalf("tag = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_extendedEmptyQuery(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(
		qParse(t, "", "", nil),
		qDescribe(t, 'S', ""),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	if oids := decodeParameterDescription(t, h.expect(MsgParameterDescription).Payload); len(oids) != 0 {
		t.Fatalf("OIDs = %v", oids)
	}
	h.expect(MsgNoData)
	assertReady(t, h.readMsg(), 'I')

	h.send(
		qBind(t, "", "", nil, nil, nil),
		qExecute(t, "", 0),
		EncodeSync(),
	)
	h.expect(MsgBindComplete)
	h.expect(MsgEmptyQuery)
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_extendedFlushDanCloseStatement(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(
		qParse(t, "s_f", `SELECT 1 AS x`, nil),
		qBind(t, "p_f", "s_f", nil, nil, nil),
		qExecute(t, "p_f", 0),
		EncodeFlush(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"1"})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 1" {
		t.Fatalf("tag = %q", tag)
	}
	// Flush tidak mengirim ReadyForQuery; Sync berikutnya yang menutup siklus.
	h.send(EncodeSync())
	assertReady(t, h.readMsg(), 'I')

	// Parse nama ganda ditolak lalu Close memungkinkan nama dipakai kembali.
	h.send(
		qParse(t, "s_f", `SELECT 2`, nil),
		EncodeSync(),
	)
	fields := h.readError()
	if fields['S'] != "ERROR" {
		t.Fatalf("error Parse ganda = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(qClose(t, 'S', "s_f"), EncodeSync())
	h.expect(MsgCloseComplete)
	assertReady(t, h.readMsg(), 'I')

	h.send(
		qParse(t, "s_f", `SELECT 2 AS y`, nil),
		qBind(t, "p_f2", "s_f", nil, nil, nil),
		qExecute(t, "p_f2", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	h.expect(MsgBindComplete)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"2"})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 1" {
		t.Fatalf("tag = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_extendedDDLFallback(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(
		qParse(t, "s_ddl", `CREATE TABLE sementara (id INT PRIMARY KEY)`, nil),
		qDescribe(t, 'S', "s_ddl"),
		qBind(t, "p_ddl", "s_ddl", nil, nil, nil),
		qExecute(t, "p_ddl", 0),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	if oids := decodeParameterDescription(t, h.expect(MsgParameterDescription).Payload); len(oids) != 0 {
		t.Fatalf("OIDs DDL = %v", oids)
	}
	h.expect(MsgNoData)
	h.expect(MsgBindComplete)
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "CREATE TABLE" {
		t.Fatalf("tag DDL = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(
		qParse(t, "s_ddl_err", `DROP TABLE sementara`, []uint32{OIDInt8}),
		EncodeSync(),
	)
	fields := h.readError()
	if fields['S'] != "ERROR" || fields['C'] != "42601" {
		t.Fatalf("error DDL berparameter = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_bindMenolakFormatTidakValidDanStatementHilang(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(
		qBind(t, "p", "tidak_ada", nil, nil, nil),
		EncodeSync(),
	)
	fields := h.readError()
	if fields['S'] != "ERROR" || fields['C'] != "42P01" {
		t.Fatalf("error Bind statement hilang = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(
		qParse(t, "s_one", `SELECT $1 AS a`, []uint32{OIDInt8}),
		EncodeSync(),
	)
	h.expect(MsgParseComplete)
	assertReady(t, h.readMsg(), 'I')

	// Dua kode format untuk satu parameter ditolak sebagai protokol.
	h.send(
		qBind(t, "p", "s_one", []int16{0, 0}, []BindParam{textParam("1")}, nil),
		EncodeSync(),
	)
	fields = h.readError()
	if fields['C'] != "08P01" {
		t.Fatalf("error format = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_describePortalHilangDanTerminate(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qDescribe(t, 'P', "tidak_ada"), EncodeSync())
	fields := h.readError()
	if fields['S'] != "ERROR" {
		t.Fatalf("error Describe portal = %+v", fields)
	}
	assertReady(t, h.readMsg(), 'I')

	h.send(EncodeTerminate())
	if err := h.waitDone(); err != nil {
		t.Fatalf("Serve Terminate = %v", err)
	}
}

func TestQuery_terminateDenganPayloadFatal(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	raw, err := encodeMessageBytes(MsgTerminate, []byte{1})
	if err != nil {
		t.Fatal(err)
	}
	h.send(raw)
	fields := h.readError()
	if fields['S'] != "FATAL" || fields['C'] != "08P01" {
		t.Fatalf("ErrorResponse = %+v", fields)
	}
	serr := h.waitDone()
	if !errs.Is(serr, "IC4001") {
		t.Fatalf("Serve error = %v, mau IC4001", serr)
	}
}

func TestQuery_pesanFrontendTidakDikenalFatal(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	raw, err := encodeMessageBytes(MsgType('!'), nil)
	if err != nil {
		t.Fatal(err)
	}
	h.send(raw)
	fields := h.readError()
	if fields['S'] != "FATAL" || fields['C'] != "08P01" {
		t.Fatalf("ErrorResponse = %+v", fields)
	}
	if err := h.waitDone(); !errs.Is(err, "IC4001") {
		t.Fatalf("Serve error = %v", err)
	}
}

func TestQuery_serveValidasiArgumen(t *testing.T) {
	client, server := pipePair()
	defer func() { _ = client.Close(); _ = server.Close() }()
	ctx := context.Background()

	var nilConn *Conn
	if err := nilConn.Serve(ctx, &sql.Session{}); !errs.Is(err, "IC4002") {
		t.Fatalf("nil Conn error = %v", err)
	}
	conn := &Conn{conn: server}
	if err := conn.Serve(ctx, nil); !errs.Is(err, "IC2004") {
		t.Fatalf("session nil error = %v", err)
	}
	// context nil harus ditolak sebelum menulis apa pun.
	var nilCtx context.Context
	if err := conn.Serve(nilCtx, &sql.Session{}); !errs.Is(err, "IC2004") {
		t.Fatalf("ctx nil error = %v", err)
	}
}

func TestQuery_decoderMenolakPayloadRusak(t *testing.T) {
	if _, err := DecodeQuery([]byte("SELECT 1")); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeQuery tanpa NUL = %v", err)
	}
	if _, err := DecodeQuery([]byte("SELECT 1\x00x")); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeQuery data berlebih = %v", err)
	}
	if _, err := DecodeQuery([]byte{0xff, 0}); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeQuery UTF-8 rusak = %v", err)
	}
	if _, err := DecodeQuery(append([]byte(strings.Repeat("a", MaxQueryLength+1)), 0)); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeQuery terlalu panjang = %v", err)
	}

	if _, err := DecodeParse([]byte("s\x00SELECT 1\x00")); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeParse terpotong = %v", err)
	}
	badParse := append([]byte("s\x00SELECT 1\x00"), 0xff, 0xff)
	if _, err := DecodeParse(badParse); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeParse jumlah negatif = %v", err)
	}
	truncOID := append([]byte("s\x00SELECT 1\x00"), 0, 1, 0, 0)
	if _, err := DecodeParse(truncOID); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeParse OID terpotong = %v", err)
	}

	// Bind: format parameter tidak valid, panjang negatif, data berlebih.
	badFormat := []byte("\x00\x00\x00\x01\x00\x00\x02\x00\x00\x00\x00")
	if _, err := DecodeBind(badFormat); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeBind format = %v", err)
	}
	badLen := []byte("\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\xff\xff\xff\xfe")
	if _, err := DecodeBind(badLen); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeBind panjang = %v", err)
	}
	nullParam := []byte("\x00\x00\x00\x00\x00\x01\xff\xff\xff\xff\x00\x00")
	m, err := DecodeBind(nullParam)
	if err != nil || len(m.Params) != 1 || !m.Params[0].Null {
		t.Fatalf("DecodeBind NULL = %+v, %v", m, err)
	}
	extra := append(append([]byte(nil), nullParam...), 0)
	if _, err := DecodeBind(extra); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeBind data berlebih = %v", err)
	}

	if _, err := DecodeDescribe(nil); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeDescribe kosong = %v", err)
	}
	if _, err := DecodeDescribe([]byte{'X', 0}); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeDescribe target = %v", err)
	}
	if _, err := DecodeExecute([]byte("\x00\xff\xff\xff\xff")); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeExecute negatif = %v", err)
	}
	if _, err := DecodeClose([]byte{'Q', 0}); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeClose target = %v", err)
	}

	// Encoder juga menolak masukan tidak valid.
	if _, err := EncodeSimpleQuery("\xff"); !errs.Is(err, "IC4001") {
		t.Fatalf("EncodeSimpleQuery UTF-8 = %v", err)
	}
	if _, err := EncodeParse("s", "SELECT 1", make([]uint32, maxFormatCodes+1)); !errs.Is(err, "IC4001") {
		t.Fatalf("EncodeParse OID berlebih = %v", err)
	}
	if _, err := EncodeBind("", "", []int16{2}, nil, nil); !errs.Is(err, "IC4001") {
		t.Fatalf("EncodeBind format = %v", err)
	}
	if _, err := EncodeExecute("", 1<<31); !errs.Is(err, "IC4001") {
		t.Fatalf("EncodeExecute maxRows = %v", err)
	}
}

func TestQuery_numericBinaryRoundtripDanValidasi(t *testing.T) {
	cases := []string{
		"0", "0.00", "0.5", "12.50", "-7.25", "10000", "0.00005",
		"12345678901234567890.123456789", "-99999999999999999999.999999",
	}
	for _, src := range cases {
		raw, err := encodeNumericBinary(src)
		if err != nil {
			t.Fatalf("encodeNumericBinary(%q): %v", src, err)
		}
		got, err := decodeNumericBinary(raw)
		if err != nil {
			t.Fatalf("decodeNumericBinary(%q): %v", src, err)
		}
		if got != src {
			t.Fatalf("roundtrip numeric %q = %q", src, got)
		}
	}
	if _, err := encodeNumericBinary("1e3"); !errs.Is(err, "IC3010") {
		t.Fatalf("encodeNumericBinary eksponen = %v", err)
	}
	if _, err := encodeNumericBinary(""); !errs.Is(err, "IC3010") {
		t.Fatalf("encodeNumericBinary kosong = %v", err)
	}
	valid, err := encodeNumericBinary("12.34")
	if err != nil {
		t.Fatal(err)
	}
	invalid := [][]byte{
		nil,
		{0, 0, 0, 0, 0, 0, 0, 0, 0},
		{0, 0, 0, 1, 0, 0, 0x40, 0, 0, 0, 1, 0},
		{0, 1, 0, 0, 0, 0, 0, 0, 0x27, 0x11},
		{0x80, 0, 0, 0, 0, 0, 0, 0, 0, 0},
		append(append([]byte(nil), valid...), 0, 0),
	}
	for i, raw := range invalid {
		if _, err := decodeNumericBinary(raw); !errs.Is(err, "IC3010") {
			t.Fatalf("invalid numeric %d = %v, mau IC3010", i, err)
		}
	}
}

func TestQuery_decodeParamBinerDanTeks(t *testing.T) {
	cases := []struct {
		name  string
		oid   uint32
		ct    sql.ColumnType
		fmt   int16
		raw   []byte
		null  bool
		kind  sql.ValueKind
		check func(t *testing.T, v sql.Value)
	}{
		{
			name: "bool_biner", oid: OIDBool, ct: sql.ColumnType{Kind: sql.DataBool}, fmt: 1, raw: []byte{0},
			kind: sql.ValueBool, check: func(t *testing.T, v sql.Value) {
				if v.Bool {
					t.Fatal("bool harus false")
				}
			},
		},
		{
			name: "int2_biner", oid: OIDInt2, ct: sql.ColumnType{Kind: sql.DataInt}, fmt: 1, raw: []byte{0xff, 0xfe},
			kind: sql.ValueInt, check: func(t *testing.T, v sql.Value) {
				if v.Int != -2 {
					t.Fatalf("int2 = %d", v.Int)
				}
			},
		},
		{
			name: "float8_biner", oid: OIDFloat8, ct: sql.ColumnType{Kind: sql.DataNumeric}, fmt: 1,
			raw:  []byte{0x40, 0x24, 0, 0, 0, 0, 0, 0},
			kind: sql.ValueNumeric, check: func(t *testing.T, v sql.Value) {
				if v.Num == nil || v.Num.String() != "10" {
					t.Fatalf("float8 = %+v", v.Num)
				}
			},
		},
		{
			name: "timestamp_biner", oid: OIDTimestamptz, ct: sql.ColumnType{Kind: sql.DataTimestamp}, fmt: 1,
			raw:  []byte{1, 0, 0, 0, 0, 0, 0, 0},
			kind: sql.ValueTimestamp, check: func(t *testing.T, v sql.Value) {
				if v.Int != pgEpochMicros+(1<<56) {
					t.Fatalf("timestamp = %d", v.Int)
				}
			},
		},
		{
			name: "uuid_biner", oid: OIDUUID, ct: sql.ColumnType{Kind: sql.DataUUID}, fmt: 1,
			raw:  bytes.Repeat([]byte{0xab}, 16),
			kind: sql.ValueUUID, check: func(t *testing.T, v sql.Value) {
				if v.UUID[0] != 0xab || v.UUID[15] != 0xab {
					t.Fatalf("uuid = %x", v.UUID)
				}
			},
		},
		{
			name: "bytea_teks_hex", oid: OIDBytea, ct: sql.ColumnType{Kind: sql.DataBytes}, fmt: 0,
			raw: []byte(`\x0102`), kind: sql.ValueBytes, check: func(t *testing.T, v sql.Value) {
				if !bytes.Equal(v.Raw, []byte{1, 2}) {
					t.Fatalf("bytea = %x", v.Raw)
				}
			},
		},
		{
			name: "teks_dari_oid_unknown", oid: OIDInt8, ct: sql.ColumnType{}, fmt: 0,
			raw: []byte("123"), kind: sql.ValueInt, check: func(t *testing.T, v sql.Value) {
				if v.Int != 123 {
					t.Fatalf("nilai = %d", v.Int)
				}
			},
		},
		{
			name: "null", oid: OIDInt8, ct: sql.ColumnType{Kind: sql.DataInt}, fmt: 1, null: true,
			kind: sql.ValueNull,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, err := decodeBindParam(tc.oid, tc.ct, tc.fmt, tc.raw, tc.null)
			if err != nil {
				t.Fatal(err)
			}
			if v.Kind != tc.kind {
				t.Fatalf("Kind = %v, mau %v", v.Kind, tc.kind)
			}
			if tc.check != nil {
				tc.check(t, v)
			}
		})
	}

	if _, err := decodeBindParam(OIDInt8, sql.ColumnType{Kind: sql.DataInt}, 0, []byte("abc"), false); !errs.Is(err, "IC3010") {
		t.Fatalf("int teks tidak valid = %v", err)
	}
	if _, err := decodeBindParam(OIDInt8, sql.ColumnType{Kind: sql.DataInt}, 1, []byte{1, 2}, false); !errs.Is(err, "IC3010") {
		t.Fatalf("int biner pendek = %v", err)
	}
	if _, err := decodeBindParam(OIDText, sql.ColumnType{Kind: sql.DataText}, 0, []byte{0xff}, false); !errs.Is(err, "IC3010") {
		t.Fatalf("teks UTF-8 rusak = %v", err)
	}
	if _, err := decodeBindParam(OIDUUID, sql.ColumnType{Kind: sql.DataUUID}, 1, []byte{1}, false); !errs.Is(err, "IC3010") {
		t.Fatalf("uuid biner pendek = %v", err)
	}
}

func TestQuery_encodeValueTipe(t *testing.T) {
	ts := int64(1767323045_000_000)
	uuid, err := sql.ParseUUID("12345678-1234-5678-1234-567812345678")
	if err != nil {
		t.Fatal(err)
	}
	num, err := sql.ParseDecimal("12.50")
	if err != nil {
		t.Fatal(err)
	}
	values := []struct {
		name string
		v    sql.Value
		ct   sql.ColumnType
		want []byte
	}{
		{"bool_true", sql.NewBoolValue(true), sql.ColumnType{Kind: sql.DataBool}, []byte("t")},
		{"bool_false", sql.NewBoolValue(false), sql.ColumnType{Kind: sql.DataBool}, []byte("f")},
		{"int", sql.NewIntValue(-42), sql.ColumnType{Kind: sql.DataInt}, []byte("-42")},
		{"text", sql.NewTextValue("halo"), sql.ColumnType{Kind: sql.DataText}, []byte("halo")},
		{"bytes", sql.NewBytesValue([]byte{1, 2}), sql.ColumnType{Kind: sql.DataBytes}, []byte(`\x0102`)},
		{"timestamp", sql.NewTimestampValue(ts), sql.ColumnType{Kind: sql.DataTimestamp}, []byte("2026-01-02 03:04:05")},
		{"numeric", sql.NewNumericValue(num), sql.ColumnType{Kind: sql.DataNumeric}, []byte("12.5")},
		{"uuid", sql.NewUUIDValue(uuid), sql.ColumnType{Kind: sql.DataUUID}, []byte("12345678-1234-5678-1234-567812345678")},
		{"unknown_jadi_teks", sql.NewIntValue(7), sql.ColumnType{}, []byte("7")},
		{"null", sql.NullValue(), sql.ColumnType{Kind: sql.DataInt}, nil},
	}
	for _, tc := range values {
		t.Run(tc.name, func(t *testing.T) {
			got, err := encodeValue(tc.v, tc.ct, 0)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("encodeValue = %q, mau %q", got, tc.want)
			}
		})
	}
	if _, err := encodeValue(sql.NewIntValue(1), sql.ColumnType{Kind: sql.DataUUID}, 0); err == nil {
		t.Fatal("encodeValue harus menolak cast INT ke UUID")
	}
}

func numericStable(text string) (string, []byte, error) {
	raw, err := encodeNumericBinary(text)
	if err != nil {
		return "", nil, err
	}
	decoded, err := decodeNumericBinary(raw)
	if err != nil {
		return "", nil, err
	}
	return decoded, raw, nil
}

func mustNumericRaw(t *testing.T, text string) []byte {
	t.Helper()
	raw, err := encodeNumericBinary(text)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func FuzzQueryDecoder(f *testing.F) {
	simple, _ := EncodeSimpleQuery("SELECT 1")
	parse, _ := EncodeParse("s", "SELECT $1", []uint32{OIDInt8})
	bind, _ := EncodeBind("p", "s", []int16{0}, []BindParam{{Value: []byte("1")}}, []int16{1})
	desc, _ := EncodeDescribe('S', "s")
	exec, _ := EncodeExecute("p", 10)
	closeRaw, _ := EncodeClose('P', "p")
	copyData, _ := EncodeCopyData([]byte("1\ta\n"))
	copyFail, _ := EncodeCopyFail("batal")
	numSeed, _ := encodeNumericBinary("12.50")
	f.Add(byte(0), simple[5:], "12.50", numSeed)
	f.Add(byte(1), parse[5:], "-7.25", numSeed)
	f.Add(byte(2), bind[5:], "0", []byte{})
	f.Add(byte(3), desc[5:], "abc", []byte{0, 0})
	f.Add(byte(4), exec[5:], "", []byte{})
	f.Add(byte(5), closeRaw[5:], "999999999999999999999999.9999", []byte{0, 1, 0, 0, 0, 0, 0, 0, 0, 1})
	f.Add(byte(6), copyData[5:], "1.5", []byte{})
	f.Add(byte(7), copyFail[5:], "batal", []byte{})
	f.Add(byte(8), []byte{}, "", []byte{})
	f.Add(byte(0), []byte("SELECT c.relname FROM pg_catalog.pg_class c WHERE c.relkind IN ('r') AND c.relname OPERATOR(pg_catalog.~) '^(nama_.*)$' COLLATE pg_catalog.default AND pg_catalog.pg_table_is_visible(c.oid)\x00"), "", []byte{})

	f.Fuzz(func(t *testing.T, kind byte, payload []byte, numSrc string, numRaw []byte) {
		if len(payload) > 4096 {
			payload = payload[:4096]
		}
		if len(numSrc) > 128 {
			numSrc = numSrc[:128]
		}
		if len(numRaw) > 256 {
			numRaw = numRaw[:256]
		}
		var err error
		switch kind % 9 {
		case 0:
			var query string
			query, err = DecodeQuery(payload)
			if err == nil {
				_ = rewritePSQLQuery(query)
			}
		case 1:
			_, err = DecodeParse(payload)
		case 2:
			_, err = DecodeBind(payload)
		case 3:
			_, err = DecodeDescribe(payload)
		case 4:
			_, err = DecodeExecute(payload)
		case 5:
			_, err = DecodeClose(payload)
		case 6:
			_, err = DecodeCopyData(payload)
		case 7:
			_, err = DecodeCopyFail(payload)
		default:
			err = DecodeCopyDone(payload)
		}
		if err != nil && !errs.Is(err, "IC4001") {
			t.Fatalf("error decoder bukan IC4001: %v", err)
		}

		if raw, encErr := encodeNumericBinary(numSrc); encErr == nil {
			text, decErr := decodeNumericBinary(raw)
			if decErr != nil {
				t.Fatalf("decode hasil encode %q: %v", numSrc, decErr)
			}
			text2, raw2, decErr2 := numericStable(text)
			if decErr2 != nil {
				t.Fatalf("roundtrip numeric %q: %v", numSrc, decErr2)
			}
			text3, _, decErr3 := numericStable(text2)
			if decErr3 != nil || text3 != text2 || !bytes.Equal(raw2, mustNumericRaw(t, text2)) {
				t.Fatalf("numeric tidak stabil %q -> %q -> %q (%v)", numSrc, text2, text3, decErr3)
			}
		}
		if text, decErr := decodeNumericBinary(numRaw); decErr == nil {
			text2, _, err2 := numericStable(text)
			if err2 != nil {
				t.Fatalf("encode hasil decode %q: %v", text, err2)
			}
			text3, _, err3 := numericStable(text2)
			if err3 != nil || text3 != text2 {
				t.Fatalf("numeric raw tidak stabil %q -> %q (%v)", text2, text3, err3)
			}
		} else if !errs.Is(decErr, "IC3010") {
			t.Fatalf("error decode numeric bukan IC3010: %v", decErr)
		}
	})
}

func TestQuery_pemetaanSQLSTATE(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	cases := []struct {
		src   string
		state string
		pos   string
	}{
		{`SELECT * FROM tidak_ada`, "42P01", ""},
		{`SELECT tidak_ada FROM items`, "42703", ""},
		{`SELECT FROM`, "42601", "8"},
		{`INSERT INTO items (id) VALUES (1)`, "23505", ""},
		{`SELECT 1 / 0`, "22012", ""},
		{`SELECT 1 + 'x'`, "22P02", ""},
		{`SELECT 9223372036854775807 + 1`, "22003", ""},
		{`SELECT tidak_ada(1)`, "0A000", ""},
	}
	for _, tc := range cases {
		t.Run(tc.src, func(t *testing.T) {
			h.send(qSimple(t, tc.src))
			fields := h.readError()
			if fields['S'] != "ERROR" || fields['C'] != tc.state {
				t.Fatalf("error %q = %+v, mau SQLSTATE %s", tc.src, fields, tc.state)
			}
			if tc.pos != "" {
				if fields['P'] != tc.pos || fields['H'] == "" {
					t.Fatalf("posisi/hint error %q = %+v", tc.src, fields)
				}
			}
			assertReady(t, h.readMsg(), 'I')
		})
	}

	// Parse Extended memakai posisi karakter 1-based pada sumber UTF-8.
	src := "SELECT '😀' FROM"
	h.send(qParse(t, "s_pos", src, nil), EncodeSync())
	fields := h.readError()
	wantPos := strconv.Itoa(utf8.RuneCountInString(src) + 1)
	if fields['S'] != "ERROR" || fields['C'] != "42601" || fields['P'] != wantPos || fields['H'] == "" {
		t.Fatalf("error Parse posisi = %+v, mau P=%s", fields, wantPos)
	}
	assertReady(t, h.readMsg(), 'I')

	// Koneksi tetap dapat memproses query setelah seluruh error di atas.
	h.send(qSimple(t, `SELECT count(*) FROM items`))
	h.expect(MsgRowDescription)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, h.expect(MsgDataRow).Payload)), []string{"3"})
	if tag := decodeCommandTag(t, h.expect(MsgCommandComplete).Payload); tag != "SELECT 1" {
		t.Fatalf("tag = %q", tag)
	}
	assertReady(t, h.readMsg(), 'I')
}

func TestQuery_errorStoreTertutupMenjadi08006(t *testing.T) {
	fs := vfs.NewMem()
	db, err := kv.Open("data", &kv.Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	c, err := sql.OpenCatalog(&sql.KVStore{DB: db})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	s, err := sql.NewSession(c, &sql.KVStore{DB: db})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err := s.ExecuteSQL(context.Background(), `CREATE TABLE t (id INT)`, sql.Postgres); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	h, _ := startQueryHarness(t, s)
	defer h.stop()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	h.send(qSimple(t, `SELECT * FROM t`))
	fields := h.readError()
	if fields['S'] != "ERROR" || fields['C'] != "08006" || fields['M'] != "koneksi gagal" {
		t.Fatalf("error store tertutup = %+v", fields)
	}
	if strings.Contains(fields['M'], "ditutup") {
		t.Fatalf("detail internal bocor: %q", fields['M'])
	}
	assertReady(t, h.readMsg(), 'I')
}
