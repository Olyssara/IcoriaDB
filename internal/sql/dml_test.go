package sql

import (
	"context"
	"errors"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/kv"
)

const dmlTestDDL = `
CREATE TABLE dept (id INT PRIMARY KEY, nama TEXT NOT NULL UNIQUE);
CREATE TABLE emp (
	id INT PRIMARY KEY,
	nama TEXT NOT NULL,
	dept_id INT REFERENCES dept(id),
	mentor_id INT REFERENCES emp(id),
	gaji NUMERIC(10,2) CHECK (gaji >= 0),
	kode TEXT UNIQUE
);
CREATE TABLE item (
	id INT PRIMARY KEY,
	nama TEXT DEFAULT 'anon' NOT NULL,
	qty INT DEFAULT 5 CHECK (qty > 0),
	kode TEXT UNIQUE
);
CREATE TABLE swap (id INT PRIMARY KEY, v TEXT, nomor INT UNIQUE);
CREATE TABLE logs (pesan TEXT DEFAULT 'kosong', nomor INT CHECK (nomor >= 0));
CREATE TABLE combo (a INT, b INT, UNIQUE (a,b));
CREATE TABLE refcombo (
	id INT PRIMARY KEY,
	a INT,
	b INT,
	FOREIGN KEY (a,b) REFERENCES combo(a,b)
);
CREATE TABLE defaults (id INT PRIMARY KEY, teks TEXT DEFAULT upper('x'), n INT DEFAULT 1 + 2);
CREATE TABLE indexed (id INT PRIMARY KEY, nama TEXT, umur INT);
CREATE TABLE kode_induk (id INT PRIMARY KEY, kode TEXT UNIQUE);
CREATE TABLE kode_anak (id INT PRIMARY KEY, kode TEXT REFERENCES kode_induk(kode));
CREATE TABLE fault_t (id INT PRIMARY KEY, nama TEXT UNIQUE, n INT CHECK (n > 0));
CREATE TABLE corrupt_chk (id INT PRIMARY KEY, n INT);
CREATE TABLE corrupt_def (id INT PRIMARY KEY, n INT DEFAULT 1);
`

func newDMLTestSession(t *testing.T) (*Session, *kv.DB) {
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
	ddl, err := Parse(dmlTestDDL, Postgres)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err := c.ApplyDDL(context.Background(), ddl...); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	return s, db
}

func mustExecSQL(t *testing.T, s *Session, src string) *Result {
	t.Helper()
	res, err := s.ExecuteSQL(context.Background(), src, Postgres)
	if err != nil {
		t.Fatalf("SQL %q error: %v", src, err)
	}
	return res
}

func assertSQLCode(t *testing.T, s *Session, src, code string) {
	t.Helper()
	_, err := s.ExecuteSQL(context.Background(), src, Postgres)
	if err == nil || !errs.Is(err, code) {
		t.Errorf("SQL %q error = %v, mau %s", src, err, code)
	}
}

func assertAffected(t *testing.T, res *Result, want int64) {
	t.Helper()
	if res.RowsAffected != want {
		t.Fatalf("RowsAffected = %d, mau %d", res.RowsAffected, want)
	}
}

func TestDML_insertDefaultReturning(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	res := mustExecSQL(t, s, `INSERT INTO dept (id, nama) VALUES (1, 'IT'), (2, 'HR') RETURNING id, nama`)
	assertAffected(t, res, 2)
	if len(res.Columns) != 2 || res.Columns[0] != "id" || res.Columns[1] != "nama" {
		t.Fatalf("kolom RETURNING = %v", res.Columns)
	}
	assertQueryRows(t, s, `SELECT id, nama FROM dept ORDER BY id`, []string{"id", "nama"},
		[][]string{{"1", "IT"}, {"2", "HR"}})

	assertQueryRows(t, s,
		`INSERT INTO item (id) VALUES (1) RETURNING *`,
		[]string{"id", "nama", "qty", "kode"},
		[][]string{{"1", "anon", "5", "NULL"}})
	assertQueryRows(t, s,
		`INSERT INTO item (id, nama) VALUES (2, 'dua') RETURNING id, nama, qty`,
		[]string{"id", "nama", "qty"},
		[][]string{{"2", "dua", "5"}})
	assertQueryRows(t, s,
		`INSERT INTO item (id, qty) VALUES (3, DEFAULT) RETURNING id, nama, qty`,
		[]string{"id", "nama", "qty"},
		[][]string{{"3", "anon", "5"}})
	assertQueryRows(t, s,
		`INSERT INTO item VALUES (4, DEFAULT, 7, 'k4') RETURNING id, nama, qty, kode`,
		[]string{"id", "nama", "qty", "kode"},
		[][]string{{"4", "anon", "7", "k4"}})
	assertQueryRows(t, s,
		`INSERT INTO defaults (id) VALUES (1) RETURNING teks, n`,
		[]string{"teks", "n"},
		[][]string{{"X", "3"}})
	res = mustExecSQL(t, s, `INSERT INTO item (id, kode) VALUES (5, NULL), (6, NULL)`)
	assertAffected(t, res, 2)
	assertQueryRows(t, s, `SELECT count(*) FROM item WHERE kode IS NULL`, []string{"count"}, [][]string{{"5"}})
	assertQueryRows(t, s,
		`INSERT INTO logs (nomor) VALUES (1) RETURNING pesan, nomor`,
		[]string{"pesan", "nomor"},
		[][]string{{"kosong", "1"}})

	// Validasi bentuk INSERT.
	assertSQLCode(t, s, `INSERT INTO item (id, nama) VALUES (9)`, "IC3001")
	assertSQLCode(t, s, `INSERT INTO item (id, tidak_ada) VALUES (9, 1)`, "IC3003")
	assertSQLCode(t, s, `INSERT INTO item (id, id) VALUES (9, 10)`, "IC3003")
	if _, err := s.Execute(context.Background(), &InsertStmt{Table: QualifiedName{"item"}}); !errs.Is(err, "IC3001") {
		t.Fatalf("INSERT tanpa baris error = %v", err)
	}
	if _, err := s.Execute(context.Background(), &InsertStmt{Table: QualifiedName{"tidak_ada"}, Rows: [][]Expr{{&Literal{Kind: LiteralNumber, Value: "1"}}}}); !errs.Is(err, "IC3002") {
		t.Fatalf("INSERT tabel hilang error = %v", err)
	}
	assertSQLCode(t, s, `INSERT INTO item (id) VALUES (count(*))`, "IC3001")
}

