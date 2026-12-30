package sql

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func mustParse(t *testing.T, src string, dialect Dialect) []Statement {
	t.Helper()
	stmts, err := Parse(src, dialect)
	if err != nil {
		t.Fatalf("Parse(%q) error: %v", src, err)
	}
	return stmts
}

func mustParseOne(t *testing.T, src string, dialect Dialect) Statement {
	t.Helper()
	stmts := mustParse(t, src, dialect)
	if len(stmts) != 1 {
		t.Fatalf("Parse(%q) menghasilkan %d pernyataan, mau 1", src, len(stmts))
	}
	return stmts[0]
}

func mustParseExpr(t *testing.T, src string, dialect Dialect) Expr {
	t.Helper()
	stmt := mustParseOne(t, "SELECT "+src, dialect).(*SelectStmt)
	if len(stmt.Items) != 1 {
		t.Fatalf("SELECT %q menghasilkan %d item", src, len(stmt.Items))
	}
	return stmt.Items[0].Expr
}

func exprString(e Expr) string {
	switch v := e.(type) {
	case *Literal:
		switch v.Kind {
		case LiteralNull:
			return "NULL"
		case LiteralBool:
			return "BOOL(" + v.Value + ")"
		case LiteralString:
			return "STR(" + v.Value + ")"
		case LiteralParameter:
			return "PARAM(" + v.Value + ")"
		case LiteralDefault:
			return "DEFAULT"
		default:
			return "NUM(" + v.Value + ")"
		}
	case *ColumnRef:
		return "COL(" + strings.Join(v.Parts, ".") + ")"
	case *Star:
		return "*"
	case *UnaryExpr:
		return "(" + v.Op + " " + exprString(v.Expr) + ")"
	case *BinaryExpr:
		return "(" + exprString(v.Left) + " " + v.Op + " " + exprString(v.Right) + ")"
	case *IsExpr:
		if v.Not {
			return "(" + exprString(v.Expr) + " IS NOT " + v.What + ")"
		}
		return "(" + exprString(v.Expr) + " IS " + v.What + ")"
	case *BetweenExpr:
		op := "BETWEEN"
		if v.Not {
			op = "NOT BETWEEN"
		}
		return "(" + exprString(v.Expr) + " " + op + " " + exprString(v.Low) + " AND " + exprString(v.High) + ")"
	case *InExpr:
		parts := make([]string, 0, len(v.List))
		for _, item := range v.List {
			parts = append(parts, exprString(item))
		}
		op := "IN"
		if v.Not {
			op = "NOT IN"
		}
		return "(" + exprString(v.Expr) + " " + op + " (" + strings.Join(parts, ", ") + "))"
	case *LikeExpr:
		op := "LIKE"
		if v.ILike {
			op = "ILIKE"
		}
		if v.Not {
			op = "NOT " + op
		}
		return "(" + exprString(v.Expr) + " " + op + " " + exprString(v.Pattern) + ")"
	case *FuncCall:
		if v.Star {
			return v.Name + "(*)"
		}
		parts := make([]string, 0, len(v.Args))
		for _, a := range v.Args {
			parts = append(parts, exprString(a))
		}
		return v.Name + "(" + strings.Join(parts, ", ") + ")"
	case *CastExpr:
		return "CAST(" + exprString(v.Expr) + " AS " + v.Type.Name + ")"
	default:
		return "<unknown>"
	}
}

func TestParser_ekspresi(t *testing.T) {
	cases := []struct {
		src  string
		want string
	}{
		{"a OR b AND NOT c", "(COL(a) OR (COL(b) AND (NOT COL(c))))"},
		{"a = 1 AND b <> 'x' OR c >= $1", "(((COL(a) = NUM(1)) AND (COL(b) <> STR(x))) OR (COL(c) >= PARAM($1)))"},
		{"t.id + 2 * 3", "(COL(t.id) + (NUM(2) * NUM(3)))"},
		{"-a + +1", "((- COL(a)) + (+ NUM(1)))"},
		{"x IS NOT NULL", "(COL(x) IS NOT NULL)"},
		{"flag IS TRUE", "(COL(flag) IS TRUE)"},
		{"x NOT BETWEEN 1 AND 10", "(COL(x) NOT BETWEEN NUM(1) AND NUM(10))"},
		{"x IN (1, 'a', $2)", "(COL(x) IN (NUM(1), STR(a), PARAM($2)))"},
		{"x NOT IN (1)", "(COL(x) NOT IN (NUM(1)))"},
		{"nama ILIKE 'ic%'", "(COL(nama) ILIKE STR(ic%))"},
		{"nama NOT LIKE 'a_b'", "(COL(nama) NOT LIKE STR(a_b))"},
		{"COUNT(*)", "COUNT(*)"},
		{"coalesce(a, 0, NULL)", "coalesce(COL(a), NUM(0), NULL)"},
		{"x::BIGINT", "CAST(COL(x) AS BIGINT)"},
		{"CAST(x AS VARCHAR(20))", "CAST(COL(x) AS VARCHAR)"},
		{"(a + b) * c", "((COL(a) + COL(b)) * COL(c))"},
		{"TRUE AND FALSE", "(BOOL(true) AND BOOL(false))"},
		{"s || 'x'", "(COL(s) || STR(x))"},
	}
	for _, tc := range cases {
		t.Run(tc.src, func(t *testing.T) {
			got := exprString(mustParseExpr(t, tc.src, Postgres))
			if got != tc.want {
				t.Fatalf("AST = %s, mau %s", got, tc.want)
			}
		})
	}
}

func TestParser_selectLengkap(t *testing.T) {
	src := `SELECT DISTINCT u.id AS user_id, u.nama, COUNT(*) total
FROM users u
LEFT OUTER JOIN orders o ON o.user_id = u.id
INNER JOIN roles r USING (role_id)
CROSS JOIN settings s
WHERE u.aktif = TRUE AND u.id > $1
GROUP BY u.id, u.nama
HAVING COUNT(*) > 1
ORDER BY u.nama ASC, total DESC
LIMIT 10 OFFSET 20;`
	stmt := mustParseOne(t, src, Postgres).(*SelectStmt)
	if !stmt.Distinct {
		t.Fatal("DISTINCT tidak terdeteksi")
	}
	if len(stmt.Items) != 3 {
		t.Fatalf("items = %d", len(stmt.Items))
	}
	if stmt.Items[0].Alias != "user_id" || exprString(stmt.Items[0].Expr) != "COL(u.id)" {
		t.Fatalf("item 0 = %+v", stmt.Items[0])
	}
	if stmt.Items[1].Alias != "" || exprString(stmt.Items[1].Expr) != "COL(u.nama)" {
		t.Fatalf("item 1 = %+v", stmt.Items[1])
	}
	if stmt.Items[2].Alias != "total" || exprString(stmt.Items[2].Expr) != "COUNT(*)" {
		t.Fatalf("item 2 = %+v", stmt.Items[2])
	}
	if len(stmt.From) != 1 || len(stmt.From[0].Joins) != 3 {
		t.Fatalf("from = %+v", stmt.From)
	}
	base := stmt.From[0].Base
	if !reflect.DeepEqual(base.Name, QualifiedName{"users"}) || base.Alias != "u" {
		t.Fatalf("base = %+v", base)
	}
	j0 := stmt.From[0].Joins[0]
	if j0.Type != "LEFT" || exprString(j0.On) != "(COL(o.user_id) = COL(u.id))" || j0.Table.Alias != "o" {
		t.Fatalf("join 0 = %+v", j0)
	}
	j1 := stmt.From[0].Joins[1]
	if j1.Type != "INNER" || !reflect.DeepEqual(j1.Using, []string{"role_id"}) {
		t.Fatalf("join 1 = %+v", j1)
	}
	j2 := stmt.From[0].Joins[2]
	if j2.Type != "CROSS" || j2.On != nil || len(j2.Using) != 0 {
		t.Fatalf("join 2 = %+v", j2)
	}
	if exprString(stmt.Where) != "((COL(u.aktif) = BOOL(true)) AND (COL(u.id) > PARAM($1)))" {
		t.Fatalf("where = %s", exprString(stmt.Where))
	}
	if len(stmt.GroupBy) != 2 || len(stmt.OrderBy) != 2 || !stmt.OrderBy[1].Desc {
		t.Fatalf("group/order = %+v %+v", stmt.GroupBy, stmt.OrderBy)
	}
	if stmt.Having == nil || exprString(stmt.Limit) != "NUM(10)" || exprString(stmt.Offset) != "NUM(20)" {
		t.Fatalf("having/limit/offset = %v %v %v", stmt.Having, stmt.Limit, stmt.Offset)
	}
}

