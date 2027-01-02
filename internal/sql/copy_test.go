package sql

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/kv"
)

const copyTestDDL = `
CREATE TABLE copy_t (
	id INT PRIMARY KEY,
	nama TEXT NOT NULL DEFAULT 'anon',
	aktif BOOL DEFAULT true,
	harga NUMERIC(10,2),
	data BYTEA,
	dibuat TIMESTAMP,
	kode UUID,
	qty INT DEFAULT 7,
	catatan TEXT
)`

func newCopyTestSession(t *testing.T) (*Session, *kv.DB) {
	t.Helper()
	s, db := newDMLTestSession(t)
	mustExecSQL(t, s, copyTestDDL)
	return s, db
}

func mustCopyStmt(t *testing.T, src string) *CopyStmt {
	t.Helper()
	stmt, ok := mustParseOne(t, src, Postgres).(*CopyStmt)
	if !ok {
		t.Fatalf("Parse(%q) bukan CopyStmt", src)
	}
	return stmt
}

func execCopyFrom(t *testing.T, s *Session, src string, data []byte) (int64, error) {
	t.Helper()
	return s.CopyFrom(context.Background(), mustCopyStmt(t, src), data)
}

func queryCopyRow(t *testing.T, s *Session, id int64) []Value {
	t.Helper()
	res, err := s.ExecuteSQL(context.Background(),
		"SELECT id, nama, aktif, harga, data, dibuat, kode, qty, catatan FROM copy_t WHERE id = "+itoaCopy(id), Postgres)
	if err != nil {
		t.Fatalf("SELECT id %d: %v", id, err)
	}
	if len(res.Rows) != 1 {
		t.Fatalf("SELECT id %d menghasilkan %d baris", id, len(res.Rows))
	}
	return res.Rows[0]
}

func itoaCopy(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [24]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

func TestDescribeCopy_ddlTransaksi_mengikutiSavepoint(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "SAVEPOINT sebelum")
	mustExecSQL(t, s, "CREATE TABLE impor (id INT PRIMARY KEY, nama TEXT)")
	stmts := []*CopyStmt{
		mustCopyStmt(t, "COPY impor FROM STDIN"),
		mustCopyStmt(t, "COPY impor TO STDOUT"),
		mustCopyStmt(t, "COPY (SELECT id, nama FROM impor) TO STDOUT"),
	}
	for _, stmt := range stmts {
		cols, err := s.DescribeCopy(stmt)
		if err != nil || len(cols) != 2 || cols[0].Type.Kind != DataInt || cols[1].Type.Kind != DataText {
			t.Fatalf("metadata COPY setelah CREATE: %+v, err=%v", cols, err)
		}
	}
	ctx := context.Background()
	if n, err := s.CopyFrom(ctx, stmts[0], []byte("1\tsatu\n")); err != nil || n != 1 {
		t.Fatalf("CopyFrom: n=%d, err=%v", n, err)
	}
	for _, stmt := range stmts[1:] {
		out, err := s.CopyTo(ctx, stmt)
		if err != nil || len(out.Rows) != 1 || out.Rows[0][1].Text != "satu" {
			t.Fatalf("CopyTo: %+v, err=%v", out, err)
		}
	}
	mustExecSQL(t, s, "ROLLBACK TO sebelum")
	for _, stmt := range stmts {
		if _, err := s.DescribeCopy(stmt); !errs.Is(err, "IC3002") {
			t.Fatalf("metadata COPY setelah ROLLBACK TO: %v", err)
		}
	}
	mustExecSQL(t, s, "ROLLBACK")
}