func TestDML_constraintPKUniqueNotNullCheckCast(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	mustExecSQL(t, s, `INSERT INTO dept (id, nama) VALUES (1, 'IT')`)
	assertSQLCode(t, s, `INSERT INTO dept (id, nama) VALUES (1, 'Lain')`, "IC3005")
	assertSQLCode(t, s, `INSERT INTO dept (id, nama) VALUES (2, 'IT')`, "IC3005")
	assertSQLCode(t, s, `INSERT INTO dept (id) VALUES (2)`, "IC3007")
	assertSQLCode(t, s, `INSERT INTO dept (id, nama) VALUES (2, NULL)`, "IC3007")

	// Batch multi-baris atomik: baris pertama tidak boleh tersimpan bila baris kedua gagal.
	assertSQLCode(t, s, `INSERT INTO dept VALUES (3, 'Sales'), (1, 'Dup')`, "IC3005")
	assertQueryRows(t, s, `SELECT count(*) FROM dept WHERE id = 3`, []string{"count"}, [][]string{{"0"}})
	assertSQLCode(t, s, `INSERT INTO item (id, qty) VALUES (7, 5), (8, 0)`, "IC3008")
	assertQueryRows(t, s, `SELECT count(*) FROM item WHERE id = 7`, []string{"count"}, [][]string{{"0"}})

	// CHECK dan tipe kolom.
	assertSQLCode(t, s, `INSERT INTO item (id, qty) VALUES (20, -1)`, "IC3008")
	assertSQLCode(t, s, `INSERT INTO item (id, qty) VALUES (22, 0)`, "IC3008")
	mustExecSQL(t, s, `INSERT INTO item (id, qty) VALUES (21, NULL)`)
	assertQueryRows(t, s, `SELECT qty FROM item WHERE id = 21`, []string{"qty"}, [][]string{{"NULL"}})
	assertQueryRows(t, s, `INSERT INTO item (id, qty) VALUES (30, '7') RETURNING qty`,
		[]string{"qty"}, [][]string{{"7"}})
	assertSQLCode(t, s, `INSERT INTO item (id) VALUES ('abc')`, "IC3010")
	assertSQLCode(t, s, `INSERT INTO item (id, nama) VALUES (31, NULL)`, "IC3007")
	assertSQLCode(t, s, `INSERT INTO emp (id, nama, gaji) VALUES (1, 'A', 1234567890.123)`, "IC3011")
	assertQueryRows(t, s, `INSERT INTO emp (id, nama, gaji) VALUES (1, 'A', '12.345') RETURNING gaji`,
		[]string{"gaji"}, [][]string{{"12.35"}})
	assertSQLCode(t, s, `INSERT INTO emp (id, nama) VALUES (2, 'B') RETURNING 1 / 0`, "IC3009")
	assertQueryRows(t, s, `SELECT count(*) FROM emp WHERE id = 2`, []string{"count"}, [][]string{{"0"}})

	// UNIQUE komposit: duplikat ditolak, NULL membuat baris tidak bentrok.
	mustExecSQL(t, s, `INSERT INTO combo (a, b) VALUES (1, 2)`)
	assertSQLCode(t, s, `INSERT INTO combo (a, b) VALUES (1, 2)`, "IC3005")
	mustExecSQL(t, s, `INSERT INTO combo (a, b) VALUES (1, NULL), (1, NULL)`)
	assertQueryRows(t, s, `SELECT count(*) FROM combo`, []string{"count"}, [][]string{{"3"}})
}

