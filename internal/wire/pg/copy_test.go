package pg

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/sql"
)

func mustEncodeCopyData(t *testing.T, data []byte) []byte {
	t.Helper()
	b, err := EncodeCopyData(data)
	if err != nil {
		t.Fatalf("EncodeCopyData: %v", err)
	}
	return b
}

func decodeCopyResponsePayload(t *testing.T, payload []byte) (int16, []int16) {
	t.Helper()
	if len(payload) < 3 {
		t.Fatalf("CopyResponse pendek: %x", payload)
	}
	format := int16(payload[0])
	if format != 0 && format != 1 {
		t.Fatalf("format CopyResponse = %d", format)
	}
	n := int(binary.BigEndian.Uint16(payload[1:3]))
	if len(payload) != 3+2*n {
		t.Fatalf("panjang CopyResponse = %d untuk %d kolom", len(payload), n)
	}
	cols := make([]int16, n)
	for i := range cols {
		cols[i] = int16(binary.BigEndian.Uint16(payload[3+2*i : 5+2*i]))
	}
	return format, cols
}

func expectCopyInResponse(t *testing.T, h *queryHarness, wantFormat int16, wantCols int) {
	t.Helper()
	msg := h.expect(MsgCopyInResponse)
	format, cols := decodeCopyResponsePayload(t, msg.Payload)
	if format != wantFormat || len(cols) != wantCols {
		t.Fatalf("CopyInResponse format=%d kolom=%d, mau %d/%d", format, len(cols), wantFormat, wantCols)
	}
	for i, f := range cols {
		if f != wantFormat {
			t.Fatalf("format kolom %d CopyInResponse = %d, mau %d", i, f, wantFormat)
		}
	}
}

func readCopyOutResponse(t *testing.T, h *queryHarness, wantFormat int16, wantCols int) []byte {
	t.Helper()
	msg := h.expect(MsgCopyOutResponse)
	format, cols := decodeCopyResponsePayload(t, msg.Payload)
	if format != wantFormat || len(cols) != wantCols {
		t.Fatalf("CopyOutResponse format=%d kolom=%d, mau %d/%d", format, len(cols), wantFormat, wantCols)
	}
	for i, f := range cols {
		if f != wantFormat {
			t.Fatalf("format kolom %d CopyOutResponse = %d, mau %d", i, f, wantFormat)
		}
	}
	var data []byte
	for {
		msg := h.readMsg()
		switch msg.Type {
		case MsgCopyData:
			data = append(data, msg.Payload...)
		case MsgCopyDone:
			if err := DecodeCopyDone(msg.Payload); err != nil {
				t.Fatalf("DecodeCopyDone: %v", err)
			}
			return data
		default:
			t.Fatalf("pesan tak terduga saat COPY OUT: %q (%x)", msg.Type, msg.Payload)
		}
	}
}

func expectCopyCommandComplete(t *testing.T, h *queryHarness, want string) {
	t.Helper()
	msg := h.expect(MsgCommandComplete)
	if got := decodeCommandTag(t, msg.Payload); got != want {
		t.Fatalf("CommandComplete = %q, mau %q", got, want)
	}
}

func simpleQueryRows(t *testing.T, h *queryHarness, query string) ([]string, [][]string) {
	t.Helper()
	h.send(qSimple(t, query))
	rd := h.expect(MsgRowDescription)
	fields := decodeRowDescription(t, rd.Payload)
	cols := make([]string, len(fields))
	for i, f := range fields {
		cols[i] = f.Name
	}
	var rows [][]string
	for {
		msg := h.readMsg()
		switch msg.Type {
		case MsgDataRow:
			rows = append(rows, rowTexts(t, decodeDataRowPayload(t, msg.Payload)))
		case MsgCommandComplete:
			tag := decodeCommandTag(t, msg.Payload)
			if tag != fmt.Sprintf("SELECT %d", len(rows)) {
				t.Fatalf("CommandComplete = %q, baris = %d", tag, len(rows))
			}
			assertReady(t, h.expect(MsgReadyForQuery), 'I')
			return cols, rows
		case MsgErrorResponse:
			t.Fatalf("query %q error: %+v", query, decodeErrorFields(t, msg.Payload))
		default:
			t.Fatalf("pesan tak terduga pada SELECT: %q (%x)", msg.Type, msg.Payload)
		}
	}
}