func TestCopy_textFromAndTo(t *testing.T) {
	s, db := newCopyTestSession(t)
	defer func() { _ = db.Close() }()

	const src = `COPY copy_t (id, nama, catatan, aktif, harga, data, dibuat, kode) FROM STDIN`
	data := []byte("1\thello\\tworld\tcat1\tf\t12.50\t\\\\x00ff\t2026-01-02 03:04:05.123456\t00112233-4455-6677-8899-aabbccddeeff\n" +
		"2\tdua\t\\N\tt\t-3.5\t\\N\t\\N\t\\N\n" +
		"3\ta\\\\b\\nc\\101\\b\\f\\r\\v\t\\\\N\tt\t0\t\\N\t\\N\t\\N\n" +
		"\\.\n" +
		"4\tdiabaikan\tt\tt\t1\t\\N\t\\N\t\\N\n")
	n, err := execCopyFrom(t, s, src, data)
	if err != nil {
		t.Fatalf("CopyFrom text: %v", err)
	}
	if n != 3 {
		t.Fatalf("CopyFrom text rows = %d, mau 3", n)
	}

	row1 := queryCopyRow(t, s, 1)
	if row1[1].Text != "hello\tworld" || row1[8].Text != "cat1" || row1[2].Bool {
		t.Fatalf("baris 1 = %+v", row1)
	}
	if row1[3].Kind != ValueNumeric || row1[3].Num.String() != "12.5" {
		t.Fatalf("baris 1 harga = %+v", row1[3])
	}
	if row1[4].Kind != ValueBytes || !bytes.Equal(row1[4].Raw, []byte{0x00, 0xff}) {
		t.Fatalf("baris 1 data = %+v", row1[4])
	}
	wantTS, _ := ParseTimestamp("2026-01-02 03:04:05.123456")
	if row1[5].Int != wantTS || row1[7].Int != 7 || row1[8].Text != "cat1" {
		t.Fatalf("baris 1 timestamp/qty/catatan = %+v", row1)
	}
	wantUUID, _ := ParseUUID("00112233-4455-6677-8899-aabbccddeeff")
	if row1[6].Kind != ValueUUID || row1[6].UUID != wantUUID {
		t.Fatalf("baris 1 kode = %+v", row1[6])
	}

	row2 := queryCopyRow(t, s, 2)
	if row2[1].Text != "dua" || !row2[8].IsNull() || !row2[2].Bool ||
		row2[3].Kind != ValueNumeric || row2[3].Num.String() != "-3.5" ||
		!row2[4].IsNull() || !row2[5].IsNull() || !row2[6].IsNull() || row2[7].Int != 7 {
		t.Fatalf("baris 2 = %+v", row2)
	}

	row3 := queryCopyRow(t, s, 3)
	wantName := "a\\b\ncA\b\f\r\v"
	if row3[1].Text != wantName {
		t.Fatalf("baris 3 nama = %q, mau %q", row3[1].Text, wantName)
	}
	if row3[8].Text != `\N` {
		t.Fatalf("baris 3 catatan = %q", row3[8].Text)
	}
	if row3[3].Kind != ValueNumeric || row3[3].Num.String() != "0" {
		t.Fatalf("baris 3 harga = %+v", row3[3])
	}

	// Kolom yang tidak disebut memakai DEFAULT; NULL eksplisit tetap NULL.
	n, err = execCopyFrom(t, s, `COPY copy_t (id) FROM STDIN`, []byte("10\n"))
	if err != nil || n != 1 {
		t.Fatalf("CopyFrom default: n=%d err=%v", n, err)
	}
	row10 := queryCopyRow(t, s, 10)
	if row10[1].Text != "anon" || !row10[2].Bool || !row10[3].IsNull() || !row10[4].IsNull() ||
		!row10[5].IsNull() || !row10[6].IsNull() || row10[7].Int != 7 || !row10[8].IsNull() {
		t.Fatalf("baris default = %+v", row10)
	}

	// CopyTo tabel dengan subset kolom.
	stmt := mustCopyStmt(t, `COPY copy_t (id, nama) TO STDOUT`)
	cols, err := s.DescribeCopy(stmt)
	if err != nil || len(cols) != 2 || cols[0].Name != "id" || cols[1].Name != "nama" || cols[0].Type.Kind != DataInt || cols[1].Type.Kind != DataText {
		t.Fatalf("DescribeCopy tabel = %+v, err=%v", cols, err)
	}
	out, err := s.CopyTo(context.Background(), stmt)
	if err != nil {
		t.Fatalf("CopyTo tabel: %v", err)
	}
	if len(out.Rows) != 4 || out.Rows[0][0].Int != 1 || out.Rows[0][1].Text != "hello\tworld" {
		t.Fatalf("CopyTo tabel rows = %+v", out.Rows)
	}

	// CopyTo query memakai metadata proyeksi dan nama kolom hasil.
	qstmt := mustCopyStmt(t, `COPY (SELECT id + 1 AS next_id, nama FROM copy_t WHERE id <= 2 ORDER BY id) TO STDOUT`)
	qcols, err := s.DescribeCopy(qstmt)
	if err != nil || len(qcols) != 2 || qcols[0].Name != "next_id" || qcols[0].Type.Kind != DataInt || qcols[1].Name != "nama" {
		t.Fatalf("DescribeCopy query = %+v, err=%v", qcols, err)
	}
	qout, err := s.CopyTo(context.Background(), qstmt)
	if err != nil || len(qout.Rows) != 2 || qout.Rows[0][0].Int != 2 || qout.Rows[1][1].Text != "dua" {
		t.Fatalf("CopyTo query = %+v, err=%v", qout, err)
	}
}

