package sql

import (
	"context"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

func TestInferParameterTypes_ddlTransaksi_mengikutiRollback(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "CREATE TABLE probe (id INT PRIMARY KEY, v TEXT)")
	for _, query := range []string{
		"INSERT INTO probe VALUES ($1, $2)",
		"UPDATE probe SET v = $2 WHERE id = $1",
		"SELECT v FROM probe WHERE id = $1 AND v = $2",
		"DELETE FROM probe WHERE id = $1 AND v = $2",
	} {
		ps, err := s.Prepare(query, Postgres)
		if err != nil {
			t.Fatal(err)
		}
		if got := ps.InferParameterTypes(); len(got) != 2 || got[0].Kind != DataInt || got[1].Kind != DataText {
			t.Fatalf("%s: tipe parameter %v", query, got)
		}
	}
	mustExecSQL(t, s, "ROLLBACK")
	assertSQLCode(t, s, "SELECT * FROM probe", "IC3002")
}

func TestDescribe_selectMetadataDanParameter(t *testing.T) {
	s, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()

	ps, err := s.Prepare(`SELECT id, nama AS alias, skor, aktif, (1 + 2) AS total,
		CAST($1 AS TEXT) AS casted, $2 AS p
		FROM users WHERE id = $2 ORDER BY id`, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if ps.ParameterCount() != 2 {
		t.Fatalf("ParameterCount = %d, mau 2", ps.ParameterCount())
	}
	cols, err := ps.Describe()
	if err != nil {
		t.Fatal(err)
	}
	wantNames := []string{"id", "alias", "skor", "aktif", "total", "casted", "p"}
	if len(cols) != len(wantNames) {
		t.Fatalf("jumlah kolom = %d, mau %d: %+v", len(cols), len(wantNames), cols)
	}
	wantKinds := []DataType{DataInt, DataText, DataNumeric, DataBool, DataInt, DataText, DataTypeUnknown}
	for i, col := range cols {
		if col.Name != wantNames[i] || col.Type.Kind != wantKinds[i] {
			t.Fatalf("kolom %d = %+v, mau nama %q tipe %v", i, col, wantNames[i], wantKinds[i])
		}
	}
	if cols[2].Type.Precision != 10 || cols[2].Type.Scale != 2 {
		t.Fatalf("NUMERIC metadata = %+v, mau presisi 10 skala 2", cols[2].Type)
	}

	withTypes, err := ps.DescribeWithParameterTypes([]ColumnType{
		{Kind: DataText},
		{Kind: DataInt},
	})
	if err != nil {
		t.Fatal(err)
	}
	if withTypes[6].Type.Kind != DataInt {
		t.Fatalf("tipe parameter $2 pada proyeksi = %v, mau INT", withTypes[6].Type.Kind)
	}
	if _, err := ps.DescribeWithParameterTypes([]ColumnType{{Kind: DataInt}}); !errs.Is(err, "IC2004") {
		t.Fatalf("DescribeWithParameterTypes jumlah salah = %v, mau IC2004", err)
	}

	inferred := ps.InferParameterTypes()
	if len(inferred) != 2 || inferred[0].Kind != DataText || inferred[1].Kind != DataInt {
		t.Fatalf("InferParameterTypes = %+v, mau [TEXT INT]", inferred)
	}
}

func TestSession_pgTablesVirtualReadOnly(t *testing.T) {
	s, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	s.SetSystemCatalog("pg_catalog.pg_tables", Table{
		Name: QualifiedName{"pg_catalog", "pg_tables"},
		Columns: []Column{
			{Name: "schemaname", Type: TypeName{Name: "TEXT"}},
			{Name: "tablename", Type: TypeName{Name: "TEXT"}},
			{Name: "tableowner", Type: TypeName{Name: "TEXT"}},
			{Name: "tablespace", Type: TypeName{Name: "TEXT"}},
			{Name: "hasindexes", Type: TypeName{Name: "BOOLEAN"}},
			{Name: "hasrules", Type: TypeName{Name: "BOOLEAN"}},
		},
	})
	result, err := s.ExecuteSQL(context.Background(), `SELECT tablename, hasindexes FROM pg_catalog.pg_tables WHERE schemaname = 'public' ORDER BY tablename LIMIT 1`, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rows) != 1 || result.Rows[0][0].Text != "logs" || result.Rows[0][1].Kind != ValueBool {
		t.Fatalf("pg_tables query = %+v", result.Rows)
	}
	if _, err := s.ExecuteSQL(context.Background(), `CREATE TABLE pg_catalog.new_table (x INT)`, Postgres); err == nil {
		t.Fatal("DDL pada schema sistem harus ditolak")
	}
}

func TestSession_informationSchema_bacaSaja(t *testing.T) {
	s, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	s.SetRuntimeInfo("operator", "appdb", "PostgreSQL 16.0")
	s.SetSystemCatalog("information_schema.schemata", Table{Name: QualifiedName{"information_schema", "schemata"}, Columns: []Column{
		{Name: "catalog_name", Type: TypeName{Name: "TEXT"}}, {Name: "schema_name", Type: TypeName{Name: "TEXT"}}, {Name: "schema_owner", Type: TypeName{Name: "TEXT"}},
	}})
	s.SetSystemCatalog("information_schema.tables", Table{Name: QualifiedName{"information_schema", "tables"}, Columns: []Column{
		{Name: "table_catalog", Type: TypeName{Name: "TEXT"}}, {Name: "table_schema", Type: TypeName{Name: "TEXT"}}, {Name: "table_name", Type: TypeName{Name: "TEXT"}},
		{Name: "table_type", Type: TypeName{Name: "TEXT"}}, {Name: "is_insertable_into", Type: TypeName{Name: "TEXT"}}, {Name: "is_typed", Type: TypeName{Name: "TEXT"}},
	}})
	s.SetSystemCatalog("information_schema.columns", Table{Name: QualifiedName{"information_schema", "columns"}, Columns: []Column{
		{Name: "table_catalog", Type: TypeName{Name: "TEXT"}}, {Name: "table_schema", Type: TypeName{Name: "TEXT"}}, {Name: "table_name", Type: TypeName{Name: "TEXT"}},
		{Name: "column_name", Type: TypeName{Name: "TEXT"}}, {Name: "ordinal_position", Type: TypeName{Name: "BIGINT"}}, {Name: "column_default", Type: TypeName{Name: "TEXT"}},
		{Name: "is_nullable", Type: TypeName{Name: "TEXT"}}, {Name: "data_type", Type: TypeName{Name: "TEXT"}}, {Name: "character_maximum_length", Type: TypeName{Name: "BIGINT"}},
		{Name: "numeric_precision", Type: TypeName{Name: "BIGINT"}}, {Name: "numeric_scale", Type: TypeName{Name: "BIGINT"}}, {Name: "udt_catalog", Type: TypeName{Name: "TEXT"}},
		{Name: "udt_schema", Type: TypeName{Name: "TEXT"}}, {Name: "udt_name", Type: TypeName{Name: "TEXT"}}, {Name: "is_identity", Type: TypeName{Name: "TEXT"}}, {Name: "is_generated", Type: TypeName{Name: "TEXT"}},
	}})
	sqlText := `SELECT table_schema, table_name FROM information_schema.tables WHERE table_catalog = 'appdb' AND table_name = 'users'`
	result, err := s.ExecuteSQL(context.Background(), sqlText, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rows) != 1 || result.Rows[0][0].Text != "public" || result.Rows[0][1].Text != "users" {
		t.Fatalf("information_schema.tables = %+v", result.Rows)
	}
	result, err = s.ExecuteSQL(context.Background(), `SELECT schema_name FROM information_schema.schemata WHERE schema_name = 'public'`, Postgres)
	if err != nil || len(result.Rows) != 1 || result.Rows[0][0].Text != "public" {
		t.Fatalf("information_schema.schemata = %+v, %v", result, err)
	}
	result, err = s.ExecuteSQL(context.Background(), `SELECT column_name, ordinal_position, data_type, is_nullable FROM information_schema.columns WHERE table_name = 'users' AND column_name = 'skor'`, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rows) != 1 || result.Rows[0][0].Text != "skor" || result.Rows[0][1].Int != 5 || result.Rows[0][2].Text != "numeric" || result.Rows[0][3].Text != "YES" {
		t.Fatalf("information_schema.columns = %+v", result.Rows)
	}
	result, err = s.ExecuteSQL(context.Background(), `SELECT column_default, character_maximum_length, numeric_precision, numeric_scale FROM information_schema.columns WHERE table_name = 'users' AND column_name = 'id'`, Postgres)
	if err != nil || len(result.Rows) != 1 || result.Rows[0][0].Kind != ValueNull || result.Rows[0][1].Kind != ValueNull || result.Rows[0][2].Kind != ValueNull || result.Rows[0][3].Kind != ValueNull {
		t.Fatalf("metadata NULL information_schema.columns = %+v, %v", result, err)
	}
	if _, err := s.ExecuteSQL(context.Background(), `DROP TABLE information_schema.tables`, Postgres); err == nil {
		t.Fatal("DDL pada information_schema harus ditolak")
	}
	if _, err := s.ExecuteSQL(context.Background(), `DELETE FROM information_schema.tables`, Postgres); err == nil {
		t.Fatal("DML pada information_schema harus ditolak")
	}
	if _, err := s.ExecuteSQL(context.Background(), `CREATE TABLE information_schema.fake (id INT)`, Postgres); err == nil {
		t.Fatal("DDL pada schema sistem harus ditolak di parser/executor")
	}
}

func TestDescribe_dmlReturningDanTanpaBaris(t *testing.T) {
	s, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()

	ins, err := s.Prepare(`INSERT INTO users (id, nama, kota, umur) VALUES ($1, $2, $3, $4) RETURNING id, nama, umur`, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	cols, err := ins.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if len(cols) != 3 ||
		cols[0].Name != "id" || cols[0].Type.Kind != DataInt ||
		cols[1].Name != "nama" || cols[1].Type.Kind != DataText ||
		cols[2].Name != "umur" || cols[2].Type.Kind != DataInt {
		t.Fatalf("metadata RETURNING = %+v", cols)
	}
	inferred := ins.InferParameterTypes()
	want := []DataType{DataInt, DataText, DataText, DataInt}
	if len(inferred) != len(want) {
		t.Fatalf("InferParameterTypes = %+v", inferred)
	}
	for i, k := range want {
		if inferred[i].Kind != k {
			t.Fatalf("tipe parameter %d = %v, mau %v", i+1, inferred[i].Kind, k)
		}
	}

	for _, sqlText := range []string{
		`UPDATE users SET nama = $1 WHERE id = $2`,
		`DELETE FROM users WHERE id = $1`,
	} {
		ps, err := s.Prepare(sqlText, Postgres)
		if err != nil {
			t.Fatalf("Prepare(%q): %v", sqlText, err)
		}
		cols, err := ps.Describe()
		if err != nil {
			t.Fatal(err)
		}
		if len(cols) != 0 {
			t.Fatalf("Describe(%q) = %+v, mau nil", sqlText, cols)
		}
	}

	upd, err := s.Prepare(`UPDATE users SET umur = $1 WHERE id = $2 RETURNING id, umur`, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	cols, err = upd.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if len(cols) != 2 || cols[1].Type.Kind != DataInt {
		t.Fatalf("metadata UPDATE RETURNING = %+v", cols)
	}

	del, err := s.Prepare(`DELETE FROM users WHERE id = $1 RETURNING *`, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	cols, err = del.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if len(cols) != 6 || cols[0].Name != "id" || cols[5].Name != "aktif" {
		t.Fatalf("metadata DELETE RETURNING * = %+v", cols)
	}
}

func TestDescribe_tipeDeklarasiMenangDanSession(t *testing.T) {
	s, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()

	stmts, err := Parse("SELECT $1 AS nilai", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := newPreparedStatement(s, Postgres, "", stmts[0], []TypeName{{Name: "INT"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := ps.ParameterTypes(); len(got) != 1 || got[0].Kind != DataInt {
		t.Fatalf("ParameterTypes = %+v", got)
	}
	if got := ps.InferParameterTypes(); len(got) != 1 || got[0].Kind != DataInt {
		t.Fatalf("InferParameterTypes = %+v, mau INT dari deklarasi", got)
	}
	cols, err := ps.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if len(cols) != 1 || cols[0].Name != "nilai" || cols[0].Type.Kind != DataInt {
		t.Fatalf("Describe = %+v, mau nilai INT", cols)
	}

	sel, err := Parse("SELECT id, nama FROM users", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	cols, err = s.Describe(sel[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(cols) != 2 || cols[0].Type.Kind != DataInt || cols[1].Type.Kind != DataText {
		t.Fatalf("Session.Describe = %+v", cols)
	}
	if cols, err := s.Describe(nil); err != nil || cols != nil {
		t.Fatalf("Session.Describe(nil) = %+v, %v", cols, err)
	}
	missing, err := Parse("SELECT * FROM tidak_ada", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Describe(missing[0]); !errs.Is(err, "IC3002") {
		t.Fatalf("Session.Describe tabel hilang = %v, mau IC3002", err)
	}
	var nilSession *Session
	if _, err := nilSession.Describe(sel[0]); !errs.Is(err, "IC2004") {
		t.Fatalf("nilSession.Describe = %v, mau IC2004", err)
	}
}
