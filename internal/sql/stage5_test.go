package sql

import (
	"context"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/txn"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/kv"
)

func TestStage5_DDLDalamTransaksiCommitDanRollback(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	s2 := newSecondSession(t, s)
	ctx := context.Background()

	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "CREATE TABLE tx_create (id INT PRIMARY KEY, nama TEXT)")
	mustExecSQL(t, s, "INSERT INTO tx_create VALUES (1, 'satu')")
	assertSingleInt(t, s, "SELECT count(*) FROM tx_create", 1)
	if _, err := s2.ExecuteSQL(ctx, "SELECT count(*) FROM tx_create", Postgres); !errs.Is(err, "IC3002") {
		t.Fatalf("tabel staged terlihat sesi lain sebelum commit: %v", err)
	}
	mustExecSQL(t, s, "COMMIT")
	assertSingleInt(t, s, "SELECT count(*) FROM tx_create", 1)
	assertSingleInt(t, s2, "SELECT count(*) FROM tx_create", 1)

	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "CREATE TABLE tx_rollback (id INT PRIMARY KEY)")
	mustExecSQL(t, s, "INSERT INTO tx_rollback VALUES (9)")
	mustExecSQL(t, s, "ROLLBACK")
	assertSQLCode(t, s, "SELECT * FROM tx_rollback", "IC3002")
	assertSQLCode(t, s2, "SELECT * FROM tx_rollback", "IC3002")
}

func TestStage5_DDLDanDMLSalingCampur(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	// DML sebelum CREATE INDEX: backfill indeks harus memuat baris staged.
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (50, 'lima puluh', 50)")
	mustExecSQL(t, s, "CREATE INDEX idx_stage5_umur ON indexed (umur)")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (51, 'lima puluh satu', 51)")
	mustExecSQL(t, s, "COMMIT")

	table, ok := s.Catalog().LookupTable(QualifiedName{"public", "indexed"})
	if !ok {
		t.Fatal("tabel indexed hilang")
	}
	found := false
	for _, idx := range table.Indexes {
		if idx.Name == "idx_stage5_umur" {
			found = true
		}
	}
	if !found {
		t.Fatalf("indeks baru tidak terpasang: %+v", table.Indexes)
	}
	assertSingleInt(t, s, "SELECT count(*) FROM indexed WHERE umur >= 50", 2)

	// DROP INDEX transaksional dapat di-rollback.
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "DROP INDEX idx_stage5_umur")
	mustExecSQL(t, s, "ROLLBACK")
	table, _ = s.Catalog().LookupTable(QualifiedName{"public", "indexed"})
	found = false
	for _, idx := range table.Indexes {
		if idx.Name == "idx_stage5_umur" {
			found = true
		}
	}
	if !found {
		t.Fatal("DROP INDEX yang di-rollback menghapus indeks")
	}
}

func TestStage5_SavepointMemulihkanDDL(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "SAVEPOINT sebelum_ddl")
	mustExecSQL(t, s, "CREATE TABLE sp_stage5 (id INT PRIMARY KEY, nama TEXT)")
	mustExecSQL(t, s, "SAVEPOINT setelah_ddl")
	mustExecSQL(t, s, "INSERT INTO sp_stage5 VALUES (1, 'a')")
	assertSingleInt(t, s, "SELECT count(*) FROM sp_stage5", 1)

	// Rollback ke setelah DDL: tabel tetap, tulisan setelah savepoint hilang.
	mustExecSQL(t, s, "ROLLBACK TO SAVEPOINT setelah_ddl")
	assertSingleInt(t, s, "SELECT count(*) FROM sp_stage5", 0)
	mustExecSQL(t, s, "INSERT INTO sp_stage5 VALUES (2, 'b')")

	// Rollback ke sebelum DDL: tabel dan seluruh write set DDL dibuang.
	mustExecSQL(t, s, "ROLLBACK TO SAVEPOINT sebelum_ddl")
	assertSQLCode(t, s, "SELECT * FROM sp_stage5", "IC3002")
	mustExecSQL(t, s, "COMMIT")
	assertSQLCode(t, s, "SELECT * FROM sp_stage5", "IC3002")
}

func TestStage5_DDLGagalTidakMengubahKatalog(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	before := s.Catalog().Version()
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "CREATE TABLE stage5_duplikat (id INT PRIMARY KEY)")
	_, err := s.ExecuteSQL(ctx, "CREATE TABLE stage5_duplikat (id INT PRIMARY KEY)", Postgres)
	if !errs.Is(err, "IC3004") {
		t.Fatalf("DDL duplikat = %v, mau IC3004", err)
	}
	if s.TransactionStatus() != 'E' {
		t.Fatalf("status = %c, mau E", s.TransactionStatus())
	}
	mustExecSQL(t, s, "ROLLBACK")
	if got := s.Catalog().Version(); got != before {
		t.Fatalf("versi katalog = %d setelah rollback, mau %d", got, before)
	}
	assertSQLCode(t, s, "SELECT * FROM stage5_duplikat", "IC3002")
}