func TestCopy_textEscapeAndNullMarkerRoundTrip(t *testing.T) {
	s, db := newCopyTestSession(t)
	defer func() { _ = db.Close() }()

	stmt := mustCopyStmt(t, `COPY copy_t (id, catatan) FROM STDIN WITH (NULL 'NA')`)
	data := []byte("1\tNA\n2\t\\NA\n3\ta\\tb\\\\c\n4\t\n")
	if _, err := s.CopyFrom(context.Background(), stmt, data); err != nil {
		t.Fatalf("CopyFrom NULL kustom: %v", err)
	}
	if v := queryCopyRow(t, s, 1)[8]; !v.IsNull() {
		t.Fatalf("catatan id 1 = %+v, mau NULL", v)
	}
	if v := queryCopyRow(t, s, 2)[8]; v.Kind != ValueText || v.Text != "NA" {
		t.Fatalf("catatan id 2 = %+v, mau teks NA", v)
	}
	if v := queryCopyRow(t, s, 3)[8]; v.Kind != ValueText || v.Text != "a\tb\\c" {
		t.Fatalf("catatan id 3 = %+v", v)
	}
	if v := queryCopyRow(t, s, 4)[7]; v.Int != 7 {
		t.Fatalf("qty id 4 = %+v", v)
	}
	// NULL '' tidak dapat merepresentasikan string kosong pada format text.
	if _, err := execCopyFrom(t, s, `COPY copy_t (id, catatan) FROM STDIN WITH (NULL '')`, []byte("5\t\n")); !errs.Is(err, "IC3012") {
		t.Fatalf("NULL '' text error = %v, mau IC3012", err)
	}
}

func TestCopy_csv(t *testing.T) {
	s, db := newCopyTestSession(t)
	defer func() { _ = db.Close() }()

	src := `COPY copy_t (id, nama, catatan, harga) FROM STDIN WITH (FORMAT csv, HEADER true, NULL 'NA')`
	data := []byte("id,nama,catatan,harga\n" +
		"30,\"a,b\",NA,1.25\n" +
		"31,\"line1\nline2\",\"x \"\"y\"\"\",NA\n" +
		"32,nama32,NA,2\n" +
		"33,\"\",\"\",NA\n")
	n, err := execCopyFrom(t, s, src, data)
	if err != nil || n != 4 {
		t.Fatalf("CopyFrom csv: n=%d err=%v", n, err)
	}
	row30 := queryCopyRow(t, s, 30)
	if row30[1].Text != "a,b" || !row30[8].IsNull() || row30[3].Num.String() != "1.25" {
		t.Fatalf("baris 30 = %+v", row30)
	}
	row31 := queryCopyRow(t, s, 31)
	if row31[1].Text != "line1\nline2" || row31[8].Text != `x "y"` || !row31[3].IsNull() {
		t.Fatalf("baris 31 = %+v", row31)
	}
	row32 := queryCopyRow(t, s, 32)
	if row32[1].Text != "nama32" || !row32[8].IsNull() || row32[3].Num.String() != "2" {
		t.Fatalf("baris 32 = %+v", row32)
	}
	row33 := queryCopyRow(t, s, 33)
	if row33[1].Text != "" || row33[8].Text != "" || !row33[3].IsNull() {
		t.Fatalf("baris 33 = %+v", row33)
	}

	// Default NULL '' membedakan field kosong unquoted (NULL) dan "" (string kosong).
	n, err = execCopyFrom(t, s, `COPY copy_t (id, nama, catatan) FROM STDIN WITH (FORMAT csv)`, []byte("40,nama40,\"\"\n41,nama41,\n"))
	if err != nil || n != 2 {
		t.Fatalf("CopyFrom csv default NULL: n=%d err=%v", n, err)
	}
	if v := queryCopyRow(t, s, 40)[8]; v.Kind != ValueText || v.Text != "" {
		t.Fatalf("catatan id 40 = %+v, mau string kosong", v)
	}
	if v := queryCopyRow(t, s, 41)[8]; !v.IsNull() {
		t.Fatalf("catatan id 41 = %+v, mau NULL", v)
	}

	// ESCAPE berbeda dari QUOTE.
	n, err = execCopyFrom(t, s, `COPY copy_t (id, catatan) FROM STDIN WITH (FORMAT csv, QUOTE '"', ESCAPE '^')`,
		[]byte("50,\"a^\"b^^c\"\n51,polos\n"))
	if err != nil || n != 2 {
		t.Fatalf("CopyFrom csv escape kustom: n=%d err=%v", n, err)
	}
	if v := queryCopyRow(t, s, 50)[8]; v.Text != `a"b^c` {
		t.Fatalf("catatan id 50 = %+v", v)
	}
	if v := queryCopyRow(t, s, 51)[8]; v.Text != "polos" {
		t.Fatalf("catatan id 51 = %+v", v)
	}

	// CSV hanya header tidak memasukkan baris.
	n, err = execCopyFrom(t, s, `COPY copy_t (id, nama) FROM STDIN WITH (FORMAT csv, HEADER true)`, []byte("id,nama\n"))
	if err != nil || n != 0 {
		t.Fatalf("CopyFrom header saja: n=%d err=%v", n, err)
	}
}