func TestCopy_outText(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	query := `COPY (SELECT id, nama, aktif, harga, data, dibuat, kode FROM items ORDER BY id) TO STDOUT`
	h.send(qSimple(t, query))
	data := readCopyOutResponse(t, h, 0, 7)
	want := "1\tsatu\tt\t12.5\t\\\\x0102\t2026-01-02 03:04:05\t12345678-1234-5678-1234-567812345678\n" +
		"2\tdua\tf\t-7.25\t\\\\x00ff\t2025-12-31 23:59:59.5\t00000000-0000-0000-0000-000000000002\n" +
		"3\ttiga\tt\t0\t\\\\x\t\\N\t\\N\n"
	if string(data) != want {
		t.Fatalf("COPY OUT text =\n%q\nmau\n%q", string(data), want)
	}
	expectCopyCommandComplete(t, h, "COPY 3")
	assertReady(t, h.expect(MsgReadyForQuery), 'I')
}

func TestCopy_outCSV(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	ctx := context.Background()
	if _, err := session.ExecuteSQL(ctx, `CREATE TABLE copy_wire (id INT PRIMARY KEY, txt TEXT)`, sql.Postgres); err != nil {
		t.Fatal(err)
	}
	ps, err := session.Prepare(`INSERT INTO copy_wire (id, txt) VALUES ($1, $2)`, sql.Postgres)
	if err != nil {
		t.Fatal(err)
	}
	vals := []sql.Value{
		sql.NewTextValue("biasa"),
		sql.NewTextValue("a,b"),
		sql.NewTextValue(`quo"te`),
		sql.NewTextValue("line1\nline2"),
		sql.NewTextValue(""),
		sql.NewTextValue("NA"),
		sql.NullValue(),
	}
	for i, v := range vals {
		if _, err := ps.Execute(ctx, sql.NewIntValue(int64(i+1)), v); err != nil {
			t.Fatal(err)
		}
	}
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, `COPY copy_wire TO STDOUT WITH (FORMAT csv, HEADER true, NULL 'NA')`))
	data := readCopyOutResponse(t, h, 0, 2)
	want := "id,txt\n" +
		"1,biasa\n" +
		"2,\"a,b\"\n" +
		"3,\"quo\"\"te\"\n" +
		"4,\"line1\nline2\"\n" +
		"5,\n" +
		"6,\"NA\"\n" +
		"7,NA\n"
	if string(data) != want {
		t.Fatalf("COPY OUT csv =\n%q\nmau\n%q", string(data), want)
	}
	expectCopyCommandComplete(t, h, "COPY 7")
	assertReady(t, h.expect(MsgReadyForQuery), 'I')

	// CSV default NULL '' mengutip string kosong dan menulis NULL sebagai kosong.
	h.send(qSimple(t, `COPY copy_wire TO STDOUT WITH (FORMAT csv)`))
	data = readCopyOutResponse(t, h, 0, 2)
	want = "1,biasa\n" +
		"2,\"a,b\"\n" +
		"3,\"quo\"\"te\"\n" +
		"4,\"line1\nline2\"\n" +
		"5,\"\"\n" +
		"6,NA\n" +
		"7,\n"
	if string(data) != want {
		t.Fatalf("COPY OUT csv default NULL =\n%q\nmau\n%q", string(data), want)
	}
	expectCopyCommandComplete(t, h, "COPY 7")
	assertReady(t, h.expect(MsgReadyForQuery), 'I')
}

type copyBinaryCell struct {
	null bool
	raw  []byte
}

