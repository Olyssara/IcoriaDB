package sql

import (
	"context"
	"strconv"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/kv"
)

func newExecutorTestSession(t *testing.T) (*Session, *kv.DB) {
	t.Helper()
	fs := vfs.NewMem()
	db, err := kv.Open("data", &kv.Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	c, err := OpenCatalog(&KVStore{DB: db})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	s, err := NewSession(c, &KVStore{DB: db})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	ctx := context.Background()
	ddl, err := Parse(`
CREATE TABLE users (id INT PRIMARY KEY, nama TEXT, kota TEXT, umur INT, skor NUMERIC(10,2), aktif BOOL);
CREATE TABLE orders (id INT PRIMARY KEY, user_id INT, jumlah INT, total NUMERIC(10,2), status TEXT);
CREATE TABLE logs (pesan TEXT, nomor INT);
CREATE TABLE profiles (id INT PRIMARY KEY, bio TEXT);`, Postgres)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err := c.ApplyDDL(ctx, ddl...); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	return s, db
}

func testDecimal(t *testing.T, s string) Value {
	t.Helper()
	d, err := ParseDecimal(s)
	if err != nil {
		t.Fatal(err)
	}
	return NewNumericValue(d)
}

func insertTestRow(t *testing.T, s *Session, tableName string, vals []Value) {
	t.Helper()
	ctx := context.Background()
	table, ok := s.Catalog().LookupTable(QualifiedName{tableName})
	if !ok {
		t.Fatalf("tabel %s tidak ada", tableName)
	}
	var loc RowLocator
	var err error
	if table.PrimaryKey != nil {
		loc, err = MakePrimaryKeyLocator(table, vals)
	} else {
		var id uint64
		id, err = s.Mapper().AllocateRowID(ctx, table.ID)
		if err == nil {
			loc, err = MakeRowIDLocator(id)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Mapper().PutRow(ctx, table, loc, vals); err != nil {
		t.Fatal(err)
	}
}

func seedExecutorData(t *testing.T, s *Session) {
	t.Helper()
	users := [][]Value{
		{NewIntValue(1), NewTextValue("Ani"), NewTextValue("Bandung"), NewIntValue(28), testDecimal(t, "90.50"), NewBoolValue(true)},
		{NewIntValue(2), NewTextValue("Budi"), NewTextValue("Jakarta"), NewIntValue(35), testDecimal(t, "75.00"), NewBoolValue(true)},
		{NewIntValue(3), NewTextValue("Citra"), NewTextValue("Bandung"), NewIntValue(22), testDecimal(t, "88.25"), NewBoolValue(false)},
		{NewIntValue(4), NewTextValue("Dedi"), NewTextValue("Surabaya"), NewIntValue(41), NullValue(), NewBoolValue(true)},
		{NewIntValue(5), NewTextValue("Eka"), NewTextValue("Jakarta"), NewIntValue(28), testDecimal(t, "70.00"), NullValue()},
	}
	for _, row := range users {
		insertTestRow(t, s, "users", row)
	}
	orders := [][]Value{
		{NewIntValue(10), NewIntValue(1), NewIntValue(2), testDecimal(t, "200.00"), NewTextValue("lunas")},
		{NewIntValue(11), NewIntValue(1), NewIntValue(1), testDecimal(t, "50.00"), NewTextValue("lunas")},
		{NewIntValue(12), NewIntValue(2), NewIntValue(4), testDecimal(t, "400.00"), NewTextValue("proses")},
		{NewIntValue(13), NewIntValue(3), NewIntValue(1), testDecimal(t, "75.50"), NewTextValue("lunas")},
		{NewIntValue(14), NewIntValue(99), NewIntValue(1), testDecimal(t, "10.00"), NewTextValue("batal")},
	}
	for _, row := range orders {
		insertTestRow(t, s, "orders", row)
	}
	insertTestRow(t, s, "logs", []Value{NewTextValue("pertama"), NewIntValue(1)})
	insertTestRow(t, s, "logs", []Value{NullValue(), NewIntValue(2)})
	insertTestRow(t, s, "profiles", []Value{NewIntValue(1), NewTextValue("satu")})
	insertTestRow(t, s, "profiles", []Value{NewIntValue(2), NewTextValue("dua")})
	insertTestRow(t, s, "profiles", []Value{NewIntValue(5), NewTextValue("lima")})
}

func valueText(v Value) string {
	switch v.Kind {
	case ValueNull:
		return "NULL"
	case ValueInt:
		return strconv.FormatInt(v.Int, 10)
	case ValueBool:
		if v.Bool {
			return "true"
		}
		return "false"
	case ValueText:
		return v.Text
	case ValueNumeric:
		if v.Num == nil {
			return "NULLNUM"
		}
		return v.Num.String()
	case ValueBytes:
		return string(v.Raw)
	case ValueTimestamp:
		return FormatTimestamp(v.Int)
	case ValueUUID:
		return FormatUUID(v.UUID)
	default:
		return "?"
	}
}

func queryText(t *testing.T, s *Session, src string, dialect Dialect) ([]string, [][]string) {
	t.Helper()
	res, err := s.ExecuteSQL(context.Background(), src, dialect)
	if err != nil {
		t.Fatalf("query %q error: %v", src, err)
	}
	rows := make([][]string, len(res.Rows))
	for i, row := range res.Rows {
		out := make([]string, len(row))
		for j, v := range row {
			out[j] = valueText(v)
		}
		rows[i] = out
	}
	return res.Columns, rows
}

func assertQueryRows(t *testing.T, s *Session, src string, wantCols []string, wantRows [][]string) {
	t.Helper()
	cols, rows := queryText(t, s, src, Postgres)
	if len(wantCols) > 0 {
		if len(cols) != len(wantCols) {
			t.Fatalf("%q kolom = %v, mau %v", src, cols, wantCols)
		}
		for i := range cols {
			if cols[i] != wantCols[i] {
				t.Fatalf("%q kolom = %v, mau %v", src, cols, wantCols)
			}
		}
	}
	if len(rows) != len(wantRows) {
		t.Fatalf("%q baris = %d (%v), mau %d (%v)", src, len(rows), rows, len(wantRows), wantRows)
	}
	for i := range rows {
		if len(rows[i]) != len(wantRows[i]) {
			t.Fatalf("%q baris %d = %v, mau %v", src, i, rows[i], wantRows[i])
		}
		for j := range rows[i] {
			if rows[i][j] != wantRows[i][j] {
				t.Fatalf("%q baris %d kol %d = %q, mau %q (baris %v)", src, i, j, rows[i][j], wantRows[i][j], rows[i])
			}
		}
	}
}

func TestExecutor_selectDasarFilterProyeksiSortLimitDistinct(t *testing.T) {
	s, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, s)

	assertQueryRows(t, s,
		`SELECT id, nama FROM users WHERE kota = 'Bandung' ORDER BY id`,
		[]string{"id", "nama"},
		[][]string{{"1", "Ani"}, {"3", "Citra"}})

	assertQueryRows(t, s,
		`SELECT DISTINCT kota FROM users ORDER BY kota`,
		[]string{"kota"},
		[][]string{{"Bandung"}, {"Jakarta"}, {"Surabaya"}})

	assertQueryRows(t, s,
		`SELECT id, nama FROM users ORDER BY id DESC LIMIT 2 OFFSET 1`,
		[]string{"id", "nama"},
		[][]string{{"4", "Dedi"}, {"3", "Citra"}})

	assertQueryRows(t, s,
		`SELECT id FROM users WHERE umur BETWEEN 22 AND 28 AND aktif = TRUE ORDER BY id`,
		[]string{"id"},
		[][]string{{"1"}})

	assertQueryRows(t, s,
		`SELECT id FROM users WHERE kota IN ('Bandung', 'Surabaya') AND nama LIKE 'A%' ORDER BY id`,
		[]string{"id"},
		[][]string{{"1"}})

	assertQueryRows(t, s,
		`SELECT id FROM users WHERE nama ILIKE 'c%' OR skor IS NULL ORDER BY id`,
		[]string{"id"},
		[][]string{{"3"}, {"4"}})

	// Tanpa ORDER BY, scan tabel ber-PK mengikuti urutan primary key.
	assertQueryRows(t, s,
		`SELECT id FROM users WHERE id > 2`,
		[]string{"id"},
		[][]string{{"3"}, {"4"}, {"5"}})

	// Tabel tanpa PK memakai hidden rowid sehingga urut alokasi.
	assertQueryRows(t, s,
		`SELECT * FROM logs`,
		[]string{"pesan", "nomor"},
		[][]string{{"pertama", "1"}, {"NULL", "2"}})

	// SELECT tanpa FROM.
	assertQueryRows(t, s, `SELECT 1 + 2 * 3 AS hasil, 'x' || 'y' AS teks`, []string{"hasil", "teks"}, [][]string{{"7", "xy"}})
	s.SetRuntimeInfo("alice", "appdb", "PostgreSQL 16.0 (IcoriaDB)")
	assertQueryRows(t, s, `SELECT version(), current_database(), current_user`, []string{"version", "current_database", "current_user"}, [][]string{{"PostgreSQL 16.0 (IcoriaDB)", "appdb", "alice"}})
	assertQueryRows(t, s, `SELECT current_user`, []string{"current_user"}, [][]string{{"alice"}})
}

func TestExecutor_ekspresiTigaNilaiCastDanFungsi(t *testing.T) {
	s, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, s)

	assertQueryRows(t, s, `SELECT TRUE AND NULL, FALSE AND NULL, TRUE OR NULL, FALSE OR NULL, NOT NULL`,
		[]string{"?column?", "?column?", "?column?", "?column?", "?column?"},
		[][]string{{"NULL", "false", "true", "NULL", "NULL"}})
	assertQueryRows(t, s, `SELECT NULL IS NULL, NULL IS UNKNOWN, NULL IS NOT TRUE, TRUE IS TRUE`,
		[]string{"?column?", "?column?", "?column?", "?column?"},
		[][]string{{"true", "true", "true", "true"}})
	assertQueryRows(t, s, `SELECT 2 NOT IN (1, NULL), 2 IN (1, NULL), 2 NOT IN (1, 3)`,
		[]string{"?column?", "?column?", "?column?"},
		[][]string{{"NULL", "NULL", "true"}})

	assertQueryRows(t, s, `SELECT -5 + 8, 7 / 2, -7 / 2, 7 % 3, 1.5 * 2, 5.0 / 2.0`,
		[]string{"?column?", "?column?", "?column?", "?column?", "?column?", "?column?"},
		[][]string{{"3", "3", "-3", "1", "3", "2.5"}})
	assertQueryRows(t, s, `SELECT CAST('42' AS INT), '12.50'::NUMERIC(5,2), CAST(7 AS TEXT), CAST('t' AS BOOL)`,
		[]string{"?column?", "?column?", "?column?", "?column?"},
		[][]string{{"42", "12.5", "7", "true"}})
	assertQueryRows(t, s, `SELECT lower('AbC'), upper('AbC'), length('héllo'), coalesce(NULL, 5, 7), nullif(3, 3), nullif(3, 4), abs(-9), round(2.345, 2)`,
		[]string{"lower", "upper", "length", "coalesce", "nullif", "nullif", "abs", "round"},
		[][]string{{"abc", "ABC", "5", "5", "NULL", "3", "9", "2.35"}})
	assertQueryRows(t, s, `SELECT nama FROM users WHERE nama LIKE '%a%' ORDER BY id`,
		[]string{"nama"}, [][]string{{"Citra"}, {"Eka"}})
	// LIKE case-sensitive di PostgreSQL.
	assertQueryRows(t, s, `SELECT id FROM users WHERE nama LIKE 'a%'`, []string{"id"}, nil)
	assertQueryRows(t, s, `SELECT id FROM users WHERE nama NOT LIKE '%a' ORDER BY id`,
		[]string{"id"}, [][]string{{"1"}, {"2"}, {"4"}})
	assertQueryRows(t, s, `SELECT 'a%b' LIKE 'a\%b'`, []string{"?column?"}, [][]string{{"true"}})
}

func TestExecutor_agregasiGroupByHavingAvg(t *testing.T) {
	s, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, s)

	assertQueryRows(t, s,
		`SELECT count(*), count(skor), sum(umur), min(umur), max(umur), avg(umur) FROM users`,
		[]string{"count", "count", "sum", "min", "max", "avg"},
		[][]string{{"5", "4", "154", "22", "41", "30.8"}})

	assertQueryRows(t, s,
		`SELECT count(*) FROM users WHERE id > 100`,
		[]string{"count"}, [][]string{{"0"}})
	assertQueryRows(t, s,
		`SELECT sum(umur), min(nama), max(nama), avg(skor) FROM users WHERE id > 100`,
		[]string{"sum", "min", "max", "avg"},
		[][]string{{"NULL", "NULL", "NULL", "NULL"}})

	assertQueryRows(t, s,
		`SELECT kota, count(*) AS n, sum(umur) AS total FROM users GROUP BY kota HAVING count(*) >= 2 ORDER BY n DESC, kota ASC`,
		[]string{"kota", "n", "total"},
		[][]string{{"Bandung", "2", "50"}, {"Jakarta", "2", "63"}})

	assertQueryRows(t, s,
		`SELECT kota, count(*) FROM users GROUP BY kota ORDER BY count(*) DESC, kota ASC LIMIT 1`,
		[]string{"kota", "count"},
		[][]string{{"Bandung", "2"}})

	assertQueryRows(t, s,
		`SELECT aktif, count(*) AS n FROM users GROUP BY aktif ORDER BY n DESC, aktif ASC`,
		[]string{"aktif", "n"},
		[][]string{{"true", "3"}, {"false", "1"}, {"NULL", "1"}})

	assertQueryRows(t, s,
		`SELECT sum(skor), min(skor), max(skor) FROM users`,
		[]string{"sum", "min", "max"},
		[][]string{{"323.75", "70", "90.5"}})
}