func TestParser_selectKomaDanTanpaFrom(t *testing.T) {
	stmt := mustParseOne(t, "SELECT 1 AS satu, a.b FROM t1 x, t2 AS y", Postgres).(*SelectStmt)
	if len(stmt.From) != 2 {
		t.Fatalf("from = %+v", stmt.From)
	}
	if stmt.From[0].Base.Alias != "x" || stmt.From[1].Base.Alias != "y" {
		t.Fatalf("alias = %+v", stmt.From)
	}
	stmt = mustParseOne(t, "SELECT 1+1", Postgres).(*SelectStmt)
	if len(stmt.From) != 0 || len(stmt.Items) != 1 {
		t.Fatalf("stmt = %+v", stmt)
	}
	stmt = mustParseOne(t, "SELECT ALL * FROM schema.tbl", Postgres).(*SelectStmt)
	if stmt.Distinct || stmt.From[0].Base.Name[0] != "schema" || stmt.From[0].Base.Name[1] != "tbl" {
		t.Fatalf("stmt = %+v", stmt)
	}
	if _, ok := stmt.Items[0].Expr.(*Star); !ok {
		t.Fatalf("item bukan Star: %#v", stmt.Items[0].Expr)
	}
}

func TestParser_dml(t *testing.T) {
	insert := mustParseOne(t, "INSERT INTO app.users (id, nama) VALUES (1, 'a'), (2, 'b') RETURNING id", Postgres).(*InsertStmt)
	if !reflect.DeepEqual(insert.Table, QualifiedName{"app", "users"}) {
		t.Fatalf("table = %v", insert.Table)
	}
	if !reflect.DeepEqual(insert.Columns, []string{"id", "nama"}) {
		t.Fatalf("columns = %v", insert.Columns)
	}
	if len(insert.Rows) != 2 || exprString(insert.Rows[1][1]) != "STR(b)" {
		t.Fatalf("rows = %+v", insert.Rows)
	}
	if len(insert.Returning) != 1 || exprString(insert.Returning[0].Expr) != "COL(id)" {
		t.Fatalf("returning = %+v", insert.Returning)
	}

	insert = mustParseOne(t, "INSERT INTO t VALUES (DEFAULT)", MySQL).(*InsertStmt)
	_ = insert

	update := mustParseOne(t, "UPDATE t AS x SET a = a + 1, b = $2 WHERE x.id = $1 RETURNING a, b", Postgres).(*UpdateStmt)
	if update.Alias != "x" || len(update.Assignments) != 2 {
		t.Fatalf("update = %+v", update)
	}
	if !reflect.DeepEqual(update.Assignments[0].Target.Parts, []string{"a"}) {
		t.Fatalf("target = %+v", update.Assignments[0].Target)
	}
	if exprString(update.Assignments[0].Value) != "(COL(a) + NUM(1))" {
		t.Fatalf("value = %s", exprString(update.Assignments[0].Value))
	}
	if update.Where == nil || len(update.Returning) != 2 {
		t.Fatalf("update where/returning = %+v", update)
	}

	del := mustParseOne(t, "DELETE FROM t WHERE id IN (1, 2)", Postgres).(*DeleteStmt)
	if del.Where == nil || !reflect.DeepEqual(del.Table, QualifiedName{"t"}) {
		t.Fatalf("delete = %+v", del)
	}
}

func TestParser_createTable(t *testing.T) {
	src := `CREATE TABLE IF NOT EXISTS app.orders (
		id BIGINT CONSTRAINT pk_id PRIMARY KEY,
		nama VARCHAR(100) NOT NULL UNIQUE,
		harga NUMERIC(10, 2) DEFAULT 0 CHECK (harga >= 0),
		user_id BIGINT REFERENCES app.users (id),
		ts TIMESTAMP WITH TIME ZONE,
		flag BOOLEAN DEFAULT TRUE,
		CONSTRAINT fk_user FOREIGN KEY (user_id) REFERENCES app.users (id),
		UNIQUE (nama, user_id),
		CHECK (harga < 1000000),
		PRIMARY KEY (id)
	)`
	stmt := mustParseOne(t, src, Postgres).(*CreateTableStmt)
	if !stmt.IfNotExists || !reflect.DeepEqual(stmt.Name, QualifiedName{"app", "orders"}) {
		t.Fatalf("header = %+v %v", stmt.IfNotExists, stmt.Name)
	}
	if len(stmt.Columns) != 6 {
		t.Fatalf("columns = %d: %+v", len(stmt.Columns), stmt.Columns)
	}
	col := stmt.Columns[0]
	if col.Name != "id" || col.Type.Name != "BIGINT" || len(col.Constraints) != 1 || col.Constraints[0].Kind != "PRIMARY KEY" || col.Constraints[0].Name != "pk_id" {
		t.Fatalf("kolom 0 = %+v", col)
	}
	if c := stmt.Columns[2]; c.Type.Name != "NUMERIC" || !reflect.DeepEqual(c.Type.Args, []int{10, 2}) || len(c.Constraints) != 2 {
		t.Fatalf("kolom 2 = %+v", c)
	}
	if c := stmt.Columns[3]; c.Constraints[0].Kind != "REFERENCES" || c.Constraints[0].Ref == nil || !reflect.DeepEqual(c.Constraints[0].Ref.Columns, []string{"id"}) {
		t.Fatalf("kolom 3 = %+v", c)
	}
	if c := stmt.Columns[4]; c.Type.Name != "TIMESTAMP WITH TIME ZONE" {
		t.Fatalf("kolom 4 tipe = %q", c.Type.Name)
	}
	if len(stmt.Constraints) != 4 {
		t.Fatalf("constraints = %+v", stmt.Constraints)
	}
	if stmt.Constraints[0].Kind != "FOREIGN KEY" || stmt.Constraints[0].Name != "fk_user" || !reflect.DeepEqual(stmt.Constraints[0].Columns, []string{"user_id"}) {
		t.Fatalf("constraint 0 = %+v", stmt.Constraints[0])
	}
	if stmt.Constraints[2].Kind != "CHECK" || stmt.Constraints[2].Expr == nil {
		t.Fatalf("constraint 2 = %+v", stmt.Constraints[2])
	}
	if stmt.Constraints[3].Kind != "PRIMARY KEY" || !reflect.DeepEqual(stmt.Constraints[3].Columns, []string{"id"}) {
		t.Fatalf("constraint 3 = %+v", stmt.Constraints[3])
	}

	// Tipe lain dan dialek MySQL.
	stmt = mustParseOne(t, "CREATE TABLE t (a DOUBLE PRECISION, b CHARACTER VARYING(8), c TIME WITHOUT TIME ZONE)", Postgres).(*CreateTableStmt)
	if stmt.Columns[0].Type.Name != "DOUBLE PRECISION" || stmt.Columns[1].Type.Name != "CHARACTER VARYING" || stmt.Columns[2].Type.Name != "TIME WITHOUT TIME ZONE" {
		t.Fatalf("tipe = %+v", stmt.Columns)
	}
	stmt = mustParseOne(t, "CREATE TABLE `t` (`id` INT(11) NOT NULL)", MySQL).(*CreateTableStmt)
	if stmt.Name[0] != "t" || stmt.Columns[0].Name != "id" || !reflect.DeepEqual(stmt.Columns[0].Type.Args, []int{11}) {
		t.Fatalf("mysql create = %+v", stmt)
	}
}

