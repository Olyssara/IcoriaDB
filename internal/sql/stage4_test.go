package sql

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/txn"
)

type fakeSQLClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeSQLClock() *fakeSQLClock {
	return &fakeSQLClock{t: time.Unix(1_700_000_000, 0).UTC()}
}

func (c *fakeSQLClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeSQLClock) Since(t time.Time) time.Duration { return c.Now().Sub(t) }

func (c *fakeSQLClock) Sleep(d time.Duration) { c.Advance(d) }

func (c *fakeSQLClock) After(d time.Duration) <-chan time.Time {
	c.Advance(d)
	ch := make(chan time.Time, 1)
	ch <- c.Now()
	close(ch)
	return ch
}

func (c *fakeSQLClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func assertErrorCode(t *testing.T, err error, code, state string) {
	t.Helper()
	if !errs.Is(err, code) {
		t.Fatalf("error = %v, mau %s", err, code)
	}
	var ie *errs.Error
	if !errors.As(err, &ie) || ie.SQLState != state {
		t.Fatalf("SQLSTATE error = %v, mau %s", err, state)
	}
}

func TestSavepoint_dasarRollbackRelease(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	for _, src := range []string{"SAVEPOINT s1", "ROLLBACK TO SAVEPOINT s1", "RELEASE SAVEPOINT s1", "RELEASE s1"} {
		_, err := s.ExecuteSQL(ctx, src, Postgres)
		assertErrorCode(t, err, "IC2009", "25P01")
		if s.TransactionStatus() != 'I' {
			t.Fatalf("%q di luar transaksi mengubah status = %c", src, s.TransactionStatus())
		}
	}

	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (1, 'a', 1)")
	res := mustExecSQL(t, s, "SAVEPOINT s1")
	if res.CommandTag != "SAVEPOINT" {
		t.Fatalf("tag SAVEPOINT = %q", res.CommandTag)
	}
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (2, 'b', 2)")
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 2)
	res = mustExecSQL(t, s, "ROLLBACK TO SAVEPOINT s1")
	if res.CommandTag != "ROLLBACK" {
		t.Fatalf("tag ROLLBACK TO = %q", res.CommandTag)
	}
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 1)
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (3, 'c', 3)")
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 2)

	// RELEASE menghapus savepoint bernama dan seluruh savepoint sesudahnya.
	mustExecSQL(t, s, "SAVEPOINT s2")
	mustExecSQL(t, s, "SAVEPOINT s3")
	res = mustExecSQL(t, s, "RELEASE SAVEPOINT s2")
	if res.CommandTag != "RELEASE" {
		t.Fatalf("tag RELEASE = %q", res.CommandTag)
	}
	_, err := s.ExecuteSQL(ctx, "ROLLBACK TO SAVEPOINT s3", Postgres)
	assertErrorCode(t, err, "IC2012", "3B001")
	if s.TransactionStatus() != 'E' {
		t.Fatalf("status setelah savepoint hilang = %c, mau E", s.TransactionStatus())
	}
	mustExecSQL(t, s, "ROLLBACK")
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 0)
}

func TestSavepoint_namaTidakDitemukan(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "SAVEPOINT ada")

	_, err := s.ExecuteSQL(ctx, "RELEASE SAVEPOINT hilang", Postgres)
	assertErrorCode(t, err, "IC2012", "3B001")
	if s.TransactionStatus() != 'E' {
		t.Fatalf("RELEASE savepoint hilang status = %c, mau E", s.TransactionStatus())
	}

	_, err = s.ExecuteSQL(ctx, "ROLLBACK TO SAVEPOINT hilang", Postgres)
	assertErrorCode(t, err, "IC2012", "3B001")
	if s.TransactionStatus() != 'E' {
		t.Fatalf("ROLLBACK TO savepoint hilang status = %c, mau E", s.TransactionStatus())
	}
	mustExecSQL(t, s, "ROLLBACK")
}

func TestSavepoint_ddlImplisitSetelahSavepointDitolak(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	if err := s.BeginImplicit(ctx); err != nil {
		t.Fatal(err)
	}
	mustExecSQL(t, s, "SAVEPOINT s")
	_, err := s.ExecuteSQL(ctx, "CREATE TABLE sp_ddl (id INT PRIMARY KEY)", Postgres)
	assertErrorCode(t, err, "IC3012", "0A000")
	s.AbortImplicit()
	assertSQLCode(t, s, "SELECT * FROM sp_ddl", "IC3002")
}