func TestCopy_csvMalformed(t *testing.T) {
	s, db := newCopyTestSession(t)
	defer func() { _ = db.Close() }()
	cases := [][]byte{
		[]byte("1,\"tidak ditutup"),
		[]byte("1,a,lebih,ekstra\n"),
		[]byte("1,\"a\"x\n"),
		[]byte("1,\"a^\n"),
		{0x31, ',', '"', 0xff, '"', '\n'},
	}
	for _, data := range cases {
		src := `COPY copy_t (id, nama, catatan) FROM STDIN WITH (FORMAT csv)`
		if bytes.Contains(data, []byte("^")) {
			src = `COPY copy_t (id, nama, catatan) FROM STDIN WITH (FORMAT csv, ESCAPE '^')`
		}
		if _, err := execCopyFrom(t, s, src, data); err == nil || !errs.Is(err, "IC3010") {
			t.Fatalf("CSV malformed %q error = %v, mau IC3010", data, err)
		}
	}
	res := mustExecSQL(t, s, `SELECT COUNT(*) FROM copy_t`)
	if len(res.Rows) != 1 || res.Rows[0][0].Int != 0 {
		t.Fatalf("CSV malformed menulis baris: %+v", res.Rows)
	}
}

func TestCopy_textMalformedAndAtomic(t *testing.T) {
	s, db := newCopyTestSession(t)
	defer func() { _ = db.Close() }()

	cases := []struct {
		src  string
		data []byte
	}{
		{`COPY copy_t (id, nama) FROM STDIN`, []byte("1\n")},
		{`COPY copy_t (id, nama) FROM STDIN`, []byte("1\tnama\\\n")},
		{`COPY copy_t (id, nama) FROM STDIN`, []byte("1\tnama\\777\n")},
		{`COPY copy_t (id, nama) FROM STDIN`, []byte{0x31, '\t', 0xff, '\n'}},
		{`COPY copy_t (id, nama) FROM STDIN`, []byte("1\tnama\textra\n")},
		{`COPY copy_t (id, nama) FROM STDIN`, []byte("x\tnama\n")},
		{`COPY copy_t (id, nama) FROM STDIN`, []byte("1\t\\N\n")},
		{`COPY copy_t (id, nama, aktif) FROM STDIN`, []byte("1\tnama\tmungkin\n")},
		{`COPY copy_t (id, nama, harga) FROM STDIN`, []byte("1\tnama\tbukanangka\n")},
		{`COPY copy_t (id, nama, dibuat) FROM STDIN`, []byte("1\tnama\tbukanwaktu\n")},
		{`COPY copy_t (id, nama, kode) FROM STDIN`, []byte("1\tnama\tbukan-uuid\n")},
	}
	for _, tc := range cases {
		if _, err := execCopyFrom(t, s, tc.src, tc.data); err == nil {
			t.Fatalf("CopyFrom %q data %q seharusnya error", tc.src, tc.data)
		}
	}
	res := mustExecSQL(t, s, `SELECT COUNT(*) FROM copy_t`)
	if len(res.Rows) != 1 || res.Rows[0][0].Int != 0 {
		t.Fatalf("CopyFrom gagal menulis baris sebagian: %+v", res.Rows)
	}

	// Baris pertama valid, baris kedua melanggar primary key: tidak ada yang ditulis.
	_, err := execCopyFrom(t, s, `COPY copy_t (id, nama) FROM STDIN`, []byte("1\tsatu\n1\tdua\n"))
	if err == nil {
		t.Fatal("duplikat primary key seharusnya error")
	}
	res = mustExecSQL(t, s, `SELECT COUNT(*) FROM copy_t`)
	if len(res.Rows) != 1 || res.Rows[0][0].Int != 0 {
		t.Fatalf("transaksi COPY tidak atomik: %+v", res.Rows)
	}

	// Duplikat dengan baris yang sudah ada juga atomik.
	if _, err := execCopyFrom(t, s, `COPY copy_t (id, nama) FROM STDIN`, []byte("1\tsatu\n")); err != nil {
		t.Fatal(err)
	}
	_, err = execCopyFrom(t, s, `COPY copy_t (id, nama) FROM STDIN`, []byte("2\tdua\n1\tsatu\n"))
	if err == nil {
		t.Fatal("COPY duplikat dengan data lama seharusnya error")
	}
	res = mustExecSQL(t, s, `SELECT COUNT(*) FROM copy_t`)
	if len(res.Rows) != 1 || res.Rows[0][0].Int != 1 {
		t.Fatalf("COPY gagal menambah baris sebagian: %+v", res.Rows)
	}
}