func TestExecutor_joinHashNestedOuterUsingCross(t *testing.T) {
	s, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, s)

	// INNER dengan ekuivalensi -> hash join.
	assertQueryRows(t, s,
		`SELECT u.nama, o.id, o.total FROM users u JOIN orders o ON o.user_id = u.id ORDER BY o.id`,
		[]string{"nama", "id", "total"},
		[][]string{{"Ani", "10", "200"}, {"Ani", "11", "50"}, {"Budi", "12", "400"}, {"Citra", "13", "75.5"}})

	// Residual non-equality + AND.
	assertQueryRows(t, s,
		`SELECT o.id FROM users u INNER JOIN orders o ON o.user_id = u.id AND o.total > 100 ORDER BY o.id`,
		[]string{"id"},
		[][]string{{"10"}, {"12"}})

	// Non-ekuivalensi -> nested loop.
	assertQueryRows(t, s,
		`SELECT u.id, o.id FROM users u JOIN orders o ON o.user_id = u.id AND u.umur < 30 AND o.jumlah = 1 ORDER BY u.id, o.id`,
		[]string{"id", "id"},
		[][]string{{"1", "11"}, {"3", "13"}})

	// LEFT JOIN: Eka tanpa order tetap muncul.
	assertQueryRows(t, s,
		`SELECT u.id, o.id FROM users u LEFT JOIN orders o ON o.user_id = u.id ORDER BY u.id, o.id`,
		[]string{"id", "id"},
		[][]string{
			{"1", "10"}, {"1", "11"}, {"2", "12"}, {"3", "13"}, {"4", "NULL"}, {"5", "NULL"},
		})

	// RIGHT JOIN: order user 99 (tidak ada) tetap muncul dengan user NULL.
	assertQueryRows(t, s,
		`SELECT u.id, o.id FROM users u RIGHT JOIN orders o ON o.user_id = u.id ORDER BY o.id`,
		[]string{"id", "id"},
		[][]string{
			{"1", "10"}, {"1", "11"}, {"2", "12"}, {"3", "13"}, {"NULL", "14"},
		})

	// FULL JOIN.
	assertQueryRows(t, s,
		`SELECT u.id, o.id FROM users u FULL JOIN orders o ON o.user_id = u.id ORDER BY u.id, o.id`,
		[]string{"id", "id"},
		[][]string{
			{"1", "10"}, {"1", "11"}, {"2", "12"}, {"3", "13"},
			{"4", "NULL"}, {"5", "NULL"}, {"NULL", "14"},
		})

	// USING menggabungkan kolom unqualified; kualifikasi tetap dapat dipakai.
	assertQueryRows(t, s,
		`SELECT id, nama, bio FROM users JOIN profiles USING (id) ORDER BY id`,
		[]string{"id", "nama", "bio"},
		[][]string{{"1", "Ani", "satu"}, {"2", "Budi", "dua"}, {"5", "Eka", "lima"}})

	// CROSS JOIN dan FROM ganda.
	assertQueryRows(t, s,
		`SELECT count(*) FROM users CROSS JOIN orders`,
		[]string{"count"}, [][]string{{"25"}})
	assertQueryRows(t, s,
		`SELECT count(*) FROM users, orders WHERE users.id = orders.user_id`,
		[]string{"count"}, [][]string{{"4"}})

	// RIGHT JOIN dengan sisi kiri kosong.
	assertQueryRows(t, s,
		`SELECT o.id FROM users u RIGHT JOIN orders o ON u.id = o.user_id WHERE u.id IS NULL`,
		[]string{"id"}, [][]string{{"14"}})

	// LEFT JOIN dengan USING dan unmatched.
	assertQueryRows(t, s,
		`SELECT u.id, o.id FROM users u LEFT JOIN orders o USING (id) WHERE o.id IS NULL ORDER BY u.id LIMIT 2`,
		[]string{"id", "id"}, [][]string{{"1", "NULL"}, {"2", "NULL"}})
}

