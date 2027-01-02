package pg

import (
	"strconv"
	"strings"
	"testing"
)

func TestQuery_psqlSkemaDanNama_identitasTabel(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	simpleExecute(t, h, `CREATE TABLE "Mixed" (id INT PRIMARY KEY)`, "CREATE TABLE", 'I')
	simpleExecute(t, h, `CREATE TABLE audit."Mixed" (lain TEXT)`, "CREATE TABLE", 'I')
	const lookup = `SELECT c.oid, n.nspname, c.relname FROM pg_catalog.pg_class c
		LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relname OPERATOR(pg_catalog.~) '^(Mixed)$' COLLATE pg_catalog.default AND `
	for _, tc := range []struct{ predicate, schema, column string }{
		{"pg_catalog.pg_table_is_visible(c.oid)", "public", "id"},
		{"n.nspname OPERATOR(pg_catalog.~) '^(audit)$' COLLATE pg_catalog.default", "audit", "lain"},
	} {
		_, rows := runSimpleQueryRows(t, h, lookup+tc.predicate+" ORDER BY 2, 3")
		if len(rows) != 1 || rows[0][1] != tc.schema || rows[0][2] != "Mixed" {
			t.Fatalf("lookup %s: %v", tc.schema, rows)
		}
		oid := rows[0][0]
		if _, err := strconv.ParseUint(oid, 10, 64); err != nil {
			t.Fatal(err)
		}
		_, columns := runSimpleQueryRows(t, h, `SELECT a.attname FROM pg_catalog.pg_attribute a WHERE a.attrelid = '`+oid+`' AND a.attnum > 0`)
		if len(columns) != 1 || columns[0][0] != tc.column {
			t.Fatalf("kolom %s: %v", tc.schema, columns)
		}
	}
}

func TestQuery_psqlFilter_namaDanAwalan(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()
	simpleExecute(t, h, "CREATE TABLE abc_1 (id INT PRIMARY KEY)", "CREATE TABLE", 'I')
	simpleExecute(t, h, "CREATE TABLE abcx1 (id INT PRIMARY KEY)", "CREATE TABLE", 'I')
	const list = `SELECT c.relname FROM pg_catalog.pg_class c WHERE c.relkind IN ('r','p','')
		AND c.relname OPERATOR(pg_catalog.~) '^(abc_.*)$' COLLATE pg_catalog.default
		AND pg_catalog.pg_table_is_visible(c.oid) ORDER BY 1,2`
	_, rows := runSimpleQueryRows(t, h, list)
	if len(rows) != 1 || rows[0][1] != "abc_1" {
		t.Fatalf("filter awalan: %v", rows)
	}
	_, rows = runSimpleQueryRows(t, h, strings.Replace(list, "abc_.*", "absen", 1))
	if len(rows) != 0 {
		t.Fatalf("tabel tidak ada: %v", rows)
	}
	for _, query := range []string{
		strings.Replace(list, "abc_.*", "[ab]", 1),
		`SELECT 'from pg_catalog.pg_database d'`,
		`INSERT INTO items VALUES (1, 'from pg_catalog.pg_proc p')`,
		`SELECT * FROM pg_catalog.pg_database d; SELECT 1`,
	} {
		if got := rewritePSQLQuery(query); got != query {
			t.Fatalf("kueri di luar subset diubah menjadi %s", got)
		}
	}
}

func TestQuery_psqlKatalogKosong_metadata(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()
	for query, count := range map[string]int{
		`SELECT table_schema, table_name FROM information_schema.views`:                 2,
		`SELECT routine_name, routine_type FROM information_schema.routines`:            2,
		`SELECT trigger_name, event_object_table FROM information_schema.triggers`:      2,
		`SELECT e.extname, e.extversion, e.extnamespace FROM pg_catalog.pg_extension e`: 4,
		`SELECT c.relacl, attacl FROM pg_catalog.pg_class c WHERE c.relkind IN ('r') AND c.relname OPERATOR(pg_catalog.~) '^(absen)$' COLLATE pg_catalog.default AND pg_catalog.pg_table_is_visible(c.oid)`: 6,
		`SELECT c.cfgname FROM pg_catalog.pg_ts_config c WHERE pg_catalog.pg_ts_config_is_visible(c.oid)`:                                                                                                   3,
	} {
		fields, rows := runSimpleQueryRows(t, h, query)
		if len(fields) != count || len(rows) != 0 {
			t.Fatalf("%s: %d kolom, %d baris", query, len(fields), len(rows))
		}
	}
}