func TestSavepoint_namaGandaLIFO(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (1, 'a', 1)")
	mustExecSQL(t, s, "SAVEPOINT a")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (2, 'b', 2)")
	mustExecSQL(t, s, "SAVEPOINT a")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (3, 'c', 3)")
	mustExecSQL(t, s, "ROLLBACK TO a")
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 2)
	mustExecSQL(t, s, "RELEASE a")
	mustExecSQL(t, s, "ROLLBACK TO a")
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 1)
	mustExecSQL(t, s, "COMMIT")
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 1)
}

func TestSavepoint_statusEDanSetDipulihkan(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	mustExecSQL(t, s, "SET application_name TO 'awal'")
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (1, 'a', 1)")
	mustExecSQL(t, s, "SET application_name TO 'dalam'")
	mustExecSQL(t, s, "SAVEPOINT s")
	mustExecSQL(t, s, "SET application_name TO 'setelah'")
	assertSQLCode(t, s, "INSERT INTO indexed VALUES (1, 'duplikat', 2)", "IC3005")
	if s.TransactionStatus() != 'E' {
		t.Fatalf("status = %c, mau E", s.TransactionStatus())
	}
	if _, err := s.ExecuteSQL(ctx, "INSERT INTO indexed VALUES (3, 'c', 3)", Postgres); !errs.Is(err, "IC2011") {
		t.Fatalf("INSERT pada E = %v, mau IC2011", err)
	}
	res, err := s.ExecuteSQL(ctx, "ROLLBACK TO SAVEPOINT s", Postgres)
	if err != nil {
		t.Fatalf("ROLLBACK TO saat E = %v", err)
	}
	if res.CommandTag != "ROLLBACK" || s.TransactionStatus() != 'T' {
		t.Fatalf("ROLLBACK TO tag=%q status=%c", res.CommandTag, s.TransactionStatus())
	}
	assertQueryRows(t, s, "SHOW application_name", []string{"application_name"}, [][]string{{"dalam"}})
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 1)
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (2, 'b', 2)")
	mustExecSQL(t, s, "COMMIT")
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 2)
	assertQueryRows(t, s, "SHOW application_name", []string{"application_name"}, [][]string{{"dalam"}})
}

func TestTxnLimits_writeSetMaksimum(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	if s.batchCap <= 0 {
		t.Fatalf("batchCap default = %d, mau > 0", s.batchCap)
	}
	if got := s.effectiveMaxBytes(1 << 30); got != s.batchCap {
		t.Fatalf("effectiveMaxBytes = %d, mau min kapasitas batch %d", got, s.batchCap)
	}
	if err := s.SetTransactionLimits(txn.TransactionLimits{MaxWrites: 2, MaxBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (1, 'a', 1)")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (2, 'b', 2)")
	err := execErr(s, "INSERT INTO indexed VALUES (3, 'c', 3)")
	assertErrorCode(t, err, "IC2004", "54000")
	if s.TransactionStatus() != 'E' {
		t.Fatalf("status setelah batas = %c, mau E", s.TransactionStatus())
	}
	mustExecSQL(t, s, "ROLLBACK")
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 0)

	// Savepoint memulihkan ukuran write set sehingga kunci dapat dipakai lagi.
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (1, 'a', 1)")
	mustExecSQL(t, s, "SAVEPOINT s")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (2, 'b', 2)")
	assertSQLCode(t, s, "INSERT INTO indexed VALUES (3, 'c', 3)", "IC2004")
	mustExecSQL(t, s, "ROLLBACK TO SAVEPOINT s")
	if s.TransactionStatus() != 'T' {
		t.Fatalf("status setelah ROLLBACK TO = %c", s.TransactionStatus())
	}
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (3, 'c', 3)")
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 2)
	mustExecSQL(t, s, "COMMIT")
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 2)
}

func TestTxnLimits_batchEngineDanByte(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	// Batas byte sangat kecil menolak pernyataan sebelum COMMIT.
	if err := s.SetTransactionLimits(txn.TransactionLimits{MaxBytes: 1}); err != nil {
		t.Fatal(err)
	}
	assertSQLCode(t, s, "INSERT INTO indexed VALUES (1, 'a', 1)", "IC2004")
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 0)

	// Kapasitas batch engine menjadi batas efektif saat MaxBytes nol.
	s.batchCap = 1
	if err := s.SetTransactionLimits(txn.TransactionLimits{}); err != nil {
		t.Fatal(err)
	}
	s.batchCap = 1
	assertSQLCode(t, s, "INSERT INTO indexed VALUES (1, 'a', 1)", "IC2004")
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 0)
}