func buildCopyBinaryTestData(t *testing.T, rows ...[]copyBinaryCell) []byte {
	t.Helper()
	var b bytes.Buffer
	b.WriteString(copyWireSignature)
	_ = binary.Write(&b, binary.BigEndian, uint32(0))
	_ = binary.Write(&b, binary.BigEndian, uint32(0))
	for _, row := range rows {
		_ = binary.Write(&b, binary.BigEndian, int16(len(row)))
		for _, cell := range row {
			if cell.null {
				_ = binary.Write(&b, binary.BigEndian, int32(-1))
				continue
			}
			_ = binary.Write(&b, binary.BigEndian, int32(len(cell.raw)))
			b.Write(cell.raw)
		}
	}
	_ = binary.Write(&b, binary.BigEndian, int16(-1))
	return b.Bytes()
}

func int64Bytes(v int64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(v))
	return b[:]
}

func decodeCopyBinaryTestData(t *testing.T, data []byte) [][]copyBinaryCell {
	t.Helper()
	if len(data) < 19 || string(data[:11]) != copyWireSignature {
		t.Fatalf("header binary COPY tidak valid: %x", data)
	}
	if binary.BigEndian.Uint32(data[11:15]) != 0 || binary.BigEndian.Uint32(data[15:19]) != 0 {
		t.Fatalf("flag/ekstensi binary COPY tidak nol: %x", data[:19])
	}
	pos := 19
	var rows [][]copyBinaryCell
	for {
		if len(data)-pos < 2 {
			t.Fatalf("trailer binary COPY hilang: %d byte tersisa", len(data)-pos)
		}
		n := int(int16(binary.BigEndian.Uint16(data[pos : pos+2])))
		pos += 2
		if n == -1 {
			if pos != len(data) {
				t.Fatalf("data berlebih setelah trailer: %d", len(data)-pos)
			}
			return rows
		}
		if n < 0 {
			t.Fatalf("jumlah kolom binary COPY = %d", n)
		}
		row := make([]copyBinaryCell, n)
		for i := 0; i < n; i++ {
			l := int32(binary.BigEndian.Uint32(data[pos : pos+4]))
			pos += 4
			if l == -1 {
				row[i] = copyBinaryCell{null: true}
				continue
			}
			if l < 0 || int(l) > len(data)-pos {
				t.Fatalf("panjang field binary COPY tidak valid: %d", l)
			}
			row[i] = copyBinaryCell{raw: append([]byte(nil), data[pos:pos+int(l)]...)}
			pos += int(l)
		}
		rows = append(rows, row)
	}
}

func TestCopy_outBinary(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, `COPY (SELECT id, nama, aktif, harga, data, dibuat, kode FROM items WHERE id <= 2 ORDER BY id) TO STDOUT WITH (FORMAT binary)`))
	data := readCopyOutResponse(t, h, 1, 7)
	rows := decodeCopyBinaryTestData(t, data)
	if len(rows) != 2 {
		t.Fatalf("baris binary COPY OUT = %d, mau 2", len(rows))
	}
	ts1, _ := sql.ParseTimestamp("2026-01-02 03:04:05")
	ts2, _ := sql.ParseTimestamp("2025-12-31 23:59:59.5")
	u1, _ := sql.ParseUUID("12345678-1234-5678-1234-567812345678")
	u2, _ := sql.ParseUUID("00000000-0000-0000-0000-000000000002")
	want := [][]copyBinaryCell{
		{
			{raw: int64Bytes(1)}, {raw: []byte("satu")}, {raw: []byte{1}},
			{raw: mustNumericRaw(t, "12.5")}, {raw: []byte{1, 2}},
			{raw: int64Bytes(ts1 - pgEpochMicros)}, {raw: u1[:]},
		},
		{
			{raw: int64Bytes(2)}, {raw: []byte("dua")}, {raw: []byte{0}},
			{raw: mustNumericRaw(t, "-7.25")}, {raw: []byte{0, 0xff}},
			{raw: int64Bytes(ts2 - pgEpochMicros)}, {raw: u2[:]},
		},
	}
	for i := range want {
		if len(rows[i]) != len(want[i]) {
			t.Fatalf("baris %d kolom = %d", i, len(rows[i]))
		}
		for j := range want[i] {
			if rows[i][j].null != want[i][j].null || !bytes.Equal(rows[i][j].raw, want[i][j].raw) {
				t.Fatalf("baris %d kol %d = null:%v %x, mau null:%v %x", i, j,
					rows[i][j].null, rows[i][j].raw, want[i][j].null, want[i][j].raw)
			}
		}
	}
	expectCopyCommandComplete(t, h, "COPY 2")
	assertReady(t, h.expect(MsgReadyForQuery), 'I')
}