func TestQuery_psqlMetaDescriptions(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	simpleExecute(t, h, "CREATE TABLE psql_meta (id INT PRIMARY KEY)", "CREATE TABLE", 'I')

	attributeQuery := `SELECT a.attname,
  pg_catalog.format_type(a.atttypid, a.atttypmod),
  a.attnotnull, a.attidentity, a.attgenerated, a.attstorage,
  a.attcompression, a.attstattarget, pg_catalog.col_description(a.attrelid, a.attnum)
FROM pg_catalog.pg_attribute a
WHERE a.attrelid = 'psql_meta' AND a.attnum > 0 AND NOT a.attisdropped
ORDER BY a.attnum`
	h.send(qSimple(t, attributeQuery))
	fields := decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 11 {
		t.Fatalf("kolom pg_attribute \\d+ = %d, mau 11", len(fields))
	}
	h.expect(MsgDataRow)
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')

	databaseQuery := `SELECT d.datname, pg_catalog.pg_get_userbyid(d.datdba),
  pg_catalog.pg_encoding_to_char(d.encoding), d.datcollate, d.datctype,
  d.daticulocale, CASE d.datlocprovider WHEN 'c' THEN 'libc' END, d.datacl
FROM pg_catalog.pg_database d ORDER BY 1`
	h.send(qSimple(t, databaseQuery))
	fields = decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	if len(fields) != 8 {
		t.Fatalf("kolom pg_database \\l = %d, mau 8", len(fields))
	}
	h.expect(MsgDataRow)
	expectCommand(t, h, "SELECT 1")
	assertReady(t, h.readMsg(), 'I')
}

func runSimpleQueryRows(t *testing.T, h *queryHarness, query string) ([]pgField, [][]string) {
	t.Helper()
	h.send(qSimple(t, query))
	fields := decodeRowDescription(t, h.expect(MsgRowDescription).Payload)
	var rows [][]string
	for {
		msg := h.readMsg()
		switch msg.Type {
		case MsgDataRow:
			rows = append(rows, rowTexts(t, decodeDataRowPayload(t, msg.Payload)))
		case MsgCommandComplete:
			assertReady(t, h.readMsg(), 'I')
			return fields, rows
		default:
			t.Fatalf("pesan tak terduga %q untuk query meta: %x", msg.Type, msg.Payload)
		}
	}
}