func TestExecutor_joinHashKeyDetection(t *testing.T) {
	left := nullRowEnv([]binding{{alias: "a", object: "a", full: "public.a", columns: []string{"id", "v"}}})
	right := nullRowEnv([]binding{{alias: "b", object: "b", full: "public.b", columns: []string{"id", "w"}}})
	stmt := mustParseOne(t, `SELECT * FROM a JOIN b ON a.id = b.id AND a.v > b.w`, Postgres).(*SelectStmt)
	join := stmt.From[0].Joins[0]
	keys, err := buildJoinKeys(join, left, right)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 {
		t.Fatalf("kunci hash = %d, mau 1", len(keys))
	}
	swapped := mustParseOne(t, `SELECT * FROM a JOIN b ON b.id = a.id`, Postgres).(*SelectStmt)
	keys2, err := buildJoinKeys(swapped.From[0].Joins[0], left, right)
	if err != nil || len(keys2) != 1 {
		t.Fatalf("kunci hash swapped = %d, err=%v", len(keys2), err)
	}
	nonEqui := mustParseOne(t, `SELECT * FROM a JOIN b ON a.v < b.w`, Postgres).(*SelectStmt)
	keys3, err := buildJoinKeys(nonEqui.From[0].Joins[0], left, right)
	if err != nil || len(keys3) != 0 {
		t.Fatalf("kunci hash non-ekuivalensi = %d, err=%v", len(keys3), err)
	}
}