type copyBinCell struct {
	null bool
	raw  []byte
}

func buildCopyBinaryData(t *testing.T, rows ...[]copyBinCell) []byte {
	t.Helper()
	var b bytes.Buffer
	b.WriteString(copyBinarySignature)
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

func copyInt64Raw(v int64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(v))
	return b[:]
}

func copyNumericRaw(ndigits, weight, sign, dscale int16, digits ...uint16) []byte {
	out := make([]byte, 8+2*len(digits))
	binary.BigEndian.PutUint16(out[0:2], uint16(ndigits))
	binary.BigEndian.PutUint16(out[2:4], uint16(weight))
	binary.BigEndian.PutUint16(out[4:6], uint16(sign))
	binary.BigEndian.PutUint16(out[6:8], uint16(dscale))
	for i, d := range digits {
		binary.BigEndian.PutUint16(out[8+2*i:], d)
	}
	return out
}

func TestCopy_binary(t *testing.T) {
	s, db := newCopyTestSession(t)
	defer func() { _ = db.Close() }()

	wantTS, _ := ParseTimestamp("2026-01-02 03:04:05.123456")
	uuidRaw := make([]byte, 16)
	for i := range uuidRaw {
		uuidRaw[i] = byte(i)
	}
	data := buildCopyBinaryData(t,
		[]copyBinCell{
			{raw: copyInt64Raw(101)},
			{raw: []byte("biner")},
			{raw: []byte{1}},
			{raw: copyNumericRaw(3, 1, 0, 2, 1, 2345, 6700)},
			{raw: []byte{0x00, 0x01, 0xff}},
			{raw: copyInt64Raw(wantTS - copyPGMicros)},
			{raw: uuidRaw},
		},
		[]copyBinCell{
			{raw: copyInt64Raw(102)},
			{raw: []byte("dua")},
			{raw: []byte{0}},
			{null: true},
			{null: true},
			{null: true},
			{null: true},
		},
		[]copyBinCell{
			{raw: copyInt64Raw(103)},
			{raw: []byte("nol")},
			{raw: []byte{1}},
			{raw: copyNumericRaw(0, 0, 0, 2)},
			{raw: []byte{}},
			{null: true},
			{null: true},
		},
	)
	src := `COPY copy_t (id, nama, aktif, harga, data, dibuat, kode) FROM STDIN WITH (FORMAT binary)`
	n, err := execCopyFrom(t, s, src, data)
	if err != nil || n != 3 {
		t.Fatalf("CopyFrom binary: n=%d err=%v", n, err)
	}
	row := queryCopyRow(t, s, 101)
	if row[1].Text != "biner" || !row[2].Bool || row[3].Num.String() != "12345.67" ||
		!bytes.Equal(row[4].Raw, []byte{0x00, 0x01, 0xff}) || row[5].Int != wantTS ||
		row[6].Kind != ValueUUID || row[7].Int != 7 {
		t.Fatalf("baris binary 101 = %+v", row)
	}
	row = queryCopyRow(t, s, 102)
	if row[1].Text != "dua" || row[2].Bool || !row[3].IsNull() || !row[4].IsNull() || !row[5].IsNull() || !row[6].IsNull() {
		t.Fatalf("baris binary 102 = %+v", row)
	}
	row = queryCopyRow(t, s, 103)
	if row[3].Num.String() != "0" || row[4].Kind != ValueBytes || len(row[4].Raw) != 0 {
		t.Fatalf("baris binary 103 = %+v", row)
	}
}