func TestDML_foreignKey(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	mustExecSQL(t, s, `INSERT INTO dept (id, nama) VALUES (1, 'IT'), (2, 'HR')`)
	assertSQLCode(t, s, `INSERT INTO emp (id, nama, dept_id) VALUES (1, 'A', 99)`, "IC3006")
	assertQueryRows(t, s, `SELECT count(*) FROM emp`, []string{"count"}, [][]string{{"0"}})
	mustExecSQL(t, s, `INSERT INTO emp (id, nama, dept_id, kode) VALUES (1, 'A', 1, 'a')`)
	mustExecSQL(t, s, `INSERT INTO emp (id, nama, dept_id) VALUES (2, 'B', NULL)`)

	// Self-reference: baris dapat merujuk baris lain di INSERT yang sama.
	assertSQLCode(t, s, `INSERT INTO emp (id, nama, mentor_id) VALUES (3, 'C', 99)`, "IC3006")
	mustExecSQL(t, s, `INSERT INTO emp (id, nama, mentor_id) VALUES (3, 'C', NULL), (4, 'D', 3)`)
	assertQueryRows(t, s, `SELECT count(*) FROM emp`, []string{"count"}, [][]string{{"4"}})

	// UPDATE anak dan induk.
	mustExecSQL(t, s, `UPDATE emp SET dept_id = 2 WHERE id = 1`)
	assertSQLCode(t, s, `UPDATE emp SET dept_id = 99 WHERE id = 1`, "IC3006")
	assertQueryRows(t, s, `SELECT dept_id FROM emp WHERE id = 1`, []string{"dept_id"}, [][]string{{"2"}})
	assertSQLCode(t, s, `UPDATE dept SET id = 20 WHERE id = 2`, "IC3006")
	assertQueryRows(t, s, `SELECT id FROM dept ORDER BY id`, []string{"id"}, [][]string{{"1"}, {"2"}})
	assertSQLCode(t, s, `DELETE FROM dept WHERE id = 2`, "IC3006")
	assertQueryRows(t, s, `SELECT count(*) FROM dept`, []string{"count"}, [][]string{{"2"}})
	mustExecSQL(t, s, `DELETE FROM emp WHERE id = 1`)
	mustExecSQL(t, s, `DELETE FROM dept WHERE id = 2`)
	assertQueryRows(t, s, `SELECT id FROM dept ORDER BY id`, []string{"id"}, [][]string{{"1"}})

	// Delete induk yang dirujuk anak (self FK).
	assertSQLCode(t, s, `DELETE FROM emp WHERE id = 3`, "IC3006")
	mustExecSQL(t, s, `DELETE FROM emp WHERE id = 4`)
	mustExecSQL(t, s, `DELETE FROM emp WHERE id = 3`)

	// FK komposit.
	mustExecSQL(t, s, `INSERT INTO combo (a, b) VALUES (1, 2), (1, NULL)`)
	mustExecSQL(t, s, `INSERT INTO refcombo (id, a, b) VALUES (1, 1, 2)`)
	assertSQLCode(t, s, `INSERT INTO refcombo (id, a, b) VALUES (2, 1, 3)`, "IC3006")
	mustExecSQL(t, s, `INSERT INTO refcombo (id, a, b) VALUES (3, 1, NULL)`)
	assertSQLCode(t, s, `DELETE FROM combo WHERE a = 1 AND b = 2`, "IC3006")
	mustExecSQL(t, s, `DELETE FROM refcombo WHERE id = 1`)
	mustExecSQL(t, s, `DELETE FROM combo WHERE a = 1 AND b = 2`)
}

