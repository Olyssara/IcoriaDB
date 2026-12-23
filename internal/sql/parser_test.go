package sql

import (
	"errors"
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

func FuzzParse(f *testing.F) {
	seeds := []struct {
		src string
		d   byte
	}{
		{"SELECT 1", 0},
		{"SELECT DISTINCT a, COUNT(*) FROM t JOIN u ON t.id = u.id WHERE a >= $1 ORDER BY a DESC LIMIT 10", 0},
		{"INSERT INTO t (a, b) VALUES (1, 'x'), (2, 'y') RETURNING a", 0},
		{"UPDATE t SET a = a + 1 WHERE id = $1; DELETE FROM t WHERE id = $2", 0},
		{"CREATE TABLE IF NOT EXISTS t (id INT PRIMARY KEY, n VARCHAR(10) NOT NULL)", 1},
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
	}
	for _, s := range seeds {
		f.Add(s.src, s.d)
	}
	f.Fuzz(func(t *testing.T, src string, d byte) {
		if len(src) > 4096 {
			return
		}
		dialect := Postgres
		if d%2 == 1 {
			dialect = MySQL
		}
		stmts, err := Parse(src, dialect)
		if err != nil {
			var perr *ParseError
			if !errors.As(err, &perr) {
				t.Fatalf("error bukan *ParseError: %T", err)
			}
			if perr.Message == "" {
				t.Fatal("ParseError tanpa pesan")
			}
			return
		}
		_ = stmts
	})
}