func TestCopy_numericBinaryDecode(t *testing.T) {
	cases := []struct {
		raw  []byte
		want string
	}{
		{copyNumericRaw(3, 1, 0, 2, 1, 2345, 6700), "12345.67"},
		{copyNumericRaw(1, -1, 0x4000, 4, 12), "-0.0012"},
		{copyNumericRaw(1, -2, 0, 8, 1), "0.00000001"},
		{copyNumericRaw(0, 0, 0, 2), "0.00"},
		{copyNumericRaw(2, 0, 0, 0, 123, 0), "123"},
	}
	for _, tc := range cases {
		got, err := decodeCopyNumericBinary(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("decodeNumericBinary(%v) = %q, %v; mau %q", tc.raw, got, err, tc.want)
		}
	}
	bad := [][]byte{
		{},
		copyNumericRaw(1, 0, 0x1234, 0, 1),
		copyNumericRaw(1, 0, 0, 0, 10000),
		copyNumericRaw(2, 0, 0, 0, 1),
		copyNumericRaw(-1, 0, 0, 0),
		copyNumericRaw(1, 0, 0, 0, 1)[:9],
	}
	for _, raw := range bad {
		if _, err := decodeCopyNumericBinary(raw); err == nil {
			t.Fatalf("decodeNumericBinary(%v) seharusnya error", raw)
		}
	}
	// Batas digit dan overflow timestamp.
	big := make([]uint16, 2501)
	for i := range big {
		big[i] = 9999
	}
	if _, err := decodeCopyNumericBinary(copyNumericRaw(2501, 0, 0, 0, big...)); err == nil {
		t.Fatal("numerik 10000 digit lebih seharusnya error")
	}
	if _, err := decodeCopyBinaryValue(ColumnType{Kind: DataTimestamp}, copyInt64Raw(math.MaxInt64)); !errs.Is(err, "IC3011") {
		t.Fatalf("timestamp overflow error = %v", err)
	}
}

func TestCopy_binaryMalformed(t *testing.T) {
	s, db := newCopyTestSession(t)
	defer func() { _ = db.Close() }()
	valid := buildCopyBinaryData(t,
		[]copyBinCell{
			{raw: copyInt64Raw(1)},
			{raw: []byte("ok")},
			{raw: []byte{1}},
			{raw: copyNumericRaw(1, 0, 0, 0, 5)},
			{raw: []byte{1}},
			{raw: copyInt64Raw(0)},
			{raw: make([]byte, 16)},
		},
	)
	src := `COPY copy_t (id, nama, aktif, harga, data, dibuat, kode) FROM STDIN WITH (FORMAT binary)`

	mut := func(fn func([]byte) []byte) []byte {
		cp := append([]byte(nil), valid...)
		return fn(cp)
	}
	cases := [][]byte{
		mut(func(b []byte) []byte { b[0] = 'X'; return b }),
		mut(func(b []byte) []byte { b[14] = 1; return b }),
		mut(func(b []byte) []byte { b[18] = 0xff; return b }),
		mut(func(b []byte) []byte { return b[:len(b)-1] }),
		mut(func(b []byte) []byte { return append(b, 0) }),
		mut(func(b []byte) []byte { binary.BigEndian.PutUint16(b[19:21], 3); return b }),
		mut(func(b []byte) []byte { binary.BigEndian.PutUint32(b[21:25], 0xfffffffe); return b }),
		mut(func(b []byte) []byte { return b[:len(b)-20] }),
	}
	for i, data := range cases {
		if _, err := execCopyFrom(t, s, src, data); err == nil {
			t.Fatalf("binary malformed kasus %d seharusnya error", i)
		}
	}
	// Nilai field tidak valid untuk tipe kolom.
	badRows := [][]byte{
		buildCopyBinaryData(t, []copyBinCell{
			{raw: copyInt64Raw(2)}, {raw: []byte("x")}, {raw: []byte{2}},
			{null: true}, {null: true}, {null: true}, {null: true},
		}),
		buildCopyBinaryData(t, []copyBinCell{
			{raw: []byte{1, 2, 3, 4}}, {raw: []byte("x")}, {raw: []byte{1}},
			{null: true}, {null: true}, {null: true}, {null: true},
		}),
		buildCopyBinaryData(t, []copyBinCell{
			{raw: copyInt64Raw(3)}, {raw: []byte{0xff}}, {raw: []byte{1}},
			{null: true}, {null: true}, {null: true}, {null: true},
		}),
		buildCopyBinaryData(t, []copyBinCell{
			{raw: copyInt64Raw(4)}, {raw: []byte("x")}, {raw: []byte{1}},
			{raw: copyNumericRaw(1, 0, 0, 0, 5)}, {null: true}, {raw: []byte{0, 1, 2}}, {null: true},
		}),
		buildCopyBinaryData(t, []copyBinCell{
			{raw: copyInt64Raw(5)}, {raw: []byte("x")}, {raw: []byte{1}},
			{raw: copyNumericRaw(1, 0, 0, 0, 5)}, {null: true}, {raw: copyInt64Raw(0)}, {raw: []byte{1, 2}},
		}),
		buildCopyBinaryData(t, []copyBinCell{
			{raw: copyInt64Raw(6)}, {raw: []byte("x")}, {raw: []byte{1}},
			{raw: copyNumericRaw(1, 0, 0x1234, 0, 5)}, {null: true}, {null: true}, {null: true},
		}),
	}
	for i, data := range badRows {
		if _, err := execCopyFrom(t, s, src, data); err == nil {
			t.Fatalf("binary nilai tidak valid kasus %d seharusnya error", i)
		}
	}
	res := mustExecSQL(t, s, `SELECT COUNT(*) FROM copy_t`)
	if len(res.Rows) != 1 || res.Rows[0][0].Int != 0 {
		t.Fatalf("binary malformed menulis baris: %+v", res.Rows)
	}
}