func TestCopy_outBinaryUnknownType(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	// Ekspresi NULL tanpa metadata tipe tidak dapat diserialisasi biner.
	h.send(qSimple(t, `COPY (SELECT NULL AS x) TO STDOUT WITH (FORMAT binary)`))
	fields := h.readError()
	if fields['C'] != "0A000" || fields['S'] != "ERROR" {
		t.Fatalf("COPY binary tipe unknown error = %+v", fields)
	}
	assertReady(t, h.expect(MsgReadyForQuery), 'I')

	// Format text tetap dapat mengirim NULL dan koneksi tetap hidup.
	h.send(qSimple(t, `COPY (SELECT NULL AS x) TO STDOUT`))
	data := readCopyOutResponse(t, h, 0, 1)
	if string(data) != "\\N\n" {
		t.Fatalf("COPY text NULL = %q", data)
	}
	expectCopyCommandComplete(t, h, "COPY 1")
	assertReady(t, h.expect(MsgReadyForQuery), 'I')
}

func TestCopy_inText(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, `COPY items (id, nama, aktif, harga, data, dibuat, kode) FROM STDIN`))
	expectCopyInResponse(t, h, 0, 7)
	data := "4\tteks\\tdengan\\ttab\tt\t3.5\t\\\\x0a0b\t2026-02-03 04:05:06\t00112233-4455-6677-8899-aabbccddeeff\n" +
		"5\t\\N\t\\N\t\\N\t\\N\t\\N\t\\N\n"
	writeClient(t, h.client, mustEncodeCopyData(t, []byte(data)))
	writeClient(t, h.client, EncodeCopyDone())
	expectCopyCommandComplete(t, h, "COPY 2")
	assertReady(t, h.expect(MsgReadyForQuery), 'I')

	_, rows := simpleQueryRows(t, h, `SELECT id, nama, aktif, harga, data, dibuat, kode FROM items WHERE id >= 4 ORDER BY id`)
	want := [][]string{
		{"4", "teks\tdengan\ttab", "t", "3.5", `\x0a0b`, "2026-02-03 04:05:06", "00112233-4455-6677-8899-aabbccddeeff"},
		{"5", "NULL", "NULL", "NULL", "NULL", "NULL", "NULL"},
	}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Fatalf("baris hasil COPY IN text = %v, mau %v", rows, want)
	}
}

func TestCopy_inCSV(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, `COPY items (id, nama, aktif, harga, data, dibuat, kode) FROM STDIN WITH (FORMAT csv, HEADER true, NULL 'NA')`))
	expectCopyInResponse(t, h, 0, 7)
	data := "id,nama,aktif,harga,data,dibuat,kode\n" +
		"6,\"a,b\",true,1.25,\\x0a,NA,NA\n" +
		"7,\"line1\nline2\",false,NA,NA,NA,NA\n"
	writeClient(t, h.client, mustEncodeCopyData(t, []byte(data)))
	writeClient(t, h.client, EncodeCopyDone())
	expectCopyCommandComplete(t, h, "COPY 2")
	assertReady(t, h.expect(MsgReadyForQuery), 'I')

	_, rows := simpleQueryRows(t, h, `SELECT id, nama, aktif, harga, data, dibuat, kode FROM items WHERE id >= 6 ORDER BY id`)
	want := [][]string{
		{"6", "a,b", "t", "1.25", `\x0a`, "NULL", "NULL"},
		{"7", "line1\nline2", "f", "NULL", "NULL", "NULL", "NULL"},
	}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Fatalf("baris hasil COPY IN csv = %v, mau %v", rows, want)
	}
}