func TestQuery_psqlMetaCatalogLuas(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	simpleExecute(t, h, "CREATE TABLE psql_meta_idx (id INT PRIMARY KEY, kode TEXT UNIQUE, nama TEXT)", "CREATE TABLE", 'I')
	simpleExecute(t, h, "CREATE INDEX idx_psql_meta_nama ON psql_meta_idx (nama)", "CREATE INDEX", 'I')

	fields, rows := runSimpleQueryRows(t, h, `SELECT n.nspname as "Schema",
  c.relname as "Name",
  CASE c.relkind WHEN 'r' THEN 'table' WHEN 'v' THEN 'view' WHEN 'm' THEN 'materialized view' WHEN 'i' THEN 'index' WHEN 'S' THEN 'sequence' WHEN 't' THEN 'TOAST table' WHEN 'f' THEN 'foreign table' WHEN 'p' THEN 'partitioned table' WHEN 'I' THEN 'partitioned index' END as "Type",
  pg_catalog.pg_get_userbyid(c.relowner) as "Owner"
FROM pg_catalog.pg_class c
     LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
     LEFT JOIN pg_catalog.pg_am am ON am.oid = c.relam
WHERE c.relkind IN ('r','p','v','m','S','f','')
      AND n.nspname <> 'pg_catalog'
      AND n.nspname !~ '^pg_toast'
      AND n.nspname <> 'information_schema'
  AND pg_catalog.pg_table_is_visible(c.oid)
ORDER BY 1,2;`)
	if len(fields) != 4 || len(rows) == 0 {
		t.Fatalf("daftar relasi psql = %d kolom, %d baris", len(fields), len(rows))
	}
	foundTable := false
	for _, row := range rows {
		if len(row) == 4 && row[1] == "psql_meta_idx" && row[2] == "table" {
			foundTable = true
		}
	}
	if !foundTable {
		t.Fatalf("tabel psql_meta_idx tidak muncul di daftar relasi: %v", rows)
	}

	fields, rows = runSimpleQueryRows(t, h, `SELECT n.nspname as "Schema",
  c.relname as "Name",
  CASE c.relkind WHEN 'r' THEN 'table' WHEN 'i' THEN 'index' END as "Type",
  pg_catalog.pg_get_userbyid(c.relowner) as "Owner",
  c2.relname as "Table"
FROM pg_catalog.pg_class c
     LEFT JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
     LEFT JOIN pg_catalog.pg_am am ON am.oid = c.relam
     LEFT JOIN pg_catalog.pg_index i ON i.indexrelid = c.oid
     LEFT JOIN pg_catalog.pg_class c2 ON i.indrelid = c2.oid
WHERE c.relkind IN ('i','I','')
      AND n.nspname <> 'pg_catalog'
      AND n.nspname !~ '^pg_toast'
      AND n.nspname <> 'information_schema'
  AND pg_catalog.pg_table_is_visible(c.oid)
ORDER BY 1,2;`)
	if len(fields) != 5 {
		t.Fatalf("kolom daftar indeks psql = %d, mau 5", len(fields))
	}
	indexNames := make(map[string]bool)
	for _, row := range rows {
		if row[2] != "index" {
			t.Fatalf("baris daftar indeks = %v", row)
		}
		if row[4] == "psql_meta_idx" {
			indexNames[row[1]] = true
		}
	}
	for _, want := range []string{"psql_meta_idx_pkey", "psql_meta_idx_kode_key", "idx_psql_meta_nama"} {
		if !indexNames[want] {
			t.Fatalf("indeks %q tidak muncul di daftar: %v", want, rows)
		}
	}

	fields, rows = runSimpleQueryRows(t, h, `SELECT c2.relname, i.indisprimary, i.indisunique, i.indisclustered, i.indisvalid, pg_catalog.pg_get_indexdef(i.indexrelid, 0, true),
  pg_catalog.pg_get_constraintdef(con.oid, true), contype, condeferrable, condeferred, i.indisreplident, c2.reltablespace
FROM pg_catalog.pg_class c, pg_catalog.pg_class c2, pg_catalog.pg_index i
  LEFT JOIN pg_catalog.pg_constraint con ON (conrelid = i.indrelid AND conindid = i.indexrelid AND contype IN ('p','u','x'))
WHERE c.oid = 'psql_meta_idx' AND c.oid = i.indrelid AND i.indexrelid = c2.oid
ORDER BY i.indisprimary DESC, c2.relname;`)
	if len(fields) != 12 || len(rows) != 3 {
		t.Fatalf("detail indeks psql = %d kolom, %d baris (%v)", len(fields), len(rows), rows)
	}
	byName := make(map[string][]string, len(rows))
	for _, row := range rows {
		byName[row[0]] = row
	}
	if row := byName["psql_meta_idx_pkey"]; row == nil || row[1] != "t" || row[7] != "p" {
		t.Fatalf("baris primary key = %v", row)
	}
	if row := byName["psql_meta_idx_kode_key"]; row == nil || row[7] != "u" {
		t.Fatalf("baris unique constraint = %v", row)
	}
	if row := byName["idx_psql_meta_nama"]; row == nil || row[7] != "NULL" {
		t.Fatalf("baris indeks sekunder = %v", row)
	}

	fields, rows = runSimpleQueryRows(t, h, `SELECT n.nspname AS "Name",
  pg_catalog.pg_get_userbyid(n.nspowner) AS "Owner"
FROM pg_catalog.pg_namespace n
WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'
ORDER BY 1;`)
	if len(fields) != 2 || len(rows) == 0 || rows[0][0] != "public" {
		t.Fatalf("daftar schema psql = %v", rows)
	}

	fields, rows = runSimpleQueryRows(t, h, `SELECT r.rolname, r.rolsuper, r.rolinherit,
  r.rolcreaterole, r.rolcreatedb, r.rolcanlogin,
  r.rolconnlimit, r.rolvaliduntil,
  ARRAY(SELECT b.rolname
        FROM pg_catalog.pg_auth_members m
        JOIN pg_catalog.pg_roles b ON (m.roleid = b.oid)
        WHERE m.member = r.oid) as memberof
, r.rolreplication
, r.rolbypassrls
FROM pg_catalog.pg_roles r
WHERE r.rolname !~ '^pg_'
ORDER BY 1;`)
	if len(fields) != 11 || len(rows) != 1 || rows[0][0] == "" {
		t.Fatalf("daftar role psql = %d kolom, %v", len(fields), rows)
	}

	fields, rows = runSimpleQueryRows(t, h, `SELECT spcname AS "Name",
  pg_catalog.pg_get_userbyid(spcowner) AS "Owner",
  pg_catalog.pg_tablespace_location(oid) AS "Location"
FROM pg_catalog.pg_tablespace
ORDER BY 1;`)
	if len(fields) != 3 || len(rows) != 1 || rows[0][0] != "pg_default" {
		t.Fatalf("daftar tablespace psql = %v", rows)
	}

	fields, rows = runSimpleQueryRows(t, h, `SELECT schemaname, tablename, indexname, indexdef FROM pg_catalog.pg_indexes WHERE tablename = 'psql_meta_idx' ORDER BY indexname`)
	if len(fields) != 4 || len(rows) != 3 {
		t.Fatalf("pg_indexes = %d kolom, %v", len(fields), rows)
	}
	for _, row := range rows {
		if !strings.Contains(row[3], "psql_meta_idx") {
			t.Fatalf("indexdef pg_indexes tidak memuat tabel: %v", row)
		}
	}
}