func TestParser_dropDanBanyakPernyataan(t *testing.T) {
	stmts := mustParse(t, "; DROP TABLE IF EXISTS a, b.c; SELECT 1; DROP TABLE d;", Postgres)
	if len(stmts) != 3 {
		t.Fatalf("stmts = %d", len(stmts))
	}
	drop := stmts[0].(*DropTableStmt)
	if !drop.IfExists || len(drop.Names) != 2 || !reflect.DeepEqual(drop.Names[1], QualifiedName{"b", "c"}) {
		t.Fatalf("drop = %+v", drop)
	}
	drop2 := stmts[2].(*DropTableStmt)
	if drop2.IfExists || !reflect.DeepEqual(drop2.Names[0], QualifiedName{"d"}) {
		t.Fatalf("drop2 = %+v", drop2)
	}
	if got := mustParse(t, "  ;; -- komentar\n", Postgres); len(got) != 0 {
		t.Fatalf("input kosong menghasilkan %+v", got)
	}
}

func TestParser_createDropIndex(t *testing.T) {
	idx := mustParseOne(t, "CREATE UNIQUE INDEX IF NOT EXISTS app.idx_nama ON app.barang (nama, kategori)", Postgres).(*CreateIndexStmt)
	if !idx.Unique || !idx.IfNotExists || !reflect.DeepEqual(idx.Name, QualifiedName{"app", "idx_nama"}) ||
		!reflect.DeepEqual(idx.Table, QualifiedName{"app", "barang"}) || !reflect.DeepEqual(idx.Columns, []string{"nama", "kategori"}) {
		t.Fatalf("create index = %+v", idx)
	}
	my := mustParseOne(t, "CREATE INDEX `idx` ON `t` (`a`)", MySQL).(*CreateIndexStmt)
	if my.Unique || my.IfNotExists || !reflect.DeepEqual(my.Name, QualifiedName{"idx"}) ||
		!reflect.DeepEqual(my.Table, QualifiedName{"t"}) || !reflect.DeepEqual(my.Columns, []string{"a"}) {
		t.Fatalf("create index mysql = %+v", my)
	}
	drop := mustParseOne(t, "DROP INDEX IF EXISTS idx_nama", Postgres).(*DropIndexStmt)
	if !drop.IfExists || !reflect.DeepEqual(drop.Name, QualifiedName{"idx_nama"}) || len(drop.Table) != 0 {
		t.Fatalf("drop index = %+v", drop)
	}
	dropOn := mustParseOne(t, "DROP INDEX idx_nama ON app.barang", MySQL).(*DropIndexStmt)
	if dropOn.IfExists || !reflect.DeepEqual(dropOn.Name, QualifiedName{"idx_nama"}) || !reflect.DeepEqual(dropOn.Table, QualifiedName{"app", "barang"}) {
		t.Fatalf("drop index on = %+v", dropOn)
	}
	for _, src := range []string{
		"CREATE INDEX idx ON t",
		"CREATE INDEX idx ON t ()",
		"CREATE INDEX ON t (a)",
		"CREATE UNIQUE TABLE t (a INT)",
		"DROP INDEX",
		"DROP INDEX IF idx",
		"DROP FOO x",
		"CREATE FOO x",
	} {
		if _, err := Parse(src, Postgres); err == nil {
			t.Fatalf("sintaks %q seharusnya error", src)
		}
	}
}

func TestParser_prepareExecuteDeallocate(t *testing.T) {
	prep := mustParseOne(t, "PREPARE cari (INT, TEXT) AS SELECT id FROM t WHERE id >= $1 AND nama = $2", Postgres).(*PrepareStmt)
	if prep.Name != "cari" || len(prep.ParamTypes) != 2 || prep.ParamTypes[0].Name != "INT" || prep.ParamTypes[1].Name != "TEXT" {
		t.Fatalf("prepare = %+v", prep)
	}
	body, ok := prep.Stmt.(*SelectStmt)
	if !ok || len(body.Items) != 1 || body.Where == nil {
		t.Fatalf("prepare body = %#v", prep.Stmt)
	}
	prepMy := mustParseOne(t, "PREPARE tambah AS INSERT INTO t (a, b) VALUES (?, ?) RETURNING a", MySQL).(*PrepareStmt)
	if prepMy.Name != "tambah" || len(prepMy.ParamTypes) != 0 || prepMy.Stmt == nil {
		t.Fatalf("prepare mysql = %+v", prepMy)
	}
	exec := mustParseOne(t, "EXECUTE cari (1, 'x')", Postgres).(*ExecuteStmt)
	if exec.Name != "cari" || len(exec.Args) != 2 {
		t.Fatalf("execute = %+v", exec)
	}
	execNoArgs := mustParseOne(t, "EXECUTE cari", Postgres).(*ExecuteStmt)
	if execNoArgs.Name != "cari" || len(execNoArgs.Args) != 0 {
		t.Fatalf("execute tanpa argumen = %+v", execNoArgs)
	}
	execEmpty := mustParseOne(t, "EXECUTE cari ()", Postgres).(*ExecuteStmt)
	if execEmpty.Name != "cari" || len(execEmpty.Args) != 0 {
		t.Fatalf("execute () = %+v", execEmpty)
	}
	deal := mustParseOne(t, "DEALLOCATE PREPARE cari", Postgres).(*DeallocateStmt)
	if deal.Name != "cari" || deal.All {
		t.Fatalf("deallocate = %+v", deal)
	}
	dealNoPrep := mustParseOne(t, "DEALLOCATE cari", MySQL).(*DeallocateStmt)
	if dealNoPrep.Name != "cari" || dealNoPrep.All {
		t.Fatalf("deallocate mysql = %+v", dealNoPrep)
	}
	dealAll := mustParseOne(t, "DEALLOCATE ALL", Postgres).(*DeallocateStmt)
	if !dealAll.All || dealAll.Name != "" {
		t.Fatalf("deallocate all = %+v", dealAll)
	}
	for _, src := range []string{
		"PREPARE p AS CREATE TABLE t (a INT)",
		"PREPARE p AS PREPARE q AS SELECT 1",
		"PREPARE p () AS SELECT 1",
		"PREPARE p SELECT 1",
		"EXECUTE",
		"EXECUTE p (1,",
		"DEALLOCATE",
		"DEALLOCATE PREPARE",
	} {
		if _, err := Parse(src, Postgres); err == nil {
			t.Fatalf("sintaks %q seharusnya error", src)
		}
	}
}