func TestCopy_inBinary(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	ts, _ := sql.ParseTimestamp("2026-03-04 05:06:07.5")
	uuid := make([]byte, 16)
	for i := range uuid {
		uuid[i] = 0x11
	}
	data := buildCopyBinaryTestData(t,
		[]copyBinaryCell{
			{raw: int64Bytes(8)},
			{raw: []byte("biner")},
			{raw: []byte{1}},
			{raw: mustNumericRaw(t, "12.5")},
			{raw: []byte{0xde, 0xad}},
			{raw: int64Bytes(ts - pgEpochMicros)},
			{raw: uuid},
		},
	)
	h.send(qSimple(t, `COPY items (id, nama, aktif, harga, data, dibuat, kode) FROM STDIN WITH (FORMAT binary)`))
	expectCopyInResponse(t, h, 1, 7)
	writeClient(t, h.client, mustEncodeCopyData(t, data))
	writeClient(t, h.client, EncodeCopyDone())
	expectCopyCommandComplete(t, h, "COPY 1")
	assertReady(t, h.expect(MsgReadyForQuery), 'I')

	_, rows := simpleQueryRows(t, h, `SELECT id, nama, aktif, harga, data, dibuat, kode FROM items WHERE id = 8`)
	want := []string{"8", "biner", "t", "12.5", `\xdead`, "2026-03-04 05:06:07.5", "11111111-1111-1111-1111-111111111111"}
	if len(rows) != 1 || fmt.Sprint(rows[0]) != fmt.Sprint(want) {
		t.Fatalf("baris hasil COPY IN binary = %v, mau %v", rows, want)
	}
}

func TestCopy_failAndMalformedData(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	// CopyFail -> ERROR 57014 dan koneksi tetap hidup.
	h.send(qSimple(t, `COPY items (id, nama) FROM STDIN`))
	expectCopyInResponse(t, h, 0, 2)
	failMsg, err := EncodeCopyFail("batal uji")
	if err != nil {
		t.Fatal(err)
	}
	writeClient(t, h.client, failMsg)
	fields := h.readError()
	if fields['C'] != "57014" || fields['S'] != "ERROR" {
		t.Fatalf("CopyFail error = %+v", fields)
	}
	assertReady(t, h.expect(MsgReadyForQuery), 'I')
	_, rows := simpleQueryRows(t, h, `SELECT COUNT(*) FROM items`)
	if len(rows) != 1 || rows[0][0] != "3" {
		t.Fatalf("baris setelah CopyFail = %v", rows)
	}

	// Data rusak setelah CopyDone -> ERROR 22P02, tidak ada baris tertulis.
	h.send(qSimple(t, `COPY items (id, nama) FROM STDIN`))
	expectCopyInResponse(t, h, 0, 2)
	writeClient(t, h.client, mustEncodeCopyData(t, []byte("9\n")))
	writeClient(t, h.client, EncodeCopyDone())
	fields = h.readError()
	if fields['C'] != "22P02" || fields['S'] != "ERROR" {
		t.Fatalf("data COPY rusak error = %+v", fields)
	}
	assertReady(t, h.expect(MsgReadyForQuery), 'I')
	_, rows = simpleQueryRows(t, h, `SELECT COUNT(*) FROM items WHERE id = 9`)
	if len(rows) != 1 || rows[0][0] != "0" {
		t.Fatalf("baris id 9 setelah data rusak = %v", rows)
	}

	// Kesalahan sebelum CopyInResponse (tabel tidak ada).
	h.send(qSimple(t, `COPY tabel_tidak_ada FROM STDIN`))
	fields = h.readError()
	if fields['C'] != "42P01" || fields['S'] != "ERROR" {
		t.Fatalf("COPY tabel tidak ada error = %+v", fields)
	}
	assertReady(t, h.expect(MsgReadyForQuery), 'I')
}

func TestCopy_unexpectedMessageFatal(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, `COPY items (id, nama) FROM STDIN`))
	expectCopyInResponse(t, h, 0, 2)
	h.send(qSimple(t, `SELECT 1`))
	fields := h.readError()
	if fields['S'] != "FATAL" || fields['C'] != "08P01" {
		t.Fatalf("error pesan tak terduga = %+v", fields)
	}
	if err := h.waitDone(); err == nil {
		t.Fatal("Serve seharusnya berhenti dengan error setelah pelanggaran protokol")
	}
}