func TestTxnLimits_idleDanMaxAge(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	s2 := newSecondSession(t, s)
	clk := newFakeSQLClock()
	cfg := DefaultSessionTxnConfig()
	cfg.Clock = clk
	cfg.IdleTimeout = 2 * time.Minute
	cfg.Limits.MaxAge = 10 * time.Minute
	if err := s.SetTransactionConfig(cfg); err != nil {
		t.Fatal(err)
	}

	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (1, 'a', 1)")
	clk.Advance(2 * time.Minute)
	err := execErr(s, "SELECT 1")
	assertErrorCode(t, err, "IC4003", "25P03")
	if s.TransactionStatus() != 'I' {
		t.Fatalf("status setelah idle timeout = %c", s.TransactionStatus())
	}
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 0)
	// Kunci dan snapshot sudah dilepas.
	mustExecSQL(t, s2, "INSERT INTO indexed VALUES (1, 'a', 1)")

	// max_txn_age tanpa idle timeout.
	cfg.IdleTimeout = 0
	cfg.Limits.MaxAge = 10 * time.Minute
	if err := s.SetTransactionConfig(cfg); err != nil {
		t.Fatal(err)
	}
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (2, 'b', 2)")
	clk.Advance(9 * time.Minute)
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 2)
	// Pernyataan yang masih aktif memperbarui aktivitasnya sendiri sehingga
	// waktu eksekusi tidak dihitung sebagai idle.
	clk.Advance(30 * time.Second)
	s.mu.Lock()
	s.touchTransactionActivityLocked()
	s.mu.Unlock()
	if err := s.ExpireTransactionIfTimedOut(clk.Now()); err != nil {
		t.Fatalf("pernyataan aktif dianggap idle: %v", err)
	}
	clk.Advance(2 * time.Minute)
	err = execErr(s, "SELECT 1")
	assertErrorCode(t, err, "IC2005", "25006")
	if s.TransactionStatus() != 'I' {
		t.Fatalf("status setelah max age = %c", s.TransactionStatus())
	}
	assertSingleInt(t, s2, "SELECT count(*) FROM indexed", 1)
}

func TestTxnLimits_pengawasAktifMelepasKunci(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	s2 := newSecondSession(t, s)
	clk := newFakeSQLClock()
	cfg := DefaultSessionTxnConfig()
	cfg.Clock = clk
	cfg.IdleTimeout = time.Minute
	cfg.Limits.MaxAge = 10 * time.Minute
	if err := s.SetTransactionConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.ExpireTransactionIfTimedOut(clk.Now()); err != nil {
		t.Fatalf("tanpa transaksi error = %v", err)
	}
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (1, 'a', 1)")
	if err := s.ExpireTransactionIfTimedOut(clk.Now()); err != nil {
		t.Fatalf("belum timeout error = %v", err)
	}
	clk.Advance(time.Minute)
	s.mu.Lock()
	s.touchTransactionActivityLocked()
	s.mu.Unlock()
	if err := s.ExpireTransactionIfTimedOut(clk.Now()); err != nil {
		t.Fatalf("aktivitas pernyataan harus menunda idle timeout: %v", err)
	}
	clk.Advance(time.Minute)
	err := s.ExpireTransactionIfTimedOut(clk.Now())
	assertErrorCode(t, err, "IC4003", "25P03")
	if s.TransactionStatus() != 'I' {
		t.Fatalf("status setelah pengawas = %c", s.TransactionStatus())
	}
	fatal := s.ConsumeFatalError()
	assertErrorCode(t, fatal, "IC4003", "25P03")
	if s.ConsumeFatalError() != nil {
		t.Fatal("fatal error harus dihapus setelah dikonsumsi")
	}
	// Locks dilepas oleh pengawas: sesi kedua dapat memakai PK yang sama.
	mustExecSQL(t, s2, "INSERT INTO indexed VALUES (1, 'a', 1)")
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 1)
}

func TestTxnLimits_konfigurasiTidakValid(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	bad := []SessionTxnConfig{
		{Limits: txn.TransactionLimits{MaxAge: -time.Second}},
		{Limits: txn.TransactionLimits{MaxWrites: -1}},
		{Limits: txn.TransactionLimits{MaxBytes: -1}},
		{IdleTimeout: -time.Second},
	}
	for i, cfg := range bad {
		if err := s.SetTransactionConfig(cfg); !errs.Is(err, "IC2004") {
			t.Fatalf("kasus %d error = %v, mau IC2004", i, err)
		}
	}
	_ = ctx
}