func TestParser_copy(t *testing.T) {
	stmt := mustParseOne(t, "COPY app.items (id, nama) FROM STDIN", Postgres).(*CopyStmt)
	if !reflect.DeepEqual(stmt.Table, QualifiedName{"app", "items"}) || !reflect.DeepEqual(stmt.Columns, []string{"id", "nama"}) {
		t.Fatalf("target COPY = %+v %+v", stmt.Table, stmt.Columns)
	}
	if stmt.Direction != CopyIn || stmt.Format != "text" || stmt.Delimiter != "\t" || stmt.Null != `\N` || stmt.Encoding != "UTF8" || stmt.Query != nil {
		t.Fatalf("COPY default = %+v", stmt)
	}

	stmt = mustParseOne(t, `COPY items FROM STDIN WITH (FORMAT csv, HEADER true, DELIMITER ';', NULL 'NA', QUOTE '~', ESCAPE '^')`, Postgres).(*CopyStmt)
	if stmt.Format != "csv" || !stmt.Header || stmt.Delimiter != ";" || stmt.Null != "NA" || stmt.Quote != "~" || stmt.Escape != "^" || stmt.Encoding != "UTF8" {
		t.Fatalf("COPY modern = %+v", stmt)
	}

	stmt = mustParseOne(t, "COPY items (nama) FROM STDIN WITH CSV HEADER DELIMITER ';' NULL ''", Postgres).(*CopyStmt)
	if stmt.Format != "csv" || !stmt.Header || stmt.Delimiter != ";" || stmt.Null != "" || stmt.Quote != `"` || stmt.Escape != `"` {
		t.Fatalf("COPY legacy = %+v", stmt)
	}

	stmt = mustParseOne(t, "COPY items FROM STDIN WITH (FORMAT binary)", Postgres).(*CopyStmt)
	if stmt.Format != "binary" || stmt.Delimiter != "" || stmt.Null != "" || stmt.Quote != "" || stmt.Escape != "" {
		t.Fatalf("COPY binary = %+v", stmt)
	}

	stmt = mustParseOne(t, "COPY (SELECT id, nama FROM items WHERE id > 1 ORDER BY id) TO STDOUT WITH (FORMAT csv)", Postgres).(*CopyStmt)
	if stmt.Query == nil || stmt.Direction != CopyOut || stmt.Format != "csv" || len(stmt.Table) != 0 {
		t.Fatalf("COPY query = %+v", stmt)
	}
	if stmt.Query.Where == nil || len(stmt.Query.OrderBy) != 1 {
		t.Fatalf("query COPY = %+v", stmt.Query)
	}

	for _, src := range []string{
		"COPY t FROM STDOUT",
		"COPY (SELECT 1) FROM STDIN",
		"COPY t TO",
		"COPY t FROM STDIN WITH (FORMAT)",
		"COPY t FROM STDIN WITH (TIDAKADA true)",
		"COPY t FROM STDIN WITH (HEADER mungkin)",
		"COPY t FROM STDIN WITH CSV (FORMAT csv)",
		"COPY t FROM STDIN WITH",
	} {
		if _, err := Parse(src, Postgres); err == nil {
			t.Fatalf("Parse(%q) seharusnya error", src)
		}
	}
}

func TestParser_dialek(t *testing.T) {
	// Backtick hanya MySQL.
	my := mustParseOne(t, "SELECT `x` FROM `t` WHERE x = ?", MySQL).(*SelectStmt)
	if my.From[0].Base.Name[0] != "t" {
		t.Fatalf("mysql = %+v", my)
	}
	if _, err := Parse("SELECT `x` FROM t", Postgres); err == nil {
		t.Fatal("backtick di PostgreSQL seharusnya error")
	}
	// $n parameter PostgreSQL; comment # hanya MySQL.
	pg := mustParseOne(t, "SELECT $1 -- bukan komentar", Postgres)
	if pg == nil {
		t.Fatal("nil")
	}
	if _, err := Parse("SELECT 1 # komentar", Postgres); err == nil {
		t.Fatal("# di PostgreSQL seharusnya error")
	}
	if _, err := Parse("SELECT 1 # komentar", MySQL); err != nil {
		t.Fatalf("MySQL # komentar error: %v", err)
	}
}

func TestParser_error(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"pernyataan tak didukung", "WITH x AS (SELECT 1) SELECT * FROM x"},
		{"bukan kata kunci", "123"},
		{"SELECT tanpa item", "SELECT FROM t"},
		{"trailing token", "SELECT 1 2"},
		{"koma menggantung", "SELECT a,"},
		{"JOIN tanpa ON", "SELECT * FROM a JOIN b"},
		{"CROSS tanpa JOIN", "SELECT * FROM a CROSS b"},
		{"INSERT tanpa VALUES", "INSERT INTO t (a)"},
		{"INSERT baris kosong", "INSERT INTO t VALUES ()"},
		{"UPDATE tanpa SET", "UPDATE t WHERE a = 1"},
		{"UPDATE assignment tanpa =", "UPDATE t SET a"},
		{"CREATE tanpa nama", "CREATE TABLE"},
		{"CREATE constraint salah", "CREATE TABLE t (a INT BOGUS)"},
		{"constraint tabel salah", "CREATE TABLE t (a INT, PRIMARY a)"},
		{"tipe argumen bukan angka", "CREATE TABLE t (a VARCHAR(x))"},
		{"IS salah", "SELECT x IS BOGUS"},
		{"cast tanpa AS", "SELECT CAST(x INT)"},
		{"string tak ditutup", "SELECT 'abc"},
		{"identifier tak ditutup", `SELECT "abc`},
		{"LIMIT tanpa ekspresi", "SELECT 1 LIMIT"},
		{"ORDER tanpa BY", "SELECT 1 ORDER"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmts, err := Parse(tc.src, Postgres)
			if err == nil {
				t.Fatalf("Parse(%q) berhasil: %+v", tc.src, stmts)
			}
			var perr *ParseError
			if !errors.As(err, &perr) {
				t.Fatalf("error bukan *ParseError: %T %v", err, err)
			}
			if perr.Pos.Line < 1 || perr.Pos.Column < 1 || perr.Message == "" || !strings.Contains(perr.Error(), "baris") {
				t.Fatalf("ParseError tidak lengkap: %+v", perr)
			}
		})
	}
}

func TestParser_posisiError(t *testing.T) {
	_, err := Parse("SELECT 1\nFROM", Postgres)
	var perr *ParseError
	if !errors.As(err, &perr) {
		t.Fatalf("err = %v", err)
	}
	if perr.Pos.Line != 2 || perr.Pos.Column != 5 {
		t.Fatalf("pos = %+v, mau baris 2 kolom 5", perr.Pos)
	}
}

func checkParserQualifiedName(q QualifiedName) error {
	if len(q) == 0 {
		return fmt.Errorf("nama objek kosong")
	}
	for i, part := range q {
		if part == "" {
			return fmt.Errorf("bagian nama objek ke-%d kosong", i+1)
		}
	}
	return nil
}

func checkParserTypeName(t TypeName) error {
	if t.Name == "" {
		return fmt.Errorf("nama tipe kosong")
	}
	for i, arg := range t.Args {
		if arg < 0 {
			return fmt.Errorf("argumen tipe ke-%d negatif: %d", i+1, arg)
		}
	}
	return nil
}

func checkParserSelectItems(items []SelectItem) error {
	if len(items) == 0 {
		return fmt.Errorf("daftar item SELECT kosong")
	}
	for i, item := range items {
		if err := checkParserExpr(item.Expr); err != nil {
			return fmt.Errorf("item SELECT ke-%d: %w", i+1, err)
		}
	}
	return nil
}