func TestCopy_multiStatementAndPipeline(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, `COPY items (id, nama) FROM STDIN; SELECT COUNT(*) FROM items WHERE id = 10`))
	expectCopyInResponse(t, h, 0, 2)
	writeClient(t, h.client, mustEncodeCopyData(t, []byte("10\tsepuluh\n")))
	writeClient(t, h.client, EncodeCopyDone())
	expectCopyCommandComplete(t, h, "COPY 1")
	rd := h.expect(MsgRowDescription)
	if fields := decodeRowDescription(t, rd.Payload); len(fields) != 1 || fields[0].Name != "count" {
		t.Fatalf("RowDescription setelah COPY = %+v", fields)
	}
	rowMsg := h.expect(MsgDataRow)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, rowMsg.Payload)), []string{"1"})
	expectCopyCommandComplete(t, h, "SELECT 1")
	assertReady(t, h.expect(MsgReadyForQuery), 'I')

	// COPY OUT diikuti SELECT dalam Simple Query yang sama.
	h.send(qSimple(t, `COPY (SELECT id FROM items WHERE id = 1) TO STDOUT; SELECT id FROM items WHERE id = 2`))
	data := readCopyOutResponse(t, h, 0, 1)
	if string(data) != "1\n" {
		t.Fatalf("COPY OUT multi = %q", data)
	}
	expectCopyCommandComplete(t, h, "COPY 1")
	rd = h.expect(MsgRowDescription)
	if fields := decodeRowDescription(t, rd.Payload); len(fields) != 1 || fields[0].Name != "id" {
		t.Fatalf("RowDescription setelah COPY OUT = %+v", fields)
	}
	rowMsg = h.expect(MsgDataRow)
	assertStrings(t, rowTexts(t, decodeDataRowPayload(t, rowMsg.Payload)), []string{"2"})
	expectCopyCommandComplete(t, h, "SELECT 1")
	assertReady(t, h.expect(MsgReadyForQuery), 'I')
}

func TestCopy_extendedRejected(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qParse(t, "s_copy", `COPY items TO STDOUT`, nil), EncodeSync())
	fields := h.readError()
	if fields['C'] != "0A000" || fields['S'] != "ERROR" {
		t.Fatalf("Parse COPY Extended error = %+v", fields)
	}
	assertReady(t, h.expect(MsgReadyForQuery), 'I')
}

func TestCopy_inLimit(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	h.send(qSimple(t, `COPY items (id, nama) FROM STDIN`))
	expectCopyInResponse(t, h, 0, 2)
	chunk := bytes.Repeat([]byte("x"), 1<<20)
	for i := 0; i < sql.MaxCopyDataSize/(1<<20)+1; i++ {
		writeClient(t, h.client, mustEncodeCopyData(t, chunk))
	}
	writeClient(t, h.client, EncodeCopyDone())
	fields := h.readError()
	if fields['C'] != "53200" || fields['S'] != "ERROR" {
		t.Fatalf("batas COPY IN error = %+v", fields)
	}
	assertReady(t, h.expect(MsgReadyForQuery), 'I')
	_, rows := simpleQueryRows(t, h, `SELECT COUNT(*) FROM items`)
	if len(rows) != 1 || rows[0][0] != "3" {
		t.Fatalf("baris setelah batas COPY IN = %v", rows)
	}
}

