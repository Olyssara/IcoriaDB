package sql

import (
	"context"
	"sync"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

func seedBarang(t *testing.T, s *Session) {
	t.Helper()
	mustExecSQL(t, s, `INSERT INTO barang (id, nama, kategori, harga, stok) VALUES
		(1, 'apel', 'buah', 100, 5),
		(2, 'anggur', 'buah', 250, 2),
		(3, 'wortel', 'sayur', 50, 10),
		(4, 'bayam', 'sayur', 150, 0)`)
}

func assertPreparedRows(t *testing.T, res *Result, want [][]string) {
	t.Helper()
	if len(res.Rows) != len(want) {
		t.Fatalf("baris = %d (%v), mau %d (%v)", len(res.Rows), valueRows(res), len(want), want)
	}
	for i, row := range res.Rows {
		if len(row) != len(want[i]) {
			t.Fatalf("baris %d = %d kolom, mau %d", i, len(row), len(want[i]))
		}
		for j, v := range row {
			if got := valueText(v); got != want[i][j] {
				t.Fatalf("baris %d kolom %d = %q, mau %q", i, j, got, want[i][j])
			}
		}
	}
}

func valueRows(res *Result) [][]string {
	rows := make([][]string, len(res.Rows))
	for i, row := range res.Rows {
		out := make([]string, len(row))
		for j, v := range row {
			out[j] = valueText(v)
		}
		rows[i] = out
	}
	return rows
}

func TestPrepared_selectDollarReuseDanPlanner(t *testing.T) {
	s, db, store := newIndexTestSession(t)
	defer func() { _ = db.Close() }()
	seedBarang(t, s)
	mustExecSQL(t, s, `CREATE INDEX idx_barang_kategori_harga ON barang (kategori, harga)`)

	prep, err := s.Prepare("SELECT id, nama FROM barang WHERE kategori = $1 AND harga >= $2 ORDER BY id", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if prep.SQL() == "" || prep.Dialect() != Postgres || prep.ParameterCount() != 2 || prep.ParameterTypes() != nil {
		t.Fatalf("metadata prepared = sql=%q dialect=%v count=%d types=%v",
			prep.SQL(), prep.Dialect(), prep.ParameterCount(), prep.ParameterTypes())
	}

	store.resetCounts()
	res, err := prep.Execute(context.Background(), NewTextValue("buah"), NewIntValue(100))
	if err != nil {
		t.Fatal(err)
	}
	assertPreparedRows(t, res, [][]string{{"1", "apel"}, {"2", "anggur"}})
	if store.rangeScans != 1 || store.fullScans != 0 {
		t.Fatalf("scan prepared = range %d full %d, mau range 1 full 0", store.rangeScans, store.fullScans)
	}

	// Eksekusi ulang memakai nilai berbeda tanpa cache hasil.
	res, err = prep.Execute(context.Background(), NewTextValue("sayur"), NewIntValue(100))
	if err != nil {
		t.Fatal(err)
	}
	assertPreparedRows(t, res, [][]string{{"4", "bayam"}})

	// Perubahan data terlihat pada eksekusi berikutnya.
	mustExecSQL(t, s, `INSERT INTO barang (id, nama, kategori, harga, stok) VALUES (5, 'durian', 'buah', 300, 1)`)
	res, err = prep.Execute(context.Background(), NewTextValue("buah"), NewIntValue(250))
	if err != nil {
		t.Fatal(err)
	}
	assertPreparedRows(t, res, [][]string{{"2", "anggur"}, {"5", "durian"}})

	// $n dapat dipakai ulang dan hadir di proyeksi/LIMIT/OFFSET.
	prep2, err := s.Prepare("SELECT id, $1 AS tag FROM barang WHERE kategori = $1 ORDER BY id LIMIT $2 OFFSET $3", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if prep2.ParameterCount() != 3 {
		t.Fatalf("ParameterCount = %d, mau 3", prep2.ParameterCount())
	}
	res, err = prep2.Execute(context.Background(), NewTextValue("buah"), NewIntValue(10), NewIntValue(1))
	if err != nil {
		t.Fatal(err)
	}
	assertPreparedRows(t, res, [][]string{{"2", "buah"}, {"5", "buah"}})
}

func TestPrepared_mysqlPlaceholderDanDML(t *testing.T) {
	s, db, _ := newIndexTestSession(t)
	defer func() { _ = db.Close() }()
	seedBarang(t, s)

	prep, err := s.Prepare("SELECT id, ? AS label FROM barang WHERE kategori = ? AND harga BETWEEN ? AND ? ORDER BY id", MySQL)
	if err != nil {
		t.Fatal(err)
	}
	if prep.Dialect() != MySQL || prep.ParameterCount() != 4 {
		t.Fatalf("metadata = dialect %v count %d", prep.Dialect(), prep.ParameterCount())
	}
	res, err := prep.Execute(context.Background(),
		NewTextValue("x"), NewTextValue("buah"), NewIntValue(50), NewIntValue(250))
	if err != nil {
		t.Fatal(err)
	}
	assertPreparedRows(t, res, [][]string{{"1", "x"}, {"2", "x"}})

	ins, err := s.Prepare("INSERT INTO barang (id, nama, kategori, harga, stok) VALUES (?, ?, ?, ?, ?)", MySQL)
	if err != nil {
		t.Fatal(err)
	}
	res, err = ins.Execute(context.Background(),
		NewIntValue(5), NewTextValue("durian"), NewTextValue("buah"), NewIntValue(300), NewIntValue(1))
	if err != nil {
		t.Fatal(err)
	}
	assertAffected(t, res, 1)
	_, err = ins.Execute(context.Background(),
		NewIntValue(5), NewTextValue("duplikat"), NewTextValue("buah"), NewIntValue(1), NewIntValue(1))
	if !errs.Is(err, "IC3005") {
		t.Fatalf("insert duplikat error = %v, mau IC3005", err)
	}
	assertQueryRows(t, s, `SELECT nama FROM barang WHERE id = 5`, []string{"nama"}, [][]string{{"durian"}})

	upd, err := s.Prepare("UPDATE barang SET nama = ?, harga = ? WHERE id = ?", MySQL)
	if err != nil {
		t.Fatal(err)
	}
	res, err = upd.Execute(context.Background(), NewTextValue("kelengkeng"), NewIntValue(275), NewIntValue(5))
	if err != nil {
		t.Fatal(err)
	}
	assertAffected(t, res, 1)
	assertQueryRows(t, s, `SELECT nama, harga FROM barang WHERE id = 5`, []string{"nama", "harga"},
		[][]string{{"kelengkeng", "275"}})

	del, err := s.Prepare("DELETE FROM barang WHERE id = ?", MySQL)
	if err != nil {
		t.Fatal(err)
	}
	res, err = del.Execute(context.Background(), NewIntValue(5))
	if err != nil {
		t.Fatal(err)
	}
	assertAffected(t, res, 1)
	assertQueryRows(t, s, `SELECT id FROM barang ORDER BY id`, []string{"id"},
		[][]string{{"1"}, {"2"}, {"3"}, {"4"}})
}

func TestPrepared_tipeDeklarasiDanError(t *testing.T) {
	s, db, _ := newIndexTestSession(t)
	defer func() { _ = db.Close() }()

	mustExecSQL(t, s, `PREPARE bertipe (INT, NUMERIC(10,2)) AS SELECT $1 + 1, $2`)
	res := mustExecSQL(t, s, `EXECUTE bertipe ('41', '12.5')`)
	assertPreparedRows(t, res, [][]string{{"42", "12.5"}})
	if _, err := s.ExecuteSQL(context.Background(), `EXECUTE bertipe ('abc', 1)`, Postgres); !errs.Is(err, "IC3010") {
		t.Fatalf("cast parameter gagal error = %v, mau IC3010", err)
	}
	if _, err := s.ExecuteSQL(context.Background(), `EXECUTE bertipe (1)`, Postgres); !errs.Is(err, "IC3010") {
		t.Fatalf("jumlah parameter kurang error = %v, mau IC3010", err)
	}
	if _, err := s.ExecuteSQL(context.Background(), `PREPARE salah (INT) AS SELECT $1 + $2`, Postgres); !errs.Is(err, "IC3001") {
		t.Fatalf("tipe parameter kurang error = %v, mau IC3001", err)
	}
	if _, err := s.ExecuteSQL(context.Background(), `PREPARE tipeburuk (BOGUS) AS SELECT $1`, Postgres); !errs.Is(err, "IC3012") {
		t.Fatalf("tipe tidak didukung error = %v, mau IC3012", err)
	}

	noType, err := s.Prepare("SELECT $1, $2", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := noType.Execute(context.Background(), NewIntValue(1)); !errs.Is(err, "IC3010") {
		t.Fatalf("parameter kurang error = %v, mau IC3010", err)
	}
	if _, err := noType.Execute(context.Background(), NewIntValue(1), NewIntValue(2), NewIntValue(3)); !errs.Is(err, "IC3010") {
		t.Fatalf("parameter lebih error = %v, mau IC3010", err)
	}
	if _, err := s.Prepare("SELECT $0", Postgres); !errs.Is(err, "IC3001") {
		t.Fatalf("Prepare $0 error = %v, mau IC3001", err)
	}
	if _, err := s.Prepare("SELECT $x", Postgres); err == nil {
		t.Fatal("Prepare $x seharusnya error parse")
	}
	if _, err := s.Prepare("SELECT $1 + ?", Postgres); err == nil {
		t.Fatal("Prepare campuran seharusnya error parse")
	}
	if _, err := s.Prepare("", Postgres); !errs.Is(err, "IC3001") {
		t.Fatalf("Prepare kosong error = %v, mau IC3001", err)
	}
	if _, err := s.Prepare("SELECT 1; SELECT 2", Postgres); !errs.Is(err, "IC3012") {
		t.Fatalf("Prepare multi error = %v, mau IC3012", err)
	}
	if _, err := s.Prepare("CREATE TABLE x (a INT)", Postgres); !errs.Is(err, "IC3012") {
		t.Fatalf("Prepare DDL error = %v, mau IC3012", err)
	}
	var nilSession *Session
	if _, err := nilSession.Prepare("SELECT 1", Postgres); !errs.Is(err, "IC2004") {
		t.Fatalf("Prepare session nil error = %v, mau IC2004", err)
	}
	var zero PreparedStatement
	if _, err := zero.Execute(context.Background()); !errs.Is(err, "IC2004") {
		t.Fatalf("Execute zero error = %v, mau IC2004", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := noType.Execute(ctx, NewIntValue(1), NewIntValue(2)); err == nil {
		t.Fatal("Execute context batal seharusnya gagal")
	}
	// Campuran placeholder hanya bisa muncul lewat AST buatan tangan.
	mixed := &SelectStmt{Items: []SelectItem{{Expr: &BinaryExpr{
		Left:  &Literal{Kind: LiteralParameter, Value: "?"},
		Op:    "+",
		Right: &Literal{Kind: LiteralParameter, Value: "$1"},
	}}}}
	if _, err := newPreparedStatement(s, MySQL, "", mixed, nil); !errs.Is(err, "IC3001") {
		t.Fatalf("campuran parameter error = %v, mau IC3001", err)
	}
}

func TestPrepared_sqlLevelLifecycle(t *testing.T) {
	s, db, store := newIndexTestSession(t)
	defer func() { _ = db.Close() }()
	seedBarang(t, s)

	mustExecSQL(t, s, `PREPARE cari AS SELECT id FROM barang WHERE kategori = $1 ORDER BY id`)
	res := mustExecSQL(t, s, `EXECUTE cari ('buah')`)
	assertPreparedRows(t, res, [][]string{{"1"}, {"2"}})
	res = mustExecSQL(t, s, `EXECUTE cari ('sayur')`)
	assertPreparedRows(t, res, [][]string{{"3"}, {"4"}})
	// Argumen EXECUTE adalah ekspresi biasa.
	mustExecSQL(t, s, `PREPARE cariid AS SELECT id FROM barang WHERE id = $1`)
	res = mustExecSQL(t, s, `EXECUTE cariid (1 + 1)`)
	assertPreparedRows(t, res, [][]string{{"2"}})

	assertSQLCode(t, s, `PREPARE cari AS SELECT 1`, "IC3004")
	assertSQLCode(t, s, `EXECUTE tidak_ada`, "IC3002")

	// Prepared statement SQL-level bersifat lokal per Session.
	s2, err := NewSession(s.Catalog(), store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.ExecuteSQL(context.Background(), `EXECUTE cari ('buah')`, Postgres); !errs.Is(err, "IC3002") {
		t.Fatalf("EXECUTE lintas session error = %v, mau IC3002", err)
	}

	mustExecSQL(t, s, `DEALLOCATE PREPARE cari`)
	assertSQLCode(t, s, `EXECUTE cari ('buah')`, "IC3002")
	assertSQLCode(t, s, `DEALLOCATE cari`, "IC3002")

	mustExecSQL(t, s, `PREPARE p1 AS SELECT 1`)
	mustExecSQL(t, s, `PREPARE p2 AS SELECT 2`)
	mustExecSQL(t, s, `DEALLOCATE ALL`)
	assertSQLCode(t, s, `EXECUTE p1`, "IC3002")
	assertSQLCode(t, s, `EXECUTE p2`, "IC3002")
	// DEALLOCATE ALL pada session kosong juga berhasil.
	mustExecSQL(t, s, `DEALLOCATE ALL`)

	// MySQL: placeholder ? pada PREPARE SQL-level dinomori ulang.
	if _, err := s.ExecuteSQL(context.Background(), `PREPARE tambah AS SELECT ? + 1`, MySQL); err != nil {
		t.Fatalf("PREPARE MySQL error: %v", err)
	}
	res, err = s.ExecuteSQL(context.Background(), `EXECUTE tambah (41)`, MySQL)
	if err != nil {
		t.Fatal(err)
	}
	assertPreparedRows(t, res, [][]string{{"42"}})
	_, err = s.ExecuteSQL(context.Background(), `EXECUTE tambah (1, 2)`, MySQL)
	if !errs.Is(err, "IC3010") {
		t.Fatalf("EXECUTE MySQL argumen lebih error = %v, mau IC3010", err)
	}
}

func TestPrepared_dmlAtomikDanReturning(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	ins, err := s.Prepare("INSERT INTO item (id, nama, qty, kode) VALUES ($1, $2, $3, $4) RETURNING id, nama", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	res, err := ins.Execute(context.Background(),
		NewTextValue("1"), NewTextValue("satu"), NewIntValue(2), NewTextValue("A"))
	if err != nil {
		t.Fatal(err)
	}
	assertAffected(t, res, 1)
	assertPreparedRows(t, res, [][]string{{"1", "satu"}})

	// Duplikat dan pelanggaran CHECK tidak menulis apa pun.
	if _, err := ins.Execute(context.Background(),
		NewTextValue("2"), NewTextValue("dua"), NewIntValue(1), NewTextValue("A")); !errs.Is(err, "IC3005") {
		t.Fatalf("duplikat kode error = %v, mau IC3005", err)
	}
	if _, err := ins.Execute(context.Background(),
		NewTextValue("2"), NewTextValue("dua"), NewIntValue(0), NewTextValue("B")); !errs.Is(err, "IC3008") {
		t.Fatalf("pelanggaran CHECK error = %v, mau IC3008", err)
	}
	if _, err := ins.Execute(context.Background(),
		NewTextValue("abc"), NewTextValue("dua"), NewIntValue(1), NewTextValue("B")); !errs.Is(err, "IC3010") {
		t.Fatalf("cast parameter gagal error = %v, mau IC3010", err)
	}
	assertQueryRows(t, s, `SELECT id FROM item ORDER BY id`, []string{"id"}, [][]string{{"1"}})

	upd, err := s.Prepare("UPDATE item SET qty = $1 WHERE id = $2 RETURNING qty", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	res, err = upd.Execute(context.Background(), NewIntValue(5), NewIntValue(1))
	if err != nil {
		t.Fatal(err)
	}
	assertAffected(t, res, 1)
	assertPreparedRows(t, res, [][]string{{"5"}})
	// Update gagal tidak meninggalkan perubahan sebagian.
	if _, err := upd.Execute(context.Background(), NewIntValue(0), NewIntValue(1)); !errs.Is(err, "IC3008") {
		t.Fatalf("update qty nol error = %v, mau IC3008", err)
	}
	res, err = upd.Execute(context.Background(), NewIntValue(9), NewIntValue(99))
	if err != nil {
		t.Fatal(err)
	}
	assertAffected(t, res, 0)
	assertPreparedRows(t, res, nil)
	assertQueryRows(t, s, `SELECT qty FROM item WHERE id = 1`, []string{"qty"}, [][]string{{"5"}})

	del, err := s.Prepare("DELETE FROM item WHERE id = $1 RETURNING id, nama", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	res, err = del.Execute(context.Background(), NewIntValue(99))
	if err != nil {
		t.Fatal(err)
	}
	assertAffected(t, res, 0)
	res, err = del.Execute(context.Background(), NewIntValue(1))
	if err != nil {
		t.Fatal(err)
	}
	assertAffected(t, res, 1)
	assertPreparedRows(t, res, [][]string{{"1", "satu"}})
	assertQueryRows(t, s, `SELECT id FROM item`, []string{"id"}, nil)
}

func TestPrepared_joinGroupHavingDanParameterTerikat(t *testing.T) {
	s, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, s)

	prep, err := s.Prepare(`SELECT u.nama, COUNT(*) AS n
		FROM users u JOIN orders o ON o.user_id = u.id AND o.total >= $1
		GROUP BY u.nama HAVING COUNT(*) >= $2
		ORDER BY u.nama`, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	res, err := prep.Execute(context.Background(), testDecimal(t, "100.00"), NewIntValue(1))
	if err != nil {
		t.Fatal(err)
	}
	assertPreparedRows(t, res, [][]string{{"Ani", "1"}, {"Budi", "1"}})

	res, err = prep.Execute(context.Background(), testDecimal(t, "50.00"), NewIntValue(2))
	if err != nil {
		t.Fatal(err)
	}
	assertPreparedRows(t, res, [][]string{{"Ani", "2"}})

	list, err := s.Prepare("SELECT id FROM users WHERE umur IN ($1, $2) ORDER BY id", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	res, err = list.Execute(context.Background(), NewIntValue(22), NewIntValue(41))
	if err != nil {
		t.Fatal(err)
	}
	assertPreparedRows(t, res, [][]string{{"3"}, {"4"}})

	// Parameter tanpa nilai terikat tetap error evaluasi seperti sebelumnya.
	if _, err := s.ExecuteSQL(context.Background(), "SELECT $1", Postgres); !errs.Is(err, "IC3010") {
		t.Fatalf("$1 tanpa parameter error = %v, mau IC3010", err)
	}
	if _, err := s.ExecuteSQL(context.Background(), "SELECT ?", MySQL); !errs.Is(err, "IC3012") {
		t.Fatalf("? tanpa prepared error = %v, mau IC3012", err)
	}
}

func TestPrepared_parameterDiSemuaKlausa(t *testing.T) {
	s, db, _ := newIndexTestSession(t)
	defer func() { _ = db.Close() }()
	seedBarang(t, s)

	// Parameter di GROUP BY, proyeksi, WHERE, ORDER BY, dan LIMIT/OFFSET.
	group, err := s.Prepare(`SELECT $1 AS label, COUNT(*) AS n
		FROM barang WHERE harga >= $2
		GROUP BY $1 ORDER BY $1 LIMIT $3 OFFSET $4`, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	res, err := group.Execute(context.Background(),
		NewTextValue("mahal"), NewIntValue(100), NewIntValue(10), NewIntValue(0))
	if err != nil {
		t.Fatal(err)
	}
	assertPreparedRows(t, res, [][]string{{"mahal", "3"}})
	// Argumen ORDER BY berupa parameter juga dievaluasi sebagai ekspresi.
	order, err := s.Prepare("SELECT id FROM barang ORDER BY $1, id", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	res, err = order.Execute(context.Background(), NewIntValue(0))
	if err != nil {
		t.Fatal(err)
	}
	assertPreparedRows(t, res, [][]string{{"1"}, {"2"}, {"3"}, {"4"}})

	// Parameter di SET, WHERE, dan RETURNING DML.
	upd, err := s.Prepare("UPDATE barang SET stok = stok + $1 WHERE id = $2 RETURNING id, $1 AS delta, stok", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	res, err = upd.Execute(context.Background(), NewIntValue(2), NewIntValue(1))
	if err != nil {
		t.Fatal(err)
	}
	assertAffected(t, res, 1)
	assertPreparedRows(t, res, [][]string{{"1", "2", "7"}})

	// Prepared API-level tetap hidup setelah DEALLOCATE SQL-level.
	if _, err := s.ExecuteSQL(context.Background(), "PREPARE p AS SELECT 1", Postgres); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExecuteSQL(context.Background(), "DEALLOCATE PREPARE p", Postgres); err != nil {
		t.Fatal(err)
	}
	res, err = order.Execute(context.Background(), NewIntValue(9))
	if err != nil {
		t.Fatal(err)
	}
	assertPreparedRows(t, res, [][]string{{"1"}, {"2"}, {"3"}, {"4"}})
}

func TestPrepared_concurrentExecute_race(t *testing.T) {
	s, db, _ := newIndexTestSession(t)
	defer func() { _ = db.Close() }()
	seedBarang(t, s)

	// Pakai KVStore polos agar counter pengujian sequential tidak ikut
	// diakses bersamaan; fokus race ada pada preparedState dan AST.
	s, err := NewSession(s.Catalog(), &KVStore{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	prep, err := s.Prepare("SELECT id, nama FROM barang WHERE id = $1", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExecuteSQL(context.Background(), "PREPARE cari AS SELECT nama FROM barang WHERE id = $1", Postgres); err != nil {
		t.Fatal(err)
	}
	want := map[int64]string{1: "apel", 2: "anggur", 3: "wortel", 4: "bayam"}
	const workers = 8
	const iterations = 25
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	ctx := context.Background()
	for wi := 0; wi < workers; wi++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				id := int64((worker+i)%4 + 1)
				res, err := prep.Execute(ctx, NewIntValue(id))
				if err != nil {
					errCh <- err
					return
				}
				if len(res.Rows) != 1 || valueText(res.Rows[0][1]) != want[id] {
					errCh <- errs.New("IC3001", "hasil prepared API tidak cocok", nil)
					return
				}
				ex, err := s.ExecuteSQL(ctx, "EXECUTE cari (3)", Postgres)
				if err != nil {
					errCh <- err
					return
				}
				if len(ex.Rows) != 1 || valueText(ex.Rows[0][0]) != "wortel" {
					errCh <- errs.New("IC3001", "hasil prepared SQL tidak cocok", nil)
					return
				}
			}
		}(wi)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