func checkParserExpr(e Expr) error {
	if e == nil {
		return fmt.Errorf("ekspresi nil")
	}
	switch v := e.(type) {
	case *Literal:
		switch v.Kind {
		case LiteralNull, LiteralBool, LiteralNumber, LiteralString, LiteralParameter, LiteralDefault:
		default:
			return fmt.Errorf("jenis literal tidak dikenal: %d", v.Kind)
		}
		if v.Kind != LiteralString && v.Value == "" {
			return fmt.Errorf("nilai literal kosong untuk jenis %d", v.Kind)
		}
	case *ColumnRef:
		if len(v.Parts) == 0 {
			return fmt.Errorf("ColumnRef tanpa bagian")
		}
		for _, part := range v.Parts {
			if part == "" {
				return fmt.Errorf("ColumnRef memuat bagian kosong")
			}
		}
	case *Star:
	case *UnaryExpr:
		switch v.Op {
		case "NOT", "-", "+", "~":
		default:
			return fmt.Errorf("operator unary tidak dikenal: %q", v.Op)
		}
		if err := checkParserExpr(v.Expr); err != nil {
			return fmt.Errorf("unary %q: %w", v.Op, err)
		}
	case *BinaryExpr:
		switch v.Op {
		case "OR", "AND", "=", "<>", "!=", "<", "<=", ">", ">=", "+", "-", "*", "/", "%", "||":
		default:
			return fmt.Errorf("operator biner tidak dikenal: %q", v.Op)
		}
		if err := checkParserExpr(v.Left); err != nil {
			return fmt.Errorf("biner %q kiri: %w", v.Op, err)
		}
		if err := checkParserExpr(v.Right); err != nil {
			return fmt.Errorf("biner %q kanan: %w", v.Op, err)
		}
	case *IsExpr:
		switch v.What {
		case "NULL", "TRUE", "FALSE", "UNKNOWN":
		default:
			return fmt.Errorf("IS tidak dikenal: %q", v.What)
		}
		if err := checkParserExpr(v.Expr); err != nil {
			return fmt.Errorf("IS %s: %w", v.What, err)
		}
	case *BetweenExpr:
		if err := checkParserExpr(v.Expr); err != nil {
			return fmt.Errorf("BETWEEN ekspresi: %w", err)
		}
		if err := checkParserExpr(v.Low); err != nil {
			return fmt.Errorf("BETWEEN batas bawah: %w", err)
		}
		if err := checkParserExpr(v.High); err != nil {
			return fmt.Errorf("BETWEEN batas atas: %w", err)
		}
	case *InExpr:
		if err := checkParserExpr(v.Expr); err != nil {
			return fmt.Errorf("IN ekspresi: %w", err)
		}
		if len(v.List) == 0 {
			return fmt.Errorf("daftar IN kosong")
		}
		for i, item := range v.List {
			if err := checkParserExpr(item); err != nil {
				return fmt.Errorf("IN item ke-%d: %w", i+1, err)
			}
		}
	case *LikeExpr:
		if err := checkParserExpr(v.Expr); err != nil {
			return fmt.Errorf("LIKE ekspresi: %w", err)
		}
		if err := checkParserExpr(v.Pattern); err != nil {
			return fmt.Errorf("LIKE pola: %w", err)
		}
	case *FuncCall:
		if v.Name == "" {
			return fmt.Errorf("nama fungsi kosong")
		}
		if v.Star && len(v.Args) != 0 {
			return fmt.Errorf("fungsi %q memakai * sekaligus argumen", v.Name)
		}
		for i, arg := range v.Args {
			if err := checkParserExpr(arg); err != nil {
				return fmt.Errorf("argumen fungsi %q ke-%d: %w", v.Name, i+1, err)
			}
		}
	case *CastExpr:
		if err := checkParserExpr(v.Expr); err != nil {
			return fmt.Errorf("CAST ekspresi: %w", err)
		}
		if err := checkParserTypeName(v.Type); err != nil {
			return fmt.Errorf("CAST tipe: %w", err)
		}
	default:
		return fmt.Errorf("jenis ekspresi tidak dikenal: %T", e)
	}
	return nil
}

func checkParserOptionalExpr(e Expr, nama string) error {
	if e == nil {
		return nil
	}
	if err := checkParserExpr(e); err != nil {
		return fmt.Errorf("%s: %w", nama, err)
	}
	return nil
}

func checkParserTransactionMode(mode TransactionMode) error {
	switch mode.Isolation {
	case IsolationDefault, IsolationReadCommitted, IsolationRepeatableRead, IsolationSerializable:
	default:
		return fmt.Errorf("level isolasi transaksi tidak dikenal: %d", mode.Isolation)
	}
	return nil
}