func TestExecutor_errorDanValidasi(t *testing.T) {
	s, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, s)
	ctx := context.Background()

	cases := []struct {
		src  string
		code string
	}{
		{`SELECT * FROM tidak_ada`, "IC3002"},
		{`SELECT tidak_ada FROM users`, "IC3003"},
		{`SELECT id FROM users WHERE count(*) > 1`, "IC3001"},
		{`SELECT id FROM users WHERE nama`, "IC3010"},
		{`SELECT id FROM users LIMIT -1`, "IC3010"},
		{`SELECT id FROM users LIMIT 'x'`, "IC3010"},
		{`SELECT * FROM users HAVING count(*) > 1`, "IC3001"},
		{`SELECT nama, count(*) FROM users`, "IC3001"},
		{`SELECT id FROM users ORDER BY 2`, "IC3001"},
		{`SELECT id FROM users ORDER BY tidak_ada`, "IC3003"},
		{`SELECT count(*) FROM users HAVING count(*)`, "IC3010"},
		{`SELECT sum(*) FROM users`, "IC3001"},
		{`SELECT tidak_ada(1)`, "IC3012"},
		{`SELECT 1 / 0`, "IC3009"},
		{`SELECT 1 + 'x'`, "IC3010"},
		{`SELECT TRUE AND 1`, "IC3010"},
		{`SELECT -9223372036854775807 - 2`, "IC3011"},
		{`SELECT -(-9223372036854775807 - 1)`, "IC3011"},
		{`SELECT 9223372036854775807 + 1`, "IC3011"},
		{`SELECT CAST('x' AS INT)`, "IC3010"},
		{`INSERT INTO users VALUES (1)`, "IC3001"},
	}
	for _, tc := range cases {
		_, err := s.ExecuteSQL(ctx, tc.src, Postgres)
		if err == nil || !errs.Is(err, tc.code) {
			t.Errorf("%q error = %v, mau %s", tc.src, err, tc.code)
		}
	}

	// Order by alias dan ordinal.
	assertQueryRows(t, s,
		`SELECT id, nama AS n FROM users ORDER BY n DESC LIMIT 1`,
		[]string{"id", "n"}, [][]string{{"5", "Eka"}})
	assertQueryRows(t, s,
		`SELECT id, nama FROM users ORDER BY 1 DESC LIMIT 1`,
		[]string{"id", "nama"}, [][]string{{"5", "Eka"}})

	// DDL lewat Session.Execute.
	if res, err := s.Execute(ctx, mustParseOne(t, `CREATE TABLE sementara (x INT)`, Postgres)); err != nil || res == nil {
		t.Fatalf("DDL via Execute: res=%v err=%v", res, err)
	}
	if _, err := s.Execute(ctx, &InsertStmt{}); !errs.Is(err, "IC3002") {
		t.Fatalf("INSERT tabel kosong error = %v", err)
	}
	if _, err := s.Execute(ctx, &unsupportedStmt{}); !errs.Is(err, "IC3012") {
		t.Fatalf("pernyataan belum didukung error = %v", err)
	}

	// Context batal.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.ExecuteSQL(canceled, `SELECT * FROM users`, Postgres); err == nil {
		t.Fatal("query dengan context batal seharusnya gagal")
	}
}