func TestCopy_validationAndErrors(t *testing.T) {
	s, db := newCopyTestSession(t)
	defer func() { _ = db.Close() }()

	ctx := context.Background()
	// Ukuran data melebihi batas tanpa perlu mem-parse isi.
	big := make([]byte, MaxCopyDataSize+1)
	if _, err := s.CopyFrom(ctx, mustCopyStmt(t, `COPY copy_t (id) FROM STDIN`), big); !errs.Is(err, "IC6002") {
		t.Fatalf("data >64 MiB error = %v, mau IC6002", err)
	}

	cases := []struct {
		sql  string
		code string
	}{
		{`COPY tabel_tidak_ada FROM STDIN`, "IC3002"},
		{`COPY copy_t (tidak_ada) FROM STDIN`, "IC3003"},
		{`COPY copy_t (id, id) FROM STDIN`, "IC3003"},
		{`COPY copy_t FROM STDIN WITH (DELIMITER 'ab')`, "IC3012"},
		{`COPY copy_t FROM STDIN WITH (DELIMITER E'\n')`, "IC3012"},
		{`COPY copy_t FROM STDIN WITH (HEADER)`, "IC3012"},
		{`COPY copy_t FROM STDIN WITH (FORMAT text, HEADER false)`, "IC3012"},
		{`COPY copy_t FROM STDIN WITH (QUOTE '"')`, "IC3012"},
		{`COPY copy_t FROM STDIN WITH (FORMAT csv, DELIMITER '~', QUOTE '~')`, "IC3012"},
		{`COPY copy_t FROM STDIN WITH (FORMAT csv, DELIMITER ',', NULL 'a,b')`, "IC3012"},
		{`COPY copy_t FROM STDIN WITH (FORMAT csv, QUOTE 'ab')`, "IC3012"},
		{`COPY copy_t FROM STDIN WITH (FORMAT binary, DELIMITER ',')`, "IC3012"},
		{`COPY copy_t FROM STDIN WITH (FORMAT binary, HEADER)`, "IC3012"},
		{`COPY copy_t FROM STDIN WITH (FORMAT binary, NULL 'x')`, "IC3012"},
		{`COPY copy_t FROM STDIN WITH (FORMAT xyz)`, "IC3012"},
		{`COPY copy_t FROM STDIN WITH (ENCODING 'LATIN1')`, "IC3012"},
		{`COPY copy_t FROM STDIN WITH (NULL '')`, "IC3012"},
		{`COPY copy_t (id, nama) FROM STDIN WITH (FORMAT csv, HEADER)`, "IC3010"},
	}
	for _, tc := range cases {
		data := []byte("1\ta\n")
		if bytes.Contains([]byte(tc.sql), []byte("FORMAT csv")) && bytes.Contains([]byte(tc.sql), []byte("HEADER")) {
			data = []byte("hanya_id\n")
		}
		_, err := execCopyFrom(t, s, tc.sql, data)
		if !errs.Is(err, tc.code) {
			t.Fatalf("CopyFrom(%q) error = %v, mau %s", tc.sql, err, tc.code)
		}
	}

	// Arah salah.
	toStmt := mustCopyStmt(t, `COPY copy_t TO STDOUT`)
	if _, err := s.CopyFrom(ctx, toStmt, nil); !errs.Is(err, "IC3012") {
		t.Fatalf("CopyFrom arah TO error = %v", err)
	}
	fromStmt := mustCopyStmt(t, `COPY copy_t FROM STDIN`)
	if _, err := s.CopyTo(ctx, fromStmt); !errs.Is(err, "IC3012") {
		t.Fatalf("CopyTo arah FROM error = %v", err)
	}
	if _, err := s.Execute(ctx, fromStmt); !errs.Is(err, "IC3012") {
		t.Fatalf("Execute CopyStmt error = %v", err)
	}
	if _, err := s.CopyFrom(ctx, &CopyStmt{}, nil); !errs.Is(err, "IC3001") {
		t.Fatalf("CopyStmt kosong error = %v", err)
	}
	if _, err := ResolveCopyOptions(nil); !errs.Is(err, "IC3001") {
		t.Fatalf("ResolveCopyOptions nil error = %v", err)
	}
	if _, err := s.DescribeCopy(fromStmt); err != nil {
		t.Fatalf("DescribeCopy FROM: %v", err)
	}
	if _, err := s.CopyTo(ctx, mustCopyStmt(t, `COPY copy_t (id) TO STDOUT WITH (ENCODING 'UTF-8')`)); err != nil {
		t.Fatalf("CopyTo ENCODING UTF-8: %v", err)
	}
}