func TestCopy_serializationEdges(t *testing.T) {
	// addCopyChunk menolak total di atas batas.
	var chunks [][]byte
	total := sql.MaxCopyDataSize
	if err := addCopyChunk(&chunks, &total, []byte("x")); !errs.Is(err, "IC6002") {
		t.Fatalf("addCopyChunk melebihi batas error = %v", err)
	}
	if _, err := encodeCopyOutChunks(sql.CopyOptions{Format: "text", Delimiter: "\t", Null: `\N`}, nil); !errs.Is(err, "IC2004") {
		t.Fatalf("encodeCopyOutChunks nil error = %v", err)
	}
	textOpts := sql.CopyOptions{Format: "text", Delimiter: "|", Null: "NA"}
	res := &sql.CopyOutResult{
		Columns: []sql.ResultColumn{
			{Name: "a", Type: sql.ColumnType{Kind: sql.DataText}},
			{Name: "b", Type: sql.ColumnType{Kind: sql.DataText}},
		},
		Rows: [][]sql.Value{
			{sql.NewTextValue("x|y"), sql.NewTextValue("NA")},
			{sql.NewTextValue("back\\slash\nline"), sql.NullValue()},
		},
	}
	out, err := encodeCopyOutChunks(textOpts, res)
	if err != nil {
		t.Fatal(err)
	}
	got := string(bytes.Join(out, nil))
	want := "x\\|y|\\NA\nback\\\\slash\\nline|NA\n"
	if got != want {
		t.Fatalf("serialisasi text = %q, mau %q", got, want)
	}

	csvOpts := sql.CopyOptions{Format: "csv", Delimiter: ",", Null: "NA", Quote: `"`, Escape: `"`}
	csvRes := &sql.CopyOutResult{
		Columns: []sql.ResultColumn{{Name: "t", Type: sql.ColumnType{Kind: sql.DataText}}},
		Rows: [][]sql.Value{
			{sql.NewTextValue("NA")}, {sql.NewTextValue("")}, {sql.NewTextValue("a,b")}, {sql.NullValue()},
		},
	}
	csvOut, err := encodeCopyOutChunks(csvOpts, csvRes)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(bytes.Join(csvOut, nil)); got != "\"NA\"\n\n\"a,b\"\nNA\n" {
		t.Fatalf("serialisasi csv = %q", got)
	}

	escOpts := sql.CopyOptions{Format: "csv", Delimiter: ",", Null: "", Quote: "~", Escape: "^"}
	escRes := &sql.CopyOutResult{
		Columns: []sql.ResultColumn{{Name: "t", Type: sql.ColumnType{Kind: sql.DataText}}},
		Rows:    [][]sql.Value{{sql.NewTextValue("a~b^c,d")}},
	}
	escOut, err := encodeCopyOutChunks(escOpts, escRes)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(bytes.Join(escOut, nil)); got != "~a^~b^^c,d~\n" {
		t.Fatalf("serialisasi csv escape kustom = %q", got)
	}

	// Kontrol dan delimiter pada format text di-escape agar dapat diparse ulang.
	ctrlRes := &sql.CopyOutResult{
		Columns: []sql.ResultColumn{{Name: "t", Type: sql.ColumnType{Kind: sql.DataText}}},
		Rows:    [][]sql.Value{{sql.NewTextValue("a\tb\b\f\r\n\v\x00\\")}},
	}
	ctrlOut, err := encodeCopyOutChunks(sql.CopyOptions{Format: "text", Delimiter: "|", Null: "NA"}, ctrlRes)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(bytes.Join(ctrlOut, nil)); got != "a\\tb\\b\\f\\r\\n\\v\\000\\\\\n" {
		t.Fatalf("serialisasi text kontrol = %q", got)
	}

	// Format biner menolak tipe kolom yang tidak dapat ditentukan.
	binRes := &sql.CopyOutResult{
		Columns: []sql.ResultColumn{{Name: "x", Type: sql.ColumnType{}}},
		Rows:    [][]sql.Value{{sql.NullValue()}},
	}
	if _, err := encodeCopyOutChunks(sql.CopyOptions{Format: "binary"}, binRes); !errs.Is(err, "IC3012") {
		t.Fatalf("binary tipe unknown error = %v", err)
	}
	// Jumlah kolom baris tidak cocok.
	badRes := &sql.CopyOutResult{
		Columns: []sql.ResultColumn{{Name: "a", Type: sql.ColumnType{Kind: sql.DataText}}},
		Rows:    [][]sql.Value{{sql.NewTextValue("a"), sql.NewTextValue("b")}},
	}
	if _, err := encodeCopyOutChunks(textOpts, badRes); !errs.Is(err, "IC2004") {
		t.Fatalf("encodeCopyOutChunks baris tidak cocok error = %v", err)
	}
}