func checkParserStatement(stmt Statement) error {
	if stmt == nil {
		return fmt.Errorf("pernyataan nil")
	}
	switch s := stmt.(type) {
	case *SelectStmt:
		if err := checkParserSelectItems(s.Items); err != nil {
			return err
		}
		for i, from := range s.From {
			if err := checkParserQualifiedName(from.Base.Name); err != nil {
				return fmt.Errorf("FROM ke-%d: %w", i+1, err)
			}
			for j, join := range from.Joins {
				switch join.Type {
				case "INNER", "LEFT", "RIGHT", "FULL", "CROSS":
				default:
					return fmt.Errorf("FROM ke-%d join ke-%d: tipe tidak dikenal %q", i+1, j+1, join.Type)
				}
				if err := checkParserQualifiedName(join.Table.Name); err != nil {
					return fmt.Errorf("FROM ke-%d join ke-%d: %w", i+1, j+1, err)
				}
				if join.On != nil && len(join.Using) > 0 {
					return fmt.Errorf("FROM ke-%d join ke-%d: memuat ON dan USING sekaligus", i+1, j+1)
				}
				if join.Type != "CROSS" && join.On == nil && len(join.Using) == 0 {
					return fmt.Errorf("FROM ke-%d join ke-%d: %s JOIN tanpa ON/USING", i+1, j+1, join.Type)
				}
				if join.On != nil {
					if err := checkParserExpr(join.On); err != nil {
						return fmt.Errorf("FROM ke-%d join ke-%d ON: %w", i+1, j+1, err)
					}
				}
				for _, col := range join.Using {
					if col == "" {
						return fmt.Errorf("FROM ke-%d join ke-%d USING kolom kosong", i+1, j+1)
					}
				}
			}
		}
		if err := checkParserOptionalExpr(s.Where, "WHERE"); err != nil {
			return err
		}
		for i, e := range s.GroupBy {
			if err := checkParserExpr(e); err != nil {
				return fmt.Errorf("GROUP BY ke-%d: %w", i+1, err)
			}
		}
		if err := checkParserOptionalExpr(s.Having, "HAVING"); err != nil {
			return err
		}
		for i, ob := range s.OrderBy {
			if err := checkParserExpr(ob.Expr); err != nil {
				return fmt.Errorf("ORDER BY ke-%d: %w", i+1, err)
			}
		}
		if err := checkParserOptionalExpr(s.Limit, "LIMIT"); err != nil {
			return err
		}
		if err := checkParserOptionalExpr(s.Offset, "OFFSET"); err != nil {
			return err
		}
		if s.Lock != nil {
			switch s.Lock.Strength {
			case "UPDATE", "SHARE":
			default:
				return fmt.Errorf("SELECT lock strength tidak dikenal: %q", s.Lock.Strength)
			}
			if s.Lock.Nowait && s.Lock.SkipLocked {
				return fmt.Errorf("SELECT lock tidak boleh NOWAIT dan SKIP LOCKED sekaligus")
			}
		}
	case *InsertStmt:
		if err := checkParserQualifiedName(s.Table); err != nil {
			return err
		}
		for _, col := range s.Columns {
			if col == "" {
				return fmt.Errorf("kolom INSERT kosong")
			}
		}
		if len(s.Rows) == 0 {
			return fmt.Errorf("INSERT tanpa baris VALUES")
		}
		for i, row := range s.Rows {
			if len(row) == 0 {
				return fmt.Errorf("baris VALUES ke-%d kosong", i+1)
			}
			for j, e := range row {
				if err := checkParserExpr(e); err != nil {
					return fmt.Errorf("baris VALUES ke-%d nilai ke-%d: %w", i+1, j+1, err)
				}
			}
		}
		if len(s.Returning) > 0 {
			if err := checkParserSelectItems(s.Returning); err != nil {
				return fmt.Errorf("RETURNING: %w", err)
			}
		}
	case *UpdateStmt:
		if err := checkParserQualifiedName(s.Table); err != nil {
			return err
		}
		if len(s.Assignments) == 0 {
			return fmt.Errorf("UPDATE tanpa assignment")
		}
		for i, asg := range s.Assignments {
			if asg.Target == nil {
				return fmt.Errorf("assignment ke-%d tanpa target", i+1)
			}
			if err := checkParserExpr(asg.Target); err != nil {
				return fmt.Errorf("assignment ke-%d target: %w", i+1, err)
			}
			if err := checkParserExpr(asg.Value); err != nil {
				return fmt.Errorf("assignment ke-%d nilai: %w", i+1, err)
			}
		}
		if err := checkParserOptionalExpr(s.Where, "WHERE"); err != nil {
			return err
		}
		if len(s.Returning) > 0 {
			if err := checkParserSelectItems(s.Returning); err != nil {
				return fmt.Errorf("RETURNING: %w", err)
			}
		}
	case *DeleteStmt:
		if err := checkParserQualifiedName(s.Table); err != nil {
			return err
		}
		if err := checkParserOptionalExpr(s.Where, "WHERE"); err != nil {
			return err
		}
		if len(s.Returning) > 0 {
			if err := checkParserSelectItems(s.Returning); err != nil {
				return fmt.Errorf("RETURNING: %w", err)
			}
		}
	case *CreateTableStmt:
		if err := checkParserQualifiedName(s.Name); err != nil {
			return err
		}
		for i, col := range s.Columns {
			if col.Name == "" {
				return fmt.Errorf("kolom CREATE TABLE ke-%d tanpa nama", i+1)
			}
			if err := checkParserTypeName(col.Type); err != nil {
				return fmt.Errorf("kolom %q: %w", col.Name, err)
			}
			for j, c := range col.Constraints {
				switch c.Kind {
				case "PRIMARY KEY", "UNIQUE", "NOT NULL", "NULL":
				case "DEFAULT", "CHECK":
					if err := checkParserExpr(c.Expr); err != nil {
						return fmt.Errorf("kolom %q constraint ke-%d: %w", col.Name, j+1, err)
					}
				case "REFERENCES":
					if c.Ref == nil {
						return fmt.Errorf("kolom %q REFERENCES tanpa ref", col.Name)
					}
					if err := checkParserQualifiedName(c.Ref.Table); err != nil {
						return fmt.Errorf("kolom %q REFERENCES: %w", col.Name, err)
					}
				default:
					return fmt.Errorf("kolom %q constraint tidak dikenal: %q", col.Name, c.Kind)
				}
			}
		}
		for i, c := range s.Constraints {
			switch c.Kind {
			case "PRIMARY KEY", "UNIQUE":
				if len(c.Columns) == 0 {
					return fmt.Errorf("constraint tabel ke-%d tanpa kolom", i+1)
				}
			case "CHECK":
				if err := checkParserExpr(c.Expr); err != nil {
					return fmt.Errorf("constraint tabel ke-%d: %w", i+1, err)
				}
			case "FOREIGN KEY":
				if len(c.Columns) == 0 || c.Ref == nil {
					return fmt.Errorf("constraint tabel ke-%d FK tidak lengkap", i+1)
				}
				if err := checkParserQualifiedName(c.Ref.Table); err != nil {
					return fmt.Errorf("constraint tabel ke-%d FK: %w", i+1, err)
				}
			default:
				return fmt.Errorf("constraint tabel ke-%d tidak dikenal: %q", i+1, c.Kind)
			}
		}
	case *DropTableStmt:
		if len(s.Names) == 0 {
			return fmt.Errorf("DROP TABLE tanpa nama")
		}
		for i, name := range s.Names {
			if err := checkParserQualifiedName(name); err != nil {
				return fmt.Errorf("DROP TABLE ke-%d: %w", i+1, err)
			}
		}
	case *CreateIndexStmt:
		if err := checkParserQualifiedName(s.Name); err != nil {
			return err
		}
		if err := checkParserQualifiedName(s.Table); err != nil {
			return err
		}
		if len(s.Columns) == 0 {
			return fmt.Errorf("CREATE INDEX tanpa kolom")
		}
		for _, col := range s.Columns {
			if col == "" {
				return fmt.Errorf("kolom CREATE INDEX kosong")
			}
		}
	case *DropIndexStmt:
		if err := checkParserQualifiedName(s.Name); err != nil {
			return err
		}
		if len(s.Table) > 0 {
			if err := checkParserQualifiedName(s.Table); err != nil {
				return fmt.Errorf("DROP INDEX ON: %w", err)
			}
		}
	case *CopyStmt:
		if s.Query != nil {
			if len(s.Table) != 0 || len(s.Columns) != 0 {
				return fmt.Errorf("COPY query dengan tabel/kolom")
			}
			if s.Direction != CopyOut {
				return fmt.Errorf("COPY query bukan TO STDOUT")
			}
			if err := checkParserStatement(s.Query); err != nil {
				return fmt.Errorf("COPY query: %w", err)
			}
		} else {
			if err := checkParserQualifiedName(s.Table); err != nil {
				return err
			}
			for _, col := range s.Columns {
				if col == "" {
					return fmt.Errorf("kolom COPY kosong")
				}
			}
		}
		if s.Format == "" {
			return fmt.Errorf("COPY tanpa format")
		}
	case *PrepareStmt:
		if s.Name == "" {
			return fmt.Errorf("PREPARE tanpa nama")
		}
		for i, typ := range s.ParamTypes {
			if err := checkParserTypeName(typ); err != nil {
				return fmt.Errorf("PREPARE tipe ke-%d: %w", i+1, err)
			}
		}
		if s.Stmt == nil {
			return fmt.Errorf("PREPARE tanpa pernyataan")
		}
		switch s.Stmt.(type) {
		case *SelectStmt, *InsertStmt, *UpdateStmt, *DeleteStmt:
		default:
			return fmt.Errorf("PREPARE memuat pernyataan terlarang %T", s.Stmt)
		}
		if err := checkParserStatement(s.Stmt); err != nil {
			return fmt.Errorf("PREPARE body: %w", err)
		}
	case *ExecuteStmt:
		if s.Name == "" {
			return fmt.Errorf("EXECUTE tanpa nama")
		}
		for i, arg := range s.Args {
			if err := checkParserExpr(arg); err != nil {
				return fmt.Errorf("EXECUTE arg ke-%d: %w", i+1, err)
			}
		}
	case *DeallocateStmt:
		if s.All {
			if s.Name != "" {
				return fmt.Errorf("DEALLOCATE ALL dengan nama %q", s.Name)
			}
		} else if s.Name == "" {
			return fmt.Errorf("DEALLOCATE tanpa nama")
		}
	case *ConfigStmt:
		if s.Name == "" || (!s.Show && !s.ValueSet && s.Value == "" && !s.Default) {
			return fmt.Errorf("SHOW/SET konfigurasi tidak lengkap")
		}
	case *BeginStmt:
		if err := checkParserTransactionMode(s.Mode); err != nil {
			return err
		}
	case *CommitStmt, *RollbackStmt:
	case *SetTransactionStmt:
		if err := checkParserTransactionMode(s.Mode); err != nil {
			return err
		}
		if !s.Mode.IsolationSet && !s.Mode.ReadOnlySet {
			return fmt.Errorf("SET TRANSACTION tanpa mode")
		}
	case *SavepointStmt:
		if s.Name == "" {
			return fmt.Errorf("SAVEPOINT tanpa nama")
		}
	case *RollbackToStmt:
		if s.Name == "" {
			return fmt.Errorf("ROLLBACK TO tanpa nama")
		}
	case *ReleaseStmt:
		if s.Name == "" {
			return fmt.Errorf("RELEASE tanpa nama")
		}
	default:
		return fmt.Errorf("jenis pernyataan tidak dikenal: %T", stmt)
	}
	return nil
}

func walkParserExpr(e Expr, fn func(Expr) error) error {
	if e == nil {
		return nil
	}
	if err := fn(e); err != nil {
		return err
	}
	switch v := e.(type) {
	case *Literal, *ColumnRef, *Star:
		return nil
	case *UnaryExpr:
		return walkParserExpr(v.Expr, fn)
	case *BinaryExpr:
		if err := walkParserExpr(v.Left, fn); err != nil {
			return err
		}
		return walkParserExpr(v.Right, fn)
	case *IsExpr:
		return walkParserExpr(v.Expr, fn)
	case *BetweenExpr:
		if err := walkParserExpr(v.Expr, fn); err != nil {
			return err
		}
		if err := walkParserExpr(v.Low, fn); err != nil {
			return err
		}
		return walkParserExpr(v.High, fn)
	case *InExpr:
		if err := walkParserExpr(v.Expr, fn); err != nil {
			return err
		}
		for _, item := range v.List {
			if err := walkParserExpr(item, fn); err != nil {
				return err
			}
		}
		return nil
	case *LikeExpr:
		if err := walkParserExpr(v.Expr, fn); err != nil {
			return err
		}
		return walkParserExpr(v.Pattern, fn)
	case *FuncCall:
		for _, arg := range v.Args {
			if err := walkParserExpr(arg, fn); err != nil {
				return err
			}
		}
		return nil
	case *CastExpr:
		return walkParserExpr(v.Expr, fn)
	default:
		return nil
	}
}

func walkParserSelectItems(items []SelectItem, fn func(Expr) error) error {
	for _, item := range items {
		if err := walkParserExpr(item.Expr, fn); err != nil {
			return err
		}
	}
	return nil
}