func FuzzCopyData(f *testing.F) {
	f.Add(byte(0), "1\ta\\tb\n2\t\\N\n", 2)
	f.Add(byte(1), "1,\"a,b\"\n2,\"\"\n", 2)
	f.Add(byte(2), buildCopyBinarySeed(), 7)
	f.Fuzz(func(t *testing.T, kind byte, data string, ncols int) {
		if len(data) > 4096 {
			data = data[:4096]
		}
		if ncols < 1 || ncols > 8 {
			ncols = 1
		}
		var opts CopyOptions
		switch kind % 3 {
		case 0:
			opts = CopyOptions{Format: "text", Delimiter: "\t", Null: `\N`}
		case 1:
			opts = CopyOptions{Format: "csv", Delimiter: ",", Null: "", Quote: `"`, Escape: `"`}
		default:
			opts = CopyOptions{Format: "binary"}
		}
		records, err := parseCopyRecords(opts, ncols, []byte(data))
		if err != nil {
			return
		}
		types := []ColumnType{
			{Kind: DataInt}, {Kind: DataBool}, {Kind: DataText}, {Kind: DataBytes},
			{Kind: DataTimestamp}, {Kind: DataNumeric}, {Kind: DataUUID},
		}
		for _, rec := range records {
			if len(rec) != ncols {
				t.Fatalf("jumlah kolom record = %d, mau %d", len(rec), ncols)
			}
			for j, cell := range rec {
				if cell.null {
					continue
				}
				ct := types[(j+int(kind))%len(types)]
				if opts.Format == "binary" {
					if v, err := decodeCopyBinaryValue(ct, cell.raw); err == nil {
						_, _ = CastValue(v, ct)
					}
					continue
				}
				if v, err := copyTextToValue(ct, cell.text); err == nil {
					_, _ = CastValue(v, ct)
				}
			}
		}
	})
}

func buildCopyBinarySeed() string {
	var b bytes.Buffer
	b.WriteString(copyBinarySignature)
	_ = binary.Write(&b, binary.BigEndian, uint32(0))
	_ = binary.Write(&b, binary.BigEndian, uint32(0))
	row := []copyBinCell{
		{raw: copyInt64Raw(1)}, {raw: []byte("a")}, {raw: []byte{1}},
		{raw: []byte{0, 0xff}}, {raw: copyInt64Raw(0)},
		{raw: copyNumericRaw(1, 0, 0, 0, 5)}, {raw: make([]byte, 16)},
	}
	_ = binary.Write(&b, binary.BigEndian, int16(len(row)))
	for _, cell := range row {
		_ = binary.Write(&b, binary.BigEndian, int32(len(cell.raw)))
		b.Write(cell.raw)
	}
	_ = binary.Write(&b, binary.BigEndian, int16(-1))
	return b.String()
}