func TestCopy_messageCodec(t *testing.T) {
	payload := []byte("hello")
	msg := mustEncodeCopyData(t, payload)
	if len(msg) != 5+len(payload) || MsgType(msg[0]) != MsgCopyData || binary.BigEndian.Uint32(msg[1:5]) != uint32(4+len(payload)) {
		t.Fatalf("EncodeCopyData = %x", msg)
	}
	decoded, err := DecodeCopyData(payload)
	if err != nil || !bytes.Equal(decoded, payload) {
		t.Fatalf("DecodeCopyData = %q, %v", decoded, err)
	}
	payload[0] = 'X'
	if decoded[0] != 'h' {
		t.Fatal("DecodeCopyData tidak menyalin payload")
	}

	done := EncodeCopyDone()
	if !bytes.Equal(done, []byte{'c', 0, 0, 0, 4}) {
		t.Fatalf("EncodeCopyDone = %x", done)
	}
	if err := DecodeCopyDone(nil); err != nil {
		t.Fatalf("DecodeCopyDone kosong: %v", err)
	}
	if err := DecodeCopyDone([]byte{1}); !errs.Is(err, "IC4001") {
		t.Fatalf("DecodeCopyDone berpayload error = %v", err)
	}

	failMsg, err := EncodeCopyFail("alasan batal")
	if err != nil {
		t.Fatal(err)
	}
	if MsgType(failMsg[0]) != MsgCopyFail || failMsg[len(failMsg)-1] != 0 {
		t.Fatalf("EncodeCopyFail = %x", failMsg)
	}
	reason, err := DecodeCopyFail(failMsg[5:])
	if err != nil || reason != "alasan batal" {
		t.Fatalf("DecodeCopyFail = %q, %v", reason, err)
	}
	badFails := [][]byte{
		[]byte("tanpa nol"),
		[]byte("a\x00b\x00"),
		bytes.Repeat([]byte("a"), maxCopyFailLen+1),
	}
	for _, raw := range badFails {
		if _, err := DecodeCopyFail(raw); !errs.Is(err, "IC4001") {
			t.Fatalf("DecodeCopyFail(%x) error = %v", raw[:min(len(raw), 8)], err)
		}
	}
	if _, err := EncodeCopyFail(string([]byte{0xff})); err == nil {
		t.Fatal("EncodeCopyFail UTF-8 tidak valid seharusnya error")
	}

	// writeCopyData memecah payload besar menjadi pesan <= maxCopyDataChunk.
	var buf bytes.Buffer
	large := bytes.Repeat([]byte("z"), maxCopyDataChunk*4/4+maxCopyDataChunk+17)
	if err := writeCopyData(&buf, large); err != nil {
		t.Fatal(err)
	}
	var total int
	for buf.Len() > 0 {
		msg, err := ReadMessage(&buf, DefaultMaxMessageSize)
		if err != nil {
			t.Fatal(err)
		}
		if msg.Type != MsgCopyData || len(msg.Payload) > maxCopyDataChunk {
			t.Fatalf("potongan CopyData tidak valid: tipe=%q len=%d", msg.Type, len(msg.Payload))
		}
		if msg.Payload[0] != 'z' || msg.Payload[len(msg.Payload)-1] != 'z' {
			t.Fatal("isi potongan CopyData rusak")
		}
		total += len(msg.Payload)
	}
	if total != len(large) {
		t.Fatalf("total potongan CopyData = %d, mau %d", total, len(large))
	}
	var resp bytes.Buffer
	if err := writeCopyInResponse(&resp, 0, []int16{0, 0}); err != nil {
		t.Fatal(err)
	}
	respMsg, err := ReadMessage(&resp, DefaultMaxMessageSize)
	if err != nil || respMsg.Type != MsgCopyInResponse {
		t.Fatalf("writeCopyInResponse = %v, %v", respMsg, err)
	}
	format, cols := decodeCopyResponsePayload(t, respMsg.Payload)
	if format != 0 || len(cols) != 2 || cols[0] != 0 || cols[1] != 0 {
		t.Fatalf("payload CopyInResponse = %+v", respMsg.Payload)
	}
	if err := writeCopyInResponse(&bytes.Buffer{}, 2, nil); !errs.Is(err, "IC4001") {
		t.Fatalf("writeCopyInResponse format invalid error = %v", err)
	}
}