func TestDML_updateAliasDefaultSwapDanReturning(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	mustExecSQL(t, s, `INSERT INTO item (id, nama, qty, kode) VALUES
		(1, 'Ani', 10, 'k1'), (2, 'Budi', 20, 'k2'), (3, 'Citra', 30, NULL)`)

	res := mustExecSQL(t, s,
		`UPDATE item SET qty = qty + 5, nama = upper(nama) WHERE id = 1 RETURNING id, nama, qty`)
	assertAffected(t, res, 1)
	assertQueryRows(t, s, `SELECT id, nama, qty FROM item WHERE id = 1`, []string{"id", "nama", "qty"},
		[][]string{{"1", "ANI", "15"}})

	res = mustExecSQL(t, s, `UPDATE item SET qty = 1 WHERE id = 99 RETURNING id, nama`)
	assertAffected(t, res, 0)
	if len(res.Columns) != 2 || len(res.Rows) != 0 {
		t.Fatalf("RETURNING tanpa baris = cols %v rows %v", res.Columns, res.Rows)
	}

	assertQueryRows(t, s, `UPDATE item SET qty = DEFAULT WHERE id = 2 RETURNING qty`,
		[]string{"qty"}, [][]string{{"5"}})
	assertQueryRows(t, s, `UPDATE item AS i SET qty = 99 WHERE i.id = 3 RETURNING i.id, i.qty`,
		[]string{"id", "qty"}, [][]string{{"3", "99"}})

	// Update primary key: kunci lama hilang, kunci baru muncul.
	assertQueryRows(t, s, `UPDATE item SET id = 20 WHERE id = 3 RETURNING id`,
		[]string{"id"}, [][]string{{"20"}})
	assertQueryRows(t, s, `SELECT count(*) FROM item WHERE id = 3`, []string{"count"}, [][]string{{"0"}})
	assertQueryRows(t, s, `SELECT nama FROM item WHERE id = 20`, []string{"nama"}, [][]string{{"Citra"}})
	assertSQLCode(t, s, `UPDATE item SET id = 1 WHERE id = 2`, "IC3005")
	assertQueryRows(t, s, `SELECT id FROM item ORDER BY id`, []string{"id"},
		[][]string{{"1"}, {"2"}, {"20"}})

	// Swap PK dan UNIQUE dalam satu UPDATE (kunci put/delete bertumpang tindih).
	mustExecSQL(t, s, `INSERT INTO swap (id, v, nomor) VALUES (1, 'a', 1), (2, 'b', 2)`)
	assertQueryRows(t, s,
		`UPDATE swap SET id = 3 - id, nomor = 3 - nomor RETURNING id, v, nomor`,
		[]string{"id", "v", "nomor"},
		[][]string{{"2", "a", "2"}, {"1", "b", "1"}})
	assertQueryRows(t, s, `SELECT id, v, nomor FROM swap ORDER BY id`,
		[]string{"id", "v", "nomor"},
		[][]string{{"1", "b", "1"}, {"2", "a", "2"}})
	assertSQLCode(t, s, `UPDATE swap SET nomor = 7`, "IC3005")
	assertQueryRows(t, s, `SELECT nomor FROM swap ORDER BY nomor`, []string{"nomor"},
		[][]string{{"1"}, {"2"}})

	// Penegakan CHECK/NOT NULL saat UPDATE bersifat atomik.
	assertSQLCode(t, s, `UPDATE item SET qty = -1 WHERE id = 1`, "IC3008")
	assertQueryRows(t, s, `SELECT qty FROM item WHERE id = 1`, []string{"qty"}, [][]string{{"15"}})
	assertSQLCode(t, s, `UPDATE item SET nama = NULL WHERE id = 1`, "IC3007")
	assertSQLCode(t, s, `UPDATE item SET qty = qty + 100 WHERE id = 1 RETURNING 1 / 0`, "IC3009")
	assertQueryRows(t, s, `SELECT qty FROM item WHERE id = 1`, []string{"qty"}, [][]string{{"15"}})

	// Validasi UPDATE.
	assertSQLCode(t, s, `UPDATE item SET tidak_ada = 1`, "IC3003")
	assertSQLCode(t, s, `UPDATE item SET other.qty = 1`, "IC3003")
	assertSQLCode(t, s, `UPDATE item SET qty = 1, qty = 2`, "IC3001")
	assertSQLCode(t, s, `UPDATE item SET qty = count(*)`, "IC3001")
	assertSQLCode(t, s, `UPDATE item SET qty = 1 WHERE count(*) > 0`, "IC3001")
	if _, err := s.Execute(context.Background(), &UpdateStmt{Table: QualifiedName{"item"}}); !errs.Is(err, "IC3001") {
		t.Fatalf("UPDATE tanpa SET error = %v", err)
	}
	if _, err := s.Execute(context.Background(), &UpdateStmt{Table: QualifiedName{"tidak_ada"}}); !errs.Is(err, "IC3002") {
		t.Fatalf("UPDATE tabel hilang error = %v", err)
	}

	// Tabel tanpa PK (hidden rowid): update tidak mengubah identitas baris.
	mustExecSQL(t, s, `INSERT INTO logs (nomor) VALUES (1), (2)`)
	assertQueryRows(t, s, `UPDATE logs SET nomor = 5 RETURNING pesan, nomor`,
		[]string{"pesan", "nomor"}, [][]string{{"kosong", "5"}, {"kosong", "5"}})
	assertQueryRows(t, s, `SELECT count(*) FROM logs WHERE nomor = 5`, []string{"count"}, [][]string{{"2"}})
	res = mustExecSQL(t, s, `DELETE FROM logs WHERE nomor = 5`)
	assertAffected(t, res, 2)
	assertQueryRows(t, s, `SELECT count(*) FROM logs`, []string{"count"}, [][]string{{"0"}})
}