func TestQuery_psqlMetaConstraints(t *testing.T) {
	session, cleanup := newPGTestSession(t)
	defer cleanup()
	h, _ := startQueryHarness(t, session)
	defer h.stop()

	simpleExecute(t, h, "CREATE TABLE psql_meta_parent (id INT PRIMARY KEY, kode TEXT CHECK (length(kode) > 0))", "CREATE TABLE", 'I')
	simpleExecute(t, h, "CREATE TABLE psql_meta_child (id INT PRIMARY KEY, parent_id INT, CONSTRAINT ck_child_id CHECK (id > 0), CONSTRAINT fk_child_parent FOREIGN KEY (parent_id) REFERENCES psql_meta_parent(id))", "CREATE TABLE", 'I')
	simpleExecute(t, h, "CREATE TABLE psql_meta_plain (id INT PRIMARY KEY)", "CREATE TABLE", 'I')
	simpleExecute(t, h, "CREATE TABLE psql_meta_unnamed (id INT PRIMARY KEY, parent_id INT REFERENCES psql_meta_parent(id), CHECK (id > 0))", "CREATE TABLE", 'I')

	// CHECK constraint: nama eksplisit dipertahankan, nama default disintesiskan
	// mengikuti pola PostgreSQL.
	fields, rows := runSimpleQueryRows(t, h, `SELECT r.conname, pg_catalog.pg_get_constraintdef(r.oid, true)
FROM pg_catalog.pg_constraint r
WHERE r.conrelid = 'psql_meta_child' AND r.contype = 'c'
ORDER BY 1;`)
	if len(fields) != 2 || len(rows) != 1 || rows[0][0] != "ck_child_id" || rows[0][1] != "CHECK ((id > 0))" {
		t.Fatalf("CHECK constraint eksplisit psql = %v", rows)
	}
	_, rows = runSimpleQueryRows(t, h, `SELECT r.conname, pg_catalog.pg_get_constraintdef(r.oid, true)
FROM pg_catalog.pg_constraint r
WHERE r.conrelid = 'psql_meta_parent' AND r.contype = 'c'
ORDER BY 1;`)
	if len(rows) != 1 || rows[0][0] != "psql_meta_parent_check" {
		t.Fatalf("CHECK constraint default psql = %v", rows)
	}
	_, rows = runSimpleQueryRows(t, h, `SELECT r.conname, pg_catalog.pg_get_constraintdef(r.oid, true)
FROM pg_catalog.pg_constraint r
WHERE r.conrelid = 'psql_meta_plain' AND r.contype = 'c'
ORDER BY 1;`)
	if len(rows) != 0 {
		t.Fatalf("tabel tanpa CHECK mengembalikan baris: %v", rows)
	}
	_, rows = runSimpleQueryRows(t, h, `SELECT r.conname, pg_catalog.pg_get_constraintdef(r.oid, true)
FROM pg_catalog.pg_constraint r
WHERE r.conrelid = 'psql_meta_unnamed' AND r.contype = 'c'
ORDER BY 1;`)
	if len(rows) != 1 || rows[0][0] != "psql_meta_unnamed_check" {
		t.Fatalf("CHECK default psql = %v", rows)
	}
	_, rows = runSimpleQueryRows(t, h, `SELECT true as sametable, conname,
  pg_catalog.pg_get_constraintdef(r.oid, true) as condef,
  conrelid::pg_catalog.regclass AS ontable
FROM pg_catalog.pg_constraint r
WHERE r.conrelid = 'psql_meta_unnamed' AND r.contype = 'f'
     AND conparentid = 0
ORDER BY conname`)
	if len(rows) != 1 || rows[0][1] != "psql_meta_unnamed_parent_id_fkey" {
		t.Fatalf("FOREIGN KEY default psql = %v", rows)
	}

	// FOREIGN KEY lokal dan referensi balik, sesuai bentuk query psql 15.
	fields, rows = runSimpleQueryRows(t, h, `SELECT true as sametable, conname,
  pg_catalog.pg_get_constraintdef(r.oid, true) as condef,
  conrelid::pg_catalog.regclass AS ontable
FROM pg_catalog.pg_constraint r
WHERE r.conrelid = 'psql_meta_child' AND r.contype = 'f'
     AND conparentid = 0
ORDER BY conname`)
	wantFKDef := "FOREIGN KEY (parent_id) REFERENCES public.psql_meta_parent(id)"
	if len(fields) != 4 || len(rows) != 1 || rows[0][0] != "t" || rows[0][1] != "fk_child_parent" || rows[0][2] != wantFKDef || rows[0][3] != "psql_meta_child" {
		t.Fatalf("FOREIGN KEY lokal psql = %v", rows)
	}
	fields, rows = runSimpleQueryRows(t, h, `SELECT conname, conrelid::pg_catalog.regclass AS ontable,
       pg_catalog.pg_get_constraintdef(oid, true) AS condef
  FROM pg_catalog.pg_constraint c
 WHERE confrelid IN (SELECT pg_catalog.pg_partition_ancestors('psql_meta_parent')
                     UNION ALL VALUES ('psql_meta_parent'::pg_catalog.regclass))
       AND contype = 'f' AND conparentid = 0
ORDER BY conname;`)
	if len(fields) != 3 || len(rows) != 2 || rows[0][0] != "fk_child_parent" || rows[0][1] != "psql_meta_child" || rows[0][2] != wantFKDef {
		t.Fatalf("referensi balik FOREIGN KEY psql = %v", rows)
	}
	if rows[1][0] != "psql_meta_unnamed_parent_id_fkey" || rows[1][1] != "psql_meta_unnamed" {
		t.Fatalf("referensi balik FOREIGN KEY default = %v", rows[1])
	}

	fields, rows = runSimpleQueryRows(t, h, `SELECT t.tgname, pg_catalog.pg_get_triggerdef(t.oid, true), t.tgenabled, t.tgisinternal,
  CASE WHEN t.tgparentid != 0 THEN NULL END AS parent
FROM pg_catalog.pg_trigger t
WHERE t.tgrelid = 'psql_meta_child' AND (NOT t.tgisinternal OR (t.tgisinternal AND t.tgenabled = 'D'))
ORDER BY 1;`)
	if len(fields) != 5 || len(rows) != 0 {
		t.Fatalf("query trigger psql seharusnya kosong: %v", rows)
	}

	fields, rows = runSimpleQueryRows(t, h, `SELECT schemaname, tablename, conname, contype, condef, onschema, ontable FROM pg_catalog.icoria_constraint_detail WHERE tablename = 'psql_meta_child' ORDER BY contype, conname`)
	if len(fields) != 7 || len(rows) != 2 {
		t.Fatalf("katalog constraint detail = %d kolom, %v", len(fields), rows)
	}
	if rows[0][3] != "c" || rows[0][5] != "NULL" || rows[1][3] != "f" || rows[1][5] != "public" || rows[1][6] != "psql_meta_parent" {
		t.Fatalf("baris katalog constraint detail = %v", rows)
	}
}