func newStage5PersistentSession(t *testing.T) (*Session, *kv.DB, vfs.FS) {
	t.Helper()
	fs := vfs.NewMem()
	db, err := kv.Open("data", &kv.Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := OpenCatalog(&KVStore{DB: db})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	s, err := NewSession(catalog, &KVStore{DB: db})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	return s, db, fs
}

func TestStage5_DDLPersistenSetelahReopen(t *testing.T) {
	s, db, fs := newStage5PersistentSession(t)
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "CREATE TABLE persist_ddl (id INT PRIMARY KEY, nama TEXT)")
	mustExecSQL(t, s, "INSERT INTO persist_ddl VALUES (1, 'tetap')")
	mustExecSQL(t, s, "CREATE INDEX idx_persist_nama ON persist_ddl (nama)")
	mustExecSQL(t, s, "COMMIT")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := kv.Open("data", &kv.Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	catalog, err := OpenCatalog(&KVStore{DB: reopened})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := NewSession(catalog, &KVStore{DB: reopened})
	if err != nil {
		t.Fatal(err)
	}
	assertSingleInt(t, s2, "SELECT count(*) FROM persist_ddl", 1)
	table, ok := s2.Catalog().LookupTable(QualifiedName{"public", "persist_ddl"})
	if !ok || len(table.Indexes) != 1 {
		t.Fatalf("katalog reopen = %+v ok=%v", table, ok)
	}
}

func TestStage5_DDLRepeatableReadSetelahDML(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "BEGIN ISOLATION LEVEL REPEATABLE READ")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (70, 'tujuh puluh', 70)")
	mustExecSQL(t, s, "CREATE INDEX idx_stage5_rr ON indexed (umur)")
	mustExecSQL(t, s, "COMMIT")
	assertSingleInt(t, s, "SELECT count(*) FROM indexed WHERE id = 70", 1)
}

func TestStage5_DDLMelewatiBatasWriteSet(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	if err := s.SetTransactionLimits(txn.TransactionLimits{MaxBytes: 1}); err != nil {
		t.Fatal(err)
	}
	mustExecSQL(t, s, "BEGIN")
	_, err := s.ExecuteSQL(context.Background(), "CREATE TABLE stage5_batas (id INT PRIMARY KEY)", Postgres)
	assertErrorCode(t, err, "IC2004", "54000")
	mustExecSQL(t, s, "ROLLBACK")
	assertSQLCode(t, s, "SELECT * FROM stage5_batas", "IC3002")
}

func TestStage5_DescribeMelihatTabelStaged(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "CREATE TABLE stage5_describe (id INT PRIMARY KEY, nama TEXT)")
	stmt := mustParseOne(t, "SELECT id, nama FROM stage5_describe", Postgres)
	cols, err := s.Describe(stmt)
	if err != nil {
		t.Fatalf("Describe tabel staged: %v", err)
	}
	if len(cols) != 2 || cols[0].Name != "id" || cols[1].Name != "nama" {
		t.Fatalf("kolom = %+v", cols)
	}
	mustExecSQL(t, s, "ROLLBACK")
}

func TestStage5_DropTableMembersihkanTulisanLokal(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "CREATE TABLE drop_clean (id INT PRIMARY KEY, nama TEXT)")
	mustExecSQL(t, s, "INSERT INTO drop_clean VALUES (1, 'a')")
	mustExecSQL(t, s, "CREATE INDEX idx_drop_clean_nama ON drop_clean (nama)")

	s.mu.Lock()
	var tableID uint64
	var indexIDs []uint64
	for _, tb := range s.txn.ddlState.tables {
		if len(tb.Name) == 2 && tb.Name[1] == "drop_clean" {
			tableID = tb.ID
			for _, idx := range tb.Indexes {
				indexIDs = append(indexIDs, idx.ID)
			}
		}
	}
	s.mu.Unlock()
	if tableID == 0 || len(indexIDs) == 0 {
		t.Fatal("objek drop_clean tidak ditemukan di katalog staged")
	}

	mustExecSQL(t, s, "DROP TABLE drop_clean")
	mustExecSQL(t, s, "COMMIT")

	store := &KVStore{DB: db}
	rowPrefix, err := EncodeTablePrefix(tableID)
	if err != nil {
		t.Fatal(err)
	}
	countPrefix := func(prefix []byte) int {
		count := 0
		if err := store.ScanPrefix(ctx, prefix, func(_, _ []byte) (bool, error) {
			count++
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if got := countPrefix(rowPrefix); got != 0 {
		t.Fatalf("kunci baris lokal drop table = %d, mau 0", got)
	}
	for _, id := range indexIDs {
		prefix, err := EncodeIndexPrefix(id)
		if err != nil {
			t.Fatal(err)
		}
		if got := countPrefix(prefix); got != 0 {
			t.Fatalf("kunci indeks lokal %d = %d, mau 0", id, got)
		}
	}
}