func TestExecutor_scanMendeteksiKunciPayloadTidakCocok(t *testing.T) {
	s, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, s)
	ctx := context.Background()

	// Tulis payload baris id=1 di bawah kunci locator palsu id=999.
	table, _ := s.Catalog().LookupTable(QualifiedName{"users"})
	badLoc, err := EncodeKeyTuple([]Column{{Name: "id", Type: TypeName{Name: "INT"}}}, []Value{NewIntValue(999)})
	if err != nil {
		t.Fatal(err)
	}
	badKey, err := RowKeyFor(table.ID, RowLocator{Kind: LocatorPrimaryKey, KeyTuple: badLoc})
	if err != nil {
		t.Fatal(err)
	}
	row := []Value{NewIntValue(1), NewTextValue("X"), NewTextValue("Y"), NewIntValue(1), NullValue(), NewBoolValue(true)}
	payload, err := EncodeRow(table.Columns, row)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.Apply(ctx, []KeyValue{{Key: badKey, Value: payload}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExecuteSQL(ctx, `SELECT * FROM users`, Postgres); !errs.Is(err, "IC1003") {
		t.Fatalf("kunci payload tidak cocok error = %v, mau IC1003", err)
	}
}

func TestSession_nilDanExecuteSQLValidasi(t *testing.T) {
	if _, err := NewSession(nil, nil); !errs.Is(err, "IC2004") {
		t.Fatalf("NewSession nil error = %v", err)
	}
	s, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	if s.Catalog() == nil || s.Mapper() == nil {
		t.Fatal("Catalog/Mapper nil")
	}
	if _, err := s.ExecuteSQL(context.Background(), ``, Postgres); !errs.Is(err, "IC3001") {
		t.Fatalf("SQL kosong error = %v", err)
	}
	if _, err := s.ExecuteSQL(context.Background(), `SELECT 1; SELECT 2`, Postgres); !errs.Is(err, "IC3012") {
		t.Fatalf("multi statement error = %v", err)
	}
	if _, err := s.ExecuteSQL(context.Background(), `SELECT`, Postgres); err == nil {
		t.Fatal("syntax error seharusnya gagal")
	}
	if _, err := s.Execute(context.Background(), nil); !errs.Is(err, "IC3001") {
		t.Fatalf("Execute(nil) error = %v", err)
	}
}

func TestSession_showSetSupportedSettings(t *testing.T) {
	s, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	if _, err := s.ExecuteSQL(ctx, `SET application_name TO 'probe'`, Postgres); err != nil {
		t.Fatal(err)
	}
	got, err := s.ExecuteSQL(ctx, `SHOW application_name`, Postgres)
	if err != nil || len(got.Rows) != 1 || got.Rows[0][0].Text != "probe" {
		t.Fatalf("SHOW application_name = %+v, %v", got, err)
	}
	if _, err := s.ExecuteSQL(ctx, `SET client_encoding TO 'LATIN1'`, Postgres); !errs.Is(err, "IC3012") {
		t.Fatalf("unsupported encoding error = %v", err)
	}
	if _, err := s.ExecuteSQL(ctx, `SET server_encoding TO 'LATIN1'`, Postgres); !errs.Is(err, "IC3012") {
		t.Fatalf("read-only setting error = %v", err)
	}
	if _, err := s.ExecuteSQL(ctx, `SET application_name TO DEFAULT`, Postgres); err != nil {
		t.Fatal(err)
	}
	got, err = s.ExecuteSQL(ctx, `SHOW application_name`, Postgres)
	if err != nil || got.Rows[0][0].Text != "" {
		t.Fatalf("SHOW application_name setelah DEFAULT = %+v, %v", got, err)
	}
}

func TestKVStore_scanPrefix(t *testing.T) {
	fs := vfs.NewMem()
	db, err := kv.Open("data", &kv.Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	store := &KVStore{DB: db}
	ctx := context.Background()
	puts := []KeyValue{
		{Key: []byte{0x01, 1}, Value: []byte("a")},
		{Key: []byte{0x01, 2}, Value: []byte("b")},
		{Key: []byte{0x01, 3}, Value: []byte("c")},
		{Key: []byte{0x02, 1}, Value: []byte("x")},
	}
	if err := store.Apply(ctx, puts, nil); err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, 3)
	err = store.ScanPrefix(ctx, []byte{0x01}, func(key, val []byte) (bool, error) {
		got = append(got, string(key)+"="+string(val))
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != "\x01\x01=a" || got[2] != "\x01\x03=c" {
		t.Fatalf("scan = %q", got)
	}
	count := 0
	err = store.ScanPrefix(ctx, []byte{0x01}, func(key, val []byte) (bool, error) {
		count++
		return false, nil
	})
	if err != nil || count != 1 {
		t.Fatalf("scan early stop count=%d err=%v", count, err)
	}
	wantErr := errs.New("IC3010", "stop", nil)
	err = store.ScanPrefix(ctx, []byte{0x01}, func(key, val []byte) (bool, error) {
		return true, wantErr
	})
	if !errs.Is(err, "IC3010") {
		t.Fatalf("scan callback error = %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := store.ScanPrefix(canceled, []byte{0x01}, func(key, val []byte) (bool, error) {
		return true, nil
	}); err == nil {
		t.Fatal("scan context batal seharusnya gagal")
	}
	if err := (&KVStore{}).ScanPrefix(ctx, nil, func(key, val []byte) (bool, error) {
		return true, nil
	}); !errs.Is(err, "IC2004") {
		t.Fatalf("ScanPrefix DB nil error = %v", err)
	}
}

func TestEvalExpr_parameterDanLiteralDefault(t *testing.T) {
	ec := &evalCtx{params: []Value{NewIntValue(7), NewTextValue("x")}}
	v, err := evalExpr(&Literal{Kind: LiteralParameter, Value: "$1"}, nil, ec)
	if err != nil || v.Kind != ValueInt || v.Int != 7 {
		t.Fatalf("$1 = %+v, %v", v, err)
	}
	if _, err := evalExpr(&Literal{Kind: LiteralParameter, Value: "$3"}, nil, ec); !errs.Is(err, "IC3010") {
		t.Fatalf("$3 error = %v", err)
	}
	if _, err := evalExpr(&Literal{Kind: LiteralParameter, Value: "?"}, nil, ec); !errs.Is(err, "IC3012") {
		t.Fatalf("? ganda error = %v", err)
	}
	if _, err := evalExpr(&Literal{Kind: LiteralParameter, Value: "x"}, nil, ec); !errs.Is(err, "IC3001") {
		t.Fatalf("parameter invalid error = %v", err)
	}
	if _, err := evalExpr(&Literal{Kind: LiteralDefault}, nil, ec); !errs.Is(err, "IC3012") {
		t.Fatalf("DEFAULT error = %v", err)
	}
	if _, err := evalExpr(nil, nil, ec); !errs.Is(err, "IC3001") {
		t.Fatalf("expr nil error = %v", err)
	}
	if _, err := evalExpr(&Literal{Kind: 99}, nil, ec); !errs.Is(err, "IC3001") {
		t.Fatalf("literal kind error = %v", err)
	}
}

type unsupportedStmt struct{}

func (*unsupportedStmt) stmtNode() {}