func TestDML_deleteReturningDanFKRestrict(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	mustExecSQL(t, s, `INSERT INTO item (id, nama, qty) VALUES (1, 'a', 1), (2, 'b', 2), (3, 'c', 3)`)
	res := mustExecSQL(t, s, `DELETE FROM item WHERE id = 2 RETURNING id, nama`)
	assertAffected(t, res, 1)
	if len(res.Columns) != 2 || len(res.Rows) != 1 || res.Rows[0][1].Text != "b" {
		t.Fatalf("RETURNING DELETE = cols %v rows %+v", res.Columns, res.Rows)
	}
	assertQueryRows(t, s, `SELECT id FROM item ORDER BY id`, []string{"id"}, [][]string{{"1"}, {"3"}})
	res = mustExecSQL(t, s, `DELETE FROM item AS i WHERE i.id = 3 RETURNING i.id, i.nama`)
	assertAffected(t, res, 1)
	if len(res.Columns) != 2 || len(res.Rows) != 1 || res.Rows[0][0].Int != 3 || res.Rows[0][1].Text != "c" {
		t.Fatalf("RETURNING DELETE alias = cols %v rows %+v", res.Columns, res.Rows)
	}

	res = mustExecSQL(t, s, `DELETE FROM item WHERE id = 99 RETURNING id`)
	assertAffected(t, res, 0)
	if len(res.Columns) != 1 || len(res.Rows) != 0 {
		t.Fatalf("RETURNING DELETE kosong = cols %v rows %v", res.Columns, res.Rows)
	}
	assertSQLCode(t, s, `DELETE FROM item WHERE count(*) > 0`, "IC3001")

	mustExecSQL(t, s, `INSERT INTO dept (id, nama) VALUES (1, 'IT')`)
	mustExecSQL(t, s, `INSERT INTO emp (id, nama, dept_id) VALUES (1, 'A', 1)`)
	assertSQLCode(t, s, `DELETE FROM dept WHERE id = 1`, "IC3006")
	assertQueryRows(t, s, `SELECT count(*) FROM dept`, []string{"count"}, [][]string{{"1"}})
	assertQueryRows(t, s, `SELECT count(*) FROM emp`, []string{"count"}, [][]string{{"1"}})
	mustExecSQL(t, s, `DELETE FROM emp`)
	mustExecSQL(t, s, `DELETE FROM dept`)
	assertQueryRows(t, s, `SELECT count(*) FROM dept`, []string{"count"}, [][]string{{"0"}})
	res = mustExecSQL(t, s, `DELETE FROM item`)
	assertAffected(t, res, 1)
	assertQueryRows(t, s, `SELECT count(*) FROM item`, []string{"count"}, [][]string{{"0"}})
	if _, err := s.Execute(context.Background(), &DeleteStmt{Table: QualifiedName{"tidak_ada"}}); !errs.Is(err, "IC3002") {
		t.Fatalf("DELETE tabel hilang error = %v", err)
	}
}