func walkParserStatement(stmt Statement, fn func(Expr) error) error {
	switch s := stmt.(type) {
	case *SelectStmt:
		if err := walkParserSelectItems(s.Items, fn); err != nil {
			return err
		}
		for _, from := range s.From {
			for _, join := range from.Joins {
				if err := walkParserExpr(join.On, fn); err != nil {
					return err
				}
			}
		}
		if err := walkParserExpr(s.Where, fn); err != nil {
			return err
		}
		for _, e := range s.GroupBy {
			if err := walkParserExpr(e, fn); err != nil {
				return err
			}
		}
		if err := walkParserExpr(s.Having, fn); err != nil {
			return err
		}
		for _, ob := range s.OrderBy {
			if err := walkParserExpr(ob.Expr, fn); err != nil {
				return err
			}
		}
		if err := walkParserExpr(s.Limit, fn); err != nil {
			return err
		}
		return walkParserExpr(s.Offset, fn)
	case *InsertStmt:
		for _, row := range s.Rows {
			for _, e := range row {
				if err := walkParserExpr(e, fn); err != nil {
					return err
				}
			}
		}
		return walkParserSelectItems(s.Returning, fn)
	case *UpdateStmt:
		for _, asg := range s.Assignments {
			if asg.Target != nil {
				if err := walkParserExpr(asg.Target, fn); err != nil {
					return err
				}
			}
			if err := walkParserExpr(asg.Value, fn); err != nil {
				return err
			}
		}
		if err := walkParserExpr(s.Where, fn); err != nil {
			return err
		}
		return walkParserSelectItems(s.Returning, fn)
	case *DeleteStmt:
		if err := walkParserExpr(s.Where, fn); err != nil {
			return err
		}
		return walkParserSelectItems(s.Returning, fn)
	case *CreateTableStmt:
		for _, col := range s.Columns {
			for _, c := range col.Constraints {
				if err := walkParserExpr(c.Expr, fn); err != nil {
					return err
				}
			}
		}
		for _, c := range s.Constraints {
			if err := walkParserExpr(c.Expr, fn); err != nil {
				return err
			}
		}
		return nil
	case *CopyStmt:
		if s.Query != nil {
			return walkParserStatement(s.Query, fn)
		}
		return nil
	case *PrepareStmt:
		return walkParserStatement(s.Stmt, fn)
	case *ExecuteStmt:
		for _, arg := range s.Args {
			if err := walkParserExpr(arg, fn); err != nil {
				return err
			}
		}
		return nil
	default:
		return nil
	}
}

// checkParserFormatExpr memastikan formatExpr menghasilkan SQL yang dapat
// diparse ulang menjadi AST ekspresi yang sama (format dipakai katalog).
func checkParserFormatExpr(e Expr) error {
	formatted := formatExpr(e)
	if formatted == "" {
		return fmt.Errorf("formatExpr(%T) kosong", e)
	}
	stmts, err := Parse("SELECT "+formatted, Postgres)
	if err != nil {
		return fmt.Errorf("format %q gagal diparse ulang: %w", formatted, err)
	}
	if len(stmts) != 1 {
		return fmt.Errorf("format %q menghasilkan %d pernyataan", formatted, len(stmts))
	}
	sel, ok := stmts[0].(*SelectStmt)
	if !ok || len(sel.Items) != 1 || len(sel.From) != 0 || sel.Where != nil ||
		len(sel.GroupBy) != 0 || sel.Having != nil || len(sel.OrderBy) != 0 ||
		sel.Limit != nil || sel.Offset != nil {
		return fmt.Errorf("format %q bukan SELECT ekspresi tunggal: %#v", formatted, stmts[0])
	}
	got := sel.Items[0].Expr
	if !reflect.DeepEqual(e, got) {
		return fmt.Errorf("format %q mengubah AST: %#v -> %#v", formatted, e, got)
	}
	if formatted2 := formatExpr(got); formatted2 != formatted {
		return fmt.Errorf("format tidak stabil: %q -> %q", formatted, formatted2)
	}
	return nil
}

// checkParsedSQL memeriksa invarian hasil Parse: error selalu ParseError
// berposisi valid, atau daftar AST utuh tanpa node nil.
func checkParsedSQL(src string, dialect Dialect) error {
	stmts, err := Parse(src, dialect)
	if err != nil {
		var perr *ParseError
		if !errors.As(err, &perr) {
			return fmt.Errorf("error bukan *ParseError: %T", err)
		}
		if perr.Message == "" {
			return fmt.Errorf("ParseError tanpa pesan")
		}
		if perr.Pos.Line < 1 || perr.Pos.Column < 1 {
			return fmt.Errorf("posisi ParseError tidak valid: %+v", perr.Pos)
		}
		if perr.Pos.Offset < 0 || perr.Pos.Offset > len(src) {
			return fmt.Errorf("offset ParseError di luar sumber: %d (len %d)", perr.Pos.Offset, len(src))
		}
		if !strings.Contains(perr.Error(), "baris") {
			return fmt.Errorf("ParseError.Error() tidak memuat baris: %q", perr.Error())
		}
		return nil
	}
	for i, stmt := range stmts {
		if err := checkParserStatement(stmt); err != nil {
			return fmt.Errorf("pernyataan ke-%d (%T): %w", i+1, stmt, err)
		}
		if dialect == Postgres {
			if err := walkParserStatement(stmt, checkParserFormatExpr); err != nil {
				return fmt.Errorf("pernyataan ke-%d (%T) format: %w", i+1, stmt, err)
			}
		}
	}
	stmts2, err2 := Parse(src, dialect)
	if err2 != nil {
		return fmt.Errorf("parse tidak deterministik: kedua menghasilkan error %w", err2)
	}
	if !reflect.DeepEqual(stmts, stmts2) {
		return fmt.Errorf("parse tidak deterministik: AST berbeda")
	}
	return nil
}

func TestParser_invariantAST(t *testing.T) {
	cases := []struct {
		src     string
		dialect Dialect
	}{
		{"", Postgres},
		{";; -- komentar\n", Postgres},
		{"SELECT DISTINCT a, COUNT(*) AS n FROM t LEFT JOIN u USING (id) WHERE a BETWEEN 1 AND 5 GROUP BY a HAVING COUNT(*) > 0 ORDER BY a DESC LIMIT 10 OFFSET 2", Postgres},
		{"SELECT * FROM a CROSS JOIN b", MySQL},
		{"SELECT \"nama kolom\" FROM \"tabel aneh\"", Postgres},
		{"INSERT INTO t (a, b) VALUES (DEFAULT, 'x'), (1, E'a\\n''b') RETURNING *", Postgres},
		{"UPDATE t AS x SET a = DEFAULT, b = b + 1 WHERE id = $1 RETURNING id", Postgres},
		{"DELETE FROM t WHERE id = ?", MySQL},
		{"CREATE TABLE IF NOT EXISTS s.t (id INT PRIMARY KEY, n VARCHAR(10) NOT NULL DEFAULT 'x' CHECK (n <> ''), CONSTRAINT fk FOREIGN KEY (id) REFERENCES u (id))", Postgres},
		{"CREATE UNIQUE INDEX IF NOT EXISTS idx_t_n ON t (n)", Postgres},
		{"DROP INDEX IF EXISTS idx_t_n ON t", MySQL},
		{"DROP TABLE IF EXISTS a, s.b", Postgres},
		{"PREPARE cari (INT, TEXT) AS SELECT id FROM t WHERE id = $1 AND nama = $2", Postgres},
		{"PREPARE tambah AS INSERT INTO t (a) VALUES (?)", MySQL},
		{"EXECUTE cari (1, 'x'); DEALLOCATE PREPARE cari; DEALLOCATE ALL", Postgres},
		{"COPY t (a, b) FROM STDIN WITH (FORMAT csv, HEADER true, DELIMITER ',', NULL 'NA', QUOTE '\"', ESCAPE '\\\\')", Postgres},
		{"COPY t FROM STDIN WITH CSV HEADER DELIMITER ';' NULL ''", Postgres},
		{"COPY (SELECT a, b FROM t WHERE a > 1) TO STDOUT WITH (FORMAT binary)", Postgres},
		{"SELECT 'tidak ditutup", Postgres},
		{"SELECT 1\nFROM", Postgres},
		{"SELECT /* tidak ditutup", MySQL},
	}
	for _, tc := range cases {
		if err := checkParsedSQL(tc.src, tc.dialect); err != nil {
			t.Fatalf("checkParsedSQL(%q, %v): %v", tc.src, tc.dialect, err)
		}
	}
}