func TestDML_persistensiReopen(t *testing.T) {
	fs := vfs.NewMem()
	open := func() (*Session, *kv.DB) {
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
		return s, db
	}
	s, db := open()
	ddl, err := Parse(`CREATE TABLE t (id INT PRIMARY KEY, v TEXT NOT NULL, n INT CHECK (n >= 0))`, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Catalog().ApplyDDL(context.Background(), ddl...); err != nil {
		t.Fatal(err)
	}
	mustExecSQL(t, s, `INSERT INTO t (id, v, n) VALUES (1, 'a', 1), (2, 'b', 2)`)
	mustExecSQL(t, s, `UPDATE t SET v = 'B', n = 20 WHERE id = 2`)
	mustExecSQL(t, s, `DELETE FROM t WHERE id = 1`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, db = open()
	defer func() { _ = db.Close() }()
	assertQueryRows(t, s, `SELECT id, v, n FROM t`, []string{"id", "v", "n"}, [][]string{{"2", "B", "20"}})
	mustExecSQL(t, s, `INSERT INTO t (id, v, n) VALUES (3, 'c', 3)`)
	assertQueryRows(t, s, `SELECT count(*) FROM t`, []string{"count"}, [][]string{{"2"}})
}

func TestDML_pemeliharaanIndeksKatalog(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	table, ok := s.Catalog().LookupTable(QualifiedName{"indexed"})
	if !ok {
		t.Fatal("tabel indexed tidak ada")
	}
	c := s.Catalog()
	c.mu.Lock()
	st := c.state.clone()
	idxUmur := Index{ID: st.nextIndexID, Name: "idx_umur", Columns: []string{"umur"}}
	idxNama := Index{ID: st.nextIndexID + 1, Name: "uq_nama", Columns: []string{"nama"}, Unique: true}
	st.nextIndexID += 2
	st.version++
	for i := range st.tables {
		if st.tables[i].ID == table.ID {
			st.tables[i].Indexes = []Index{idxUmur, idxNama}
		}
	}
	raw, err := encodeCatalog(st)
	if err != nil {
		c.mu.Unlock()
		t.Fatal(err)
	}
	if err := s.store.Apply(ctx, []KeyValue{{Key: CatalogKey(), Value: raw}}, nil); err != nil {
		c.mu.Unlock()
		t.Fatal(err)
	}
	c.state = st
	c.mu.Unlock()

	table, _ = s.Catalog().LookupTable(QualifiedName{"indexed"})
	entry := func(idx Index, row []Value, loc RowLocator) []byte {
		key, err := IndexEntryKey(table, idx, row, loc)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	has := func(key []byte) bool {
		_, found, err := s.store.Get(key)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}

	mustExecSQL(t, s, `INSERT INTO indexed (id, nama, umur) VALUES (1, 'a', 30)`)
	row := []Value{NewIntValue(1), NewTextValue("a"), NewIntValue(30)}
	loc, _ := MakePrimaryKeyLocator(table, row)
	kUmur := entry(idxUmur, row, loc)
	kNama := entry(idxNama, row, loc)
	if !has(kUmur) || !has(kNama) {
		t.Fatal("entri indeks tidak ditulis saat INSERT")
	}
	assertSQLCode(t, s, `INSERT INTO indexed (id, nama, umur) VALUES (2, 'a', 40)`, "IC3005")

	// UPDATE mengganti entri indeks lama dan menulis entri baru.
	mustExecSQL(t, s, `UPDATE indexed SET umur = 40 WHERE id = 1`)
	newRow := []Value{NewIntValue(1), NewTextValue("a"), NewIntValue(40)}
	if has(kUmur) {
		t.Fatal("entri indeks lama masih ada setelah UPDATE")
	}
	if !has(entry(idxUmur, newRow, loc)) || !has(kNama) {
		t.Fatal("entri indeks baru tidak ditulis setelah UPDATE")
	}

	// DELETE membersihkan seluruh entri indeks baris.
	mustExecSQL(t, s, `DELETE FROM indexed WHERE id = 1`)
	if has(kUmur) || has(entry(idxUmur, newRow, loc)) || has(kNama) {
		t.Fatal("entri indeks masih ada setelah DELETE")
	}
	assertQueryRows(t, s, `SELECT count(*) FROM indexed`, []string{"count"}, [][]string{{"0"}})
}

func mutateDMLTable(t *testing.T, s *Session, name string, fn func(*Table, *catalogState)) {
	t.Helper()
	ctx := context.Background()
	c := s.Catalog()
	c.mu.Lock()
	st := c.state.clone()
	found := false
	for i := range st.tables {
		if tableKey(st.tables[i].Name) == tableKey(QualifiedName{DefaultSchema, name}) {
			fn(&st.tables[i], &st)
			found = true
			break
		}
	}
	if !found {
		c.mu.Unlock()
		t.Fatalf("tabel %s tidak ada", name)
	}
	st.version++
	raw, err := encodeCatalog(st)
	if err != nil {
		c.mu.Unlock()
		t.Fatal(err)
	}
	if err := c.store.Apply(ctx, []KeyValue{{Key: CatalogKey(), Value: raw}}, nil); err != nil {
		c.mu.Unlock()
		t.Fatal(err)
	}
	c.state = st
	c.mu.Unlock()
}

func TestDML_constraintFKReferensiUniqueDanBatchSelfReference(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	mustExecSQL(t, s, `INSERT INTO kode_induk (id, kode) VALUES (1, 'A')`)
	mustExecSQL(t, s, `INSERT INTO kode_anak (id, kode) VALUES (1, 'A')`)
	mustExecSQL(t, s, `UPDATE kode_induk SET kode = 'A' WHERE id = 1`)
	assertSQLCode(t, s, `UPDATE kode_induk SET kode = 'B' WHERE id = 1`, "IC3006")
	assertSQLCode(t, s, `DELETE FROM kode_induk WHERE id = 1`, "IC3006")
	assertSQLCode(t, s, `UPDATE kode_anak SET kode = 'Z' WHERE id = 1`, "IC3006")
	mustExecSQL(t, s, `UPDATE kode_anak SET kode = NULL WHERE id = 1`)
	mustExecSQL(t, s, `DELETE FROM kode_induk WHERE id = 1`)
	assertQueryRows(t, s, `SELECT count(*) FROM kode_induk`, []string{"count"}, [][]string{{"0"}})

	// Batch DELETE self-reference: induk dan anak yang saling merujuk boleh
	// dihapus bersama dalam satu pernyataan.
	mustExecSQL(t, s, `INSERT INTO emp (id, nama, mentor_id) VALUES (10, 'X', NULL), (11, 'Y', 10)`)
	res := mustExecSQL(t, s, `DELETE FROM emp WHERE id IN (10, 11)`)
	assertAffected(t, res, 2)
	// Rujukan maju di dalam satu INSERT dinilai terhadap final state.
	mustExecSQL(t, s, `INSERT INTO emp (id, nama, mentor_id) VALUES (13, 'Q', 12), (12, 'P', NULL)`)
	assertQueryRows(t, s, `SELECT count(*) FROM emp WHERE id >= 12`, []string{"count"}, [][]string{{"2"}})
	res = mustExecSQL(t, s, `DELETE FROM emp WHERE id IN (12, 13)`)
	assertAffected(t, res, 2)
}

func TestDML_updateBatchAtomikDanReturningValidasi(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	mustExecSQL(t, s, `INSERT INTO item (id, nama, qty) VALUES (100, 'x', 10), (101, 'y', 20)`)
	assertSQLCode(t, s, `UPDATE item SET qty = 101 - id WHERE id IN (100, 101)`, "IC3008")
	assertQueryRows(t, s, `SELECT id, qty FROM item WHERE id >= 100 ORDER BY id`,
		[]string{"id", "qty"}, [][]string{{"100", "10"}, {"101", "20"}})
	assertSQLCode(t, s, `UPDATE item SET id = 102 WHERE id IN (100, 101)`, "IC3005")
	assertQueryRows(t, s, `SELECT id FROM item WHERE id >= 100 ORDER BY id`,
		[]string{"id"}, [][]string{{"100"}, {"101"}})

	assertQueryRows(t, s, `UPDATE item SET qty = '7' WHERE id = 100 RETURNING qty`,
		[]string{"qty"}, [][]string{{"7"}})
	assertSQLCode(t, s, `UPDATE item SET qty = 1 WHERE id = 99999 RETURNING tidak_ada`, "IC3003")
	assertSQLCode(t, s, `DELETE FROM item WHERE id = 99999 RETURNING tidak_ada`, "IC3003")
	res := mustExecSQL(t, s, `UPDATE item SET qty = 1 WHERE id = 99999 RETURNING 1 / 0`)
	assertAffected(t, res, 0)
	if len(res.Rows) != 0 {
		t.Fatalf("RETURNING tanpa baris = %+v", res.Rows)
	}
	assertSQLCode(t, s, `INSERT INTO item (id) VALUES (900) RETURNING count(*)`, "IC3001")
	assertQueryRows(t, s, `SELECT count(*) FROM item WHERE id = 900`, []string{"count"}, [][]string{{"0"}})
	assertSQLCode(t, s, `DELETE FROM item WHERE id = 100 RETURNING count(*)`, "IC3001")

	if _, err := s.Execute(context.Background(), (*InsertStmt)(nil)); !errs.Is(err, "IC3001") {
		t.Fatalf("INSERT nil error = %v", err)
	}
	if _, err := s.Execute(context.Background(), (*UpdateStmt)(nil)); !errs.Is(err, "IC3001") {
		t.Fatalf("UPDATE nil error = %v", err)
	}
	if _, err := s.Execute(context.Background(), (*DeleteStmt)(nil)); !errs.Is(err, "IC3001") {
		t.Fatalf("DELETE nil error = %v", err)
	}
}

func TestDML_katalogCheckDefaultKorup(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	mutateDMLTable(t, s, "corrupt_chk", func(tbl *Table, _ *catalogState) {
		tbl.Checks = []CheckConstraint{{Name: "chk_rusak", Expr: "id >"}}
	})
	assertSQLCode(t, s, `INSERT INTO corrupt_chk (id, n) VALUES (1, 1)`, "IC1003")

	mutateDMLTable(t, s, "corrupt_def", func(tbl *Table, _ *catalogState) {
		tbl.Columns[1].Default = "1 +"
	})
	assertSQLCode(t, s, `INSERT INTO corrupt_def (id) VALUES (1)`, "IC1003")
	mutateDMLTable(t, s, "corrupt_def", func(tbl *Table, _ *catalogState) {
		tbl.Columns[1].Default = "count(*)"
	})
	assertSQLCode(t, s, `INSERT INTO corrupt_def (id) VALUES (1)`, "IC1003")
	assertQueryRows(t, s, `SELECT count(*) FROM corrupt_chk`, []string{"count"}, [][]string{{"0"}})
	assertQueryRows(t, s, `SELECT count(*) FROM corrupt_def`, []string{"count"}, [][]string{{"0"}})
}

type faultKVStore struct {
	*KVStore
	failApply error
	applies   int
}

func (f *faultKVStore) Apply(ctx context.Context, puts []KeyValue, deletes [][]byte) error {
	_, err := f.ApplySeq(ctx, puts, deletes)
	return err
}

func (f *faultKVStore) ApplySeq(ctx context.Context, puts []KeyValue, deletes [][]byte) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if f.failApply != nil {
		return 0, f.failApply
	}
	f.applies++
	return f.KVStore.ApplySeq(ctx, puts, deletes)
}

func TestDML_faultStoreAtomik(t *testing.T) {
	fs := vfs.NewMem()
	db, err := kv.Open("data", &kv.Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	store := &faultKVStore{KVStore: &KVStore{DB: db}}
	c, err := OpenCatalog(store)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSession(c, store)
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := Parse(dmlTestDDL, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ApplyDDL(context.Background(), ddl...); err != nil {
		t.Fatal(err)
	}
	mutateDMLTable(t, s, "fault_t", func(tbl *Table, st *catalogState) {
		if len(tbl.Indexes) != 0 {
			t.Fatalf("fault_t sudah memiliki indeks")
		}
		tbl.Indexes = []Index{{ID: st.nextIndexID, Name: "idx_fault_nama", Columns: []string{"nama"}}}
		st.nextIndexID++
	})
	mustExecSQL(t, s, `INSERT INTO fault_t (id, nama, n) VALUES (1, 'a', 1), (2, 'b', 2)`)

	ctx := context.Background()
	tbl, ok := s.Catalog().LookupTable(QualifiedName{"fault_t"})
	if !ok || len(tbl.Indexes) != 1 {
		t.Fatalf("fault_t tidak lengkap: %+v", tbl)
	}
	idx := tbl.Indexes[0]
	rowKey := func(id int64, nama string, n int64) []byte {
		vals := []Value{NewIntValue(id), NewTextValue(nama), NewIntValue(n)}
		loc, err := MakePrimaryKeyLocator(tbl, vals)
		if err != nil {
			t.Fatal(err)
		}
		key, err := RowKeyFor(tbl.ID, loc)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	idxKey := func(id int64, nama string, n int64) []byte {
		vals := []Value{NewIntValue(id), NewTextValue(nama), NewIntValue(n)}
		loc, err := MakePrimaryKeyLocator(tbl, vals)
		if err != nil {
			t.Fatal(err)
		}
		key, err := IndexEntryKey(tbl, idx, vals, loc)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	has := func(key []byte) bool {
		_, found, err := store.Get(key)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	if !has(rowKey(1, "a", 1)) || !has(idxKey(1, "a", 1)) {
		t.Fatal("seed baris/indeks tidak tersimpan")
	}

	store.applies = 0
	store.failApply = errors.New("disk penuh")
	fail := func(src string) {
		t.Helper()
		if _, err := s.ExecuteSQL(ctx, src, Postgres); !errors.Is(err, store.failApply) {
			t.Fatalf("SQL %q error = %v, mau %v", src, err, store.failApply)
		}
		if store.applies != 0 {
			t.Fatalf("SQL %q menghitung apply sukses", src)
		}
	}

	fail(`INSERT INTO fault_t (id, nama, n) VALUES (3, 'c', 3)`)
	if has(rowKey(3, "c", 3)) || has(idxKey(3, "c", 3)) {
		t.Fatal("INSERT gagal meninggalkan baris/indeks")
	}
	fail(`UPDATE fault_t SET nama = 'z', n = 9 WHERE id = 1`)
	if !has(rowKey(1, "a", 1)) || !has(idxKey(1, "a", 1)) || has(idxKey(1, "z", 9)) {
		t.Fatal("UPDATE gagal mengubah baris/indeks")
	}
	assertQueryRows(t, s, `SELECT id, nama, n FROM fault_t WHERE id = 1`,
		[]string{"id", "nama", "n"}, [][]string{{"1", "a", "1"}})
	fail(`DELETE FROM fault_t WHERE id IN (1, 2)`)
	if !has(rowKey(1, "a", 1)) || !has(idxKey(1, "a", 1)) || !has(rowKey(2, "b", 2)) || !has(idxKey(2, "b", 2)) {
		t.Fatal("DELETE gagal menghapus baris/indeks")
	}

	// Pernyataan tanpa perubahan tidak memanggil Apply.
	before := store.applies
	mustExecSQL(t, s, `UPDATE fault_t SET n = 5 WHERE id = 999`)
	mustExecSQL(t, s, `DELETE FROM fault_t WHERE id = 999`)
	if store.applies != before {
		t.Fatalf("pernyataan no-op memanggil Apply %d kali", store.applies-before)
	}

	store.failApply = nil
	res := mustExecSQL(t, s, `INSERT INTO fault_t (id, nama, n) VALUES (3, 'c', 3)`)
	assertAffected(t, res, 1)
	assertQueryRows(t, s, `SELECT id FROM fault_t ORDER BY id`, []string{"id"}, [][]string{{"1"}, {"2"}, {"3"}})
}

func TestDML_identifierTerkutip_diDefaultDanCheck(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	mustExecSQL(t, s, `CREATE TABLE kutip (
		"nilai kolom" INT CHECK ("nilai kolom" > 0),
		"teks aneh" TEXT DEFAULT upper('x')
	)`)
	mustExecSQL(t, s, `INSERT INTO kutip ("nilai kolom") VALUES (1)`)
	assertQueryRows(t, s,
		`SELECT "nilai kolom", "teks aneh" FROM kutip`,
		[]string{"nilai kolom", "teks aneh"},
		[][]string{{"1", "X"}})
	assertSQLCode(t, s, `INSERT INTO kutip ("nilai kolom") VALUES (0)`, "IC3008")
}