func TestParser_showSetSessionSettings(t *testing.T) {
	cases := []struct {
		src      string
		wantName string
		wantVal  string
		show     bool
		def      bool
		valueSet bool
	}{
		{"SHOW TimeZone", "TimeZone", "", true, false, false},
		{"SHOW TIME ZONE", "TimeZone", "", true, false, false},
		{"SET TimeZone TO 'UTC'", "TimeZone", "UTC", false, false, true},
		{"SET SESSION application_name = 'client'", "application_name", "client", false, false, true},
		{"SET DateStyle TO ISO, MDY", "DateStyle", "ISO, MDY", false, false, true},
		{"SET TIME ZONE 'UTC'", "TimeZone", "UTC", false, false, true},
		{"SET TIME ZONE ''", "TimeZone", "", false, false, true},
		{"SET client_encoding TO DEFAULT", "client_encoding", "", false, true, false},
		{"SET application_name TO 5e2", "application_name", "5e2", false, false, true},
	}
	for _, tc := range cases {
		stmt := mustParseOne(t, tc.src, Postgres).(*ConfigStmt)
		if stmt.Name != tc.wantName || stmt.Value != tc.wantVal || stmt.Show != tc.show || stmt.Default != tc.def || stmt.ValueSet != tc.valueSet {
			t.Errorf("Parse(%q) = %+v", tc.src, stmt)
		}
	}
	for _, src := range []string{"SET LOCAL TimeZone TO 'UTC'"} {
		if _, err := Parse(src, Postgres); err == nil {
			t.Errorf("Parse(%q) harus menolak sintaks ini", src)
		}
	}
}

func FuzzParse(f *testing.F) {
	seeds := []struct {
		src string
		d   byte
	}{
		{"SELECT 1", 0},
		{"SELECT DISTINCT a, COUNT(*) FROM t JOIN u ON t.id = u.id WHERE a >= $1 ORDER BY a DESC LIMIT 10", 0},
		{"SELECT id FROM t WHERE id = $1 FOR UPDATE", 0},
		{"SELECT id FROM t ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED", 1},
		{"SELECT id FROM t FOR SHARE NOWAIT", 0},
		{"SELECT id FROM t FOR UPDATE SKIP", 1},
		{"INSERT INTO t (a, b) VALUES (1, 'x'), (2, 'y') RETURNING a", 0},
		{"UPDATE t SET a = a + 1 WHERE id = $1; DELETE FROM t WHERE id = $2", 0},
		{"CREATE TABLE IF NOT EXISTS t (id INT PRIMARY KEY, n VARCHAR(10) NOT NULL)", 1},
		{"CREATE TABLE t (id INT, CHECK (id > 0), FOREIGN KEY (id) REFERENCES u (id))", 0},
		{"CREATE UNIQUE INDEX IF NOT EXISTS idx_t_n ON t (n)", 0},
		{"DROP INDEX IF EXISTS idx_t_n", 1},
		{"DROP TABLE IF EXISTS t", 0},
		{"PREPARE cari (INT, TEXT) AS SELECT id FROM t WHERE id = $1 AND nama = $2", 0},
		{"PREPARE tambah AS INSERT INTO t (a) VALUES (?)", 1},
		{"EXECUTE cari (1, 'x'); DEALLOCATE PREPARE cari", 0},
		{"DEALLOCATE ALL", 1},
		{"SELECT `a` FROM t WHERE x = ? # c\n", 1},
		{"SELECT 'tidak ditutup", 0},
		{"SELECT (1 + (2 * 3))", 0},
		{"SELECT a FROM t WHERE b IS NOT NULL AND c NOT BETWEEN 1 AND 2 AND d NOT ILIKE 'x%' AND e NOT IN (1, 2)", 0},
		{"SELECT CAST(x AS NUMERIC(10, 2)), y::VARCHAR(10) FROM t", 0},
		{"SELECT NOT (a OR b) AND -c + ~d FROM t", 0},
		{"SELECT \"nama kolom\" FROM \"tabel aneh\"", 0},
		{"SELECT 'it''s', E'a\\n''b' -- komentar\n", 0},
		{"SELECT 0x10, 1.5e-3, .5", 1},
		{"SELECT 1 /* blok /* bersarang */ */", 0},
		{"SELECT 1 /* blok tidak ditutup", 1},
		{"SELECT 1 # komentar\n", 1},
		{"SELECT 1 # bukan komentar", 0},
		{"PREPARE p AS CREATE TABLE t (a INT)", 0},
		{"DEALLOCATE PREPARE p", 0},
		{"COPY t FROM STDIN WITH (FORMAT csv, HEADER, DELIMITER ',')", 0},
		{"COPY t (a) TO STDOUT WITH CSV HEADER", 0},
		{"COPY (SELECT a FROM t ORDER BY a) TO STDOUT WITH (FORMAT binary)", 0},
		{"SHOW TimeZone", 0},
		{"SET TIME ZONE 'UTC'", 0},
		{"SET DateStyle TO ISO, MDY", 0},
		{"COPY t FROM STDIN WITH (FORMAT xyz, HEADER false, DELIMITER ';')", 1},
		{"COPY t TO STDOUT WITH (ENCODING 'UTF8')", 0},
		{"BEGIN ISOLATION LEVEL REPEATABLE READ, READ ONLY", 0},
		{"START TRANSACTION ISOLATION LEVEL READ COMMITTED READ WRITE", 1},
		{"BEGIN ISOLATION LEVEL READ UNCOMMITTED", 0},
		{"COMMIT WORK; END; ROLLBACK; ABORT", 0},
		{"SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY", 0},
		{"SHOW transaction_isolation", 0},
		{"SAVEPOINT s1; ROLLBACK TO SAVEPOINT s1; RELEASE SAVEPOINT s1", 0},
		{"BEGIN ISOLATION LEVEL SERIALIZABLE", 1},
		{"SET TRANSACTION", 0},
		{"ROLLBACK TO", 1},
		{";; SELECT 1;;", 0},
	}
	for _, s := range seeds {
		f.Add(s.src, s.d)
	}
	f.Fuzz(func(t *testing.T, src string, d byte) {
		if len(src) > 4096 {
			return
		}
		primary := Postgres
		if d%2 == 1 {
			primary = MySQL
		}
		if err := checkParsedSQL(src, primary); err != nil {
			t.Fatalf("dialek %v: %v (sumber %q)", primary, err, src)
		}
		other := Postgres
		if primary == Postgres {
			other = MySQL
		}
		if err := checkParsedSQL(src, other); err != nil {
			t.Fatalf("dialek %v: %v (sumber %q)", other, err, src)
		}
	})
}

func TestParse_namaParameterSesi_harusIdentifier(t *testing.T) {
	for _, src := range []string{"SET ''=0", "SET 'TimeZone' = 'UTC'", "SET 1 = 2", "SET SESSION '' TO x", `SET "" = 0`, "SHOW ''", "SHOW 1"} {
		if _, err := Parse(src, Postgres); err == nil {
			t.Errorf("%q harus ditolak", src)
		}
	}
	for _, src := range []string{"SET TimeZone = 'UTC'", `SET "TimeZone" TO 'UTC'`, "SET application_name = ''", "SET TIME ZONE ''", "SHOW TimeZone", "SHOW TIME ZONE"} {
		if _, err := Parse(src, Postgres); err != nil {
			t.Errorf("%q: %v", src, err)
		}
	}
}
