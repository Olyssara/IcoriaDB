package sql

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

func newSecondSession(t *testing.T, base *Session) *Session {
	t.Helper()
	s, err := NewSession(base.Catalog(), base.Store())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestTransaction_parserSintaks(t *testing.T) {
	cases := []struct {
		src  string
		want string
	}{
		{"BEGIN", "BEGIN"},
		{"BEGIN WORK", "BEGIN"},
		{"START TRANSACTION", "START TRANSACTION"},
		{"START TRANSACTION ISOLATION LEVEL READ COMMITTED, READ ONLY", "START TRANSACTION"},
		{"BEGIN ISOLATION LEVEL REPEATABLE READ READ WRITE", "BEGIN"},
		{"BEGIN ISOLATION LEVEL READ UNCOMMITTED", "BEGIN"},
		{"COMMIT", "COMMIT"},
		{"END", "COMMIT"},
		{"COMMIT WORK", "COMMIT"},
		{"ROLLBACK", "ROLLBACK"},
		{"ABORT", "ROLLBACK"},
		{"SET TRANSACTION ISOLATION LEVEL REPEATABLE READ", "SET"},
		{"SET TRANSACTION READ ONLY", "SET"},
		{"SHOW transaction_isolation", "SHOW"},
	}
	for _, tc := range cases {
		stmts := mustParse(t, tc.src, Postgres)
		if len(stmts) != 1 {
			t.Fatalf("%q: %d pernyataan", tc.src, len(stmts))
		}
		if err := checkParserStatement(stmts[0]); err != nil {
			t.Fatalf("%q: %v", tc.src, err)
		}
		var got string
		switch st := stmts[0].(type) {
		case *BeginStmt:
			if st.Start {
				got = "START TRANSACTION"
			} else {
				got = "BEGIN"
			}
		case *CommitStmt:
			got = "COMMIT"
		case *RollbackStmt:
			got = "ROLLBACK"
		case *SetTransactionStmt:
			got = "SET"
		case *ConfigStmt:
			if st.Show {
				got = "SHOW"
			} else {
				got = "SET"
			}
		default:
			got = "lain"
		}
		if got != tc.want {
			t.Fatalf("%q: jenis %s, mau %s", tc.src, got, tc.want)
		}
	}

	begin := mustParseOne(t, "BEGIN ISOLATION LEVEL REPEATABLE READ, READ ONLY", Postgres).(*BeginStmt)
	if begin.Mode.Isolation != IsolationRepeatableRead || !begin.Mode.IsolationSet || !begin.Mode.ReadOnly || !begin.Mode.ReadOnlySet {
		t.Fatalf("mode BEGIN = %+v", begin.Mode)
	}
	bad := []string{
		"BEGIN ISOLATION LEVEL",
		"BEGIN ISOLATION LEVEL READ",
		"BEGIN ISOLATION LEVEL READ COMMITTED, READ",
		"START TRANSACTION ISOLATION LEVEL SERIALIZABLE, READ",
		"SET TRANSACTION",
		"SET TRANSACTION ISOLATION LEVEL READ REPEATABLE",
		"SHOW",
		"BEGIN READ COMMITTED",
		"SAVEPOINT",
	}
	for _, src := range bad {
		if _, err := Parse(src, Postgres); err == nil {
			t.Fatalf("Parse(%q) seharusnya gagal", src)
		}
	}
}

func TestTransaction_commitRollbackDML(t *testing.T) {
	s1, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	s2 := newSecondSession(t, s1)

	if got := s1.TransactionStatus(); got != 'I' {
		t.Fatalf("status awal = %c", got)
	}
	res := mustExecSQL(t, s1, "BEGIN")
	if res.CommandTag != "BEGIN" || s1.TransactionStatus() != 'T' {
		t.Fatalf("BEGIN tag=%q status=%c", res.CommandTag, s1.TransactionStatus())
	}
	mustExecSQL(t, s1, "INSERT INTO indexed VALUES (1, 'a', 10)")
	assertSingleInt(t, s1, "SELECT count(*) FROM indexed WHERE id = 1", 1)
	assertSingleInt(t, s2, "SELECT count(*) FROM indexed WHERE id = 1", 0)
	res = mustExecSQL(t, s1, "COMMIT")
	if res.CommandTag != "COMMIT" || s1.TransactionStatus() != 'I' {
		t.Fatalf("COMMIT tag=%q status=%c", res.CommandTag, s1.TransactionStatus())
	}
	assertSingleInt(t, s2, "SELECT umur FROM indexed WHERE id = 1", 10)

	mustExecSQL(t, s1, "BEGIN")
	mustExecSQL(t, s1, "UPDATE indexed SET umur = 99 WHERE id = 1")
	mustExecSQL(t, s1, "DELETE FROM indexed WHERE id = 1")
	assertSingleInt(t, s1, "SELECT count(*) FROM indexed WHERE id = 1", 0)
	res = mustExecSQL(t, s1, "ROLLBACK")
	if res.CommandTag != "ROLLBACK" || s1.TransactionStatus() != 'I' {
		t.Fatalf("ROLLBACK tag=%q status=%c", res.CommandTag, s1.TransactionStatus())
	}
	assertSingleInt(t, s2, "SELECT umur FROM indexed WHERE id = 1", 10)
}

func TestTransaction_statusGagalDanCommitRollback(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (1, 'a', 1)")
	if _, err := s.ExecuteSQL(context.Background(), "INSERT INTO indexed VALUES (1, 'duplikat', 2)", Postgres); !errs.Is(err, "IC3005") {
		t.Fatalf("error duplikat = %v", err)
	}
	if s.TransactionStatus() != 'E' {
		t.Fatalf("status = %c, mau E", s.TransactionStatus())
	}
	if _, err := s.ExecuteSQL(context.Background(), "SELECT 1", Postgres); !errs.Is(err, "IC2011") {
		t.Fatalf("SELECT pada status E = %v, mau IC2011", err)
	}
	var ie *errs.Error
	err := execErr(s, "SELECT 1")
	if !errors.As(err, &ie) || ie.SQLState != "25P02" {
		t.Fatalf("SQLSTATE = %v, mau 25P02", err)
	}
	// COMMIT saat E melakukan rollback dan membalas tag ROLLBACK.
	res, err := s.ExecuteSQL(context.Background(), "COMMIT", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if res.CommandTag != "ROLLBACK" || s.TransactionStatus() != 'I' {
		t.Fatalf("COMMIT saat E tag=%q status=%c", res.CommandTag, s.TransactionStatus())
	}
	assertSingleInt(t, s, "SELECT count(*) FROM indexed", 0)

	// ROLLBACK dan ABORT saat E memulihkan sesi.
	for _, end := range []string{"ROLLBACK", "ABORT"} {
		mustExecSQL(t, s, "BEGIN")
		mustExecSQL(t, s, "INSERT INTO indexed VALUES (2, 'b', 2)")
		assertSQLCode(t, s, "INSERT INTO indexed VALUES (2, 'c', 3)", "IC3005")
		if s.TransactionStatus() != 'E' {
			t.Fatalf("%s: status = %c", end, s.TransactionStatus())
		}
		res := mustExecSQL(t, s, end)
		if res.CommandTag != "ROLLBACK" || s.TransactionStatus() != 'I' {
			t.Fatalf("%s tag=%q status=%c", end, res.CommandTag, s.TransactionStatus())
		}
		assertSingleInt(t, s, "SELECT count(*) FROM indexed", 0)
	}
}

func TestTransaction_peringatanBeginCommitRollback(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	for _, src := range []string{"COMMIT", "END", "ROLLBACK", "ABORT", "SET TRANSACTION READ ONLY"} {
		res, err := s.ExecuteSQL(context.Background(), src, Postgres)
		if err != nil {
			t.Fatalf("%q di luar transaksi error: %v", src, err)
		}
		if len(res.Notices) != 1 || res.Notices[0].Code != "25P01" || res.Notices[0].Severity != "WARNING" {
			t.Fatalf("%q notices = %+v", src, res.Notices)
		}
		if s.TransactionStatus() != 'I' {
			t.Fatalf("%q status = %c", src, s.TransactionStatus())
		}
	}

	mustExecSQL(t, s, "BEGIN")
	res, err := s.ExecuteSQL(context.Background(), "BEGIN", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Notices) != 1 || res.Notices[0].Code != "25001" || res.CommandTag != "BEGIN" {
		t.Fatalf("BEGIN kedua tag=%q notices=%+v", res.CommandTag, res.Notices)
	}
	if s.TransactionStatus() != 'T' {
		t.Fatalf("status = %c, mau T", s.TransactionStatus())
	}
	mustExecSQL(t, s, "ROLLBACK")
}

func TestTransaction_levelIsolasiDanReadOnly(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	// Default READ COMMITTED.
	mustExecSQL(t, s, "BEGIN")
	assertQueryRows(t, s, "SHOW transaction_isolation", []string{"transaction_isolation"}, [][]string{{"read committed"}})
	mustExecSQL(t, s, "ROLLBACK")

	// REPEATABLE READ lalu SET TRANSACTION READ ONLY sebelum pernyataan.
	mustExecSQL(t, s, "BEGIN ISOLATION LEVEL REPEATABLE READ")
	assertQueryRows(t, s, "SHOW transaction_isolation", []string{"transaction_isolation"}, [][]string{{"repeatable read"}})
	mustExecSQL(t, s, "SET TRANSACTION READ ONLY")
	assertSQLCode(t, s, "INSERT INTO indexed VALUES (1, 'a', 1)", "IC2006")
	if s.TransactionStatus() != 'E' {
		t.Fatalf("status setelah DML read-only = %c, mau E", s.TransactionStatus())
	}
	mustExecSQL(t, s, "ROLLBACK")

	// SET TRANSACTION setelah pernyataan pertama ditolak.
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "SELECT 1")
	assertSQLCode(t, s, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ", "IC2010")
	if s.TransactionStatus() != 'E' {
		t.Fatalf("status setelah SET TRANSACTION terlambat = %c", s.TransactionStatus())
	}
	mustExecSQL(t, s, "ROLLBACK")

	// READ UNCOMMITTED diperlakukan sebagai READ COMMITTED.
	mustExecSQL(t, s, "BEGIN ISOLATION LEVEL READ UNCOMMITTED")
	assertQueryRows(t, s, "SHOW transaction_isolation", []string{"transaction_isolation"}, [][]string{{"read committed"}})
	mustExecSQL(t, s, "ROLLBACK")

	// SERIALIZABLE ditolak 0A000 sampai tahap 6.
	_, err := s.ExecuteSQL(context.Background(), "BEGIN ISOLATION LEVEL SERIALIZABLE", Postgres)
	if !errs.Is(err, "IC3012") {
		t.Fatalf("BEGIN SERIALIZABLE = %v, mau IC3012", err)
	}
	var ie *errs.Error
	if !errors.As(err, &ie) || ie.SQLState != "0A000" {
		t.Fatalf("SQLSTATE SERIALIZABLE = %v", err)
	}
	if s.TransactionStatus() != 'I' {
		t.Fatalf("status setelah SERIALIZABLE ditolak = %c", s.TransactionStatus())
	}
}

func TestTransaction_setDibatalkanRollback(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "SET application_name TO 'awal'")
	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "SET application_name TO 'dalam-transaksi'")
	assertQueryRows(t, s, "SHOW application_name", []string{"application_name"}, [][]string{{"dalam-transaksi"}})
	mustExecSQL(t, s, "ROLLBACK")
	assertQueryRows(t, s, "SHOW application_name", []string{"application_name"}, [][]string{{"awal"}})

	mustExecSQL(t, s, "BEGIN")
	mustExecSQL(t, s, "SET application_name TO 'commit'")
	mustExecSQL(t, s, "COMMIT")
	assertQueryRows(t, s, "SHOW application_name", []string{"application_name"}, [][]string{{"commit"}})
}

func TestTransaction_ddlDalamTransaksiEksplisitDitolak(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "BEGIN")
	_, err := s.ExecuteSQL(context.Background(), "CREATE TABLE ditunda (id INT)", Postgres)
	if !errs.Is(err, "IC3012") {
		t.Fatalf("CREATE TABLE dalam transaksi = %v, mau IC3012", err)
	}
	if s.TransactionStatus() != 'E' {
		t.Fatalf("status = %c, mau E", s.TransactionStatus())
	}
	mustExecSQL(t, s, "ROLLBACK")
	mustExecSQL(t, s, "CREATE TABLE ditunda (id INT)")
}

func TestTransaction_repeatableReadVsReadCommitted(t *testing.T) {
	s1, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	s2 := newSecondSession(t, s1)
	mustExecSQL(t, s1, "INSERT INTO indexed VALUES (1, 'a', 1)")

	mustExecSQL(t, s1, "BEGIN ISOLATION LEVEL REPEATABLE READ")
	assertSingleInt(t, s1, "SELECT umur FROM indexed WHERE id = 1", 1)
	mustExecSQL(t, s2, "UPDATE indexed SET umur = 2 WHERE id = 1")
	assertSingleInt(t, s1, "SELECT umur FROM indexed WHERE id = 1", 1)
	mustExecSQL(t, s2, "UPDATE indexed SET umur = 3 WHERE id = 1")
	assertSingleInt(t, s1, "SELECT umur FROM indexed WHERE id = 1", 1)
	// Menulis baris yang diubah setelah snapshot gagal 40001.
	if err := execErr(s1, "UPDATE indexed SET umur = 4 WHERE id = 1"); !errs.Is(err, "IC2001") {
		t.Fatalf("UPDATE RR setelah commit lain = %v, mau IC2001", err)
	}
	if s1.TransactionStatus() != 'E' {
		t.Fatalf("status RR = %c", s1.TransactionStatus())
	}
	mustExecSQL(t, s1, "ROLLBACK")
	assertSingleInt(t, s1, "SELECT umur FROM indexed WHERE id = 1", 3)

	// READ COMMITTED melihat commit terbaru per pernyataan.
	mustExecSQL(t, s1, "BEGIN")
	assertSingleInt(t, s1, "SELECT umur FROM indexed WHERE id = 1", 3)
	mustExecSQL(t, s2, "UPDATE indexed SET umur = 4 WHERE id = 1")
	assertSingleInt(t, s1, "SELECT umur FROM indexed WHERE id = 1", 4)
	mustExecSQL(t, s1, "COMMIT")
	assertSingleInt(t, s1, "SELECT umur FROM indexed WHERE id = 1", 4)
}

func TestTransaction_kunciBarisLintasKoneksi(t *testing.T) {
	s1, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	s2 := newSecondSession(t, s1)
	mustExecSQL(t, s1, "INSERT INTO indexed VALUES (1, 'a', 1)")

	mustExecSQL(t, s1, "BEGIN")
	mustExecSQL(t, s1, "UPDATE indexed SET umur = 10 WHERE id = 1")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	_, err := s2.ExecuteSQL(ctx, "UPDATE indexed SET umur = 20 WHERE id = 1", Postgres)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("UPDATE kedua saat baris terkunci = %v, mau deadline", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- execErr(s2, "UPDATE indexed SET umur = 20 WHERE id = 1")
	}()
	mustExecSQL(t, s1, "COMMIT")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("UPDATE kedua setelah commit = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("UPDATE kedua tidak selesai setelah commit")
	}
	assertSingleInt(t, s1, "SELECT umur FROM indexed WHERE id = 1", 20)
}

func TestTransaction_selectForUpdateMemakaiKunciTransaksi(t *testing.T) {
	s1, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	s2 := newSecondSession(t, s1)
	mustExecSQL(t, s1, "INSERT INTO indexed VALUES (1, 'a', 1)")
	mustExecSQL(t, s1, "INSERT INTO indexed VALUES (2, 'b', 2)")

	mustExecSQL(t, s1, "BEGIN")
	assertQueryRows(t, s1, "SELECT id FROM indexed WHERE id = 1 FOR UPDATE", []string{"id"}, [][]string{{"1"}})
	mustExecSQL(t, s2, "BEGIN")
	assertSQLCode(t, s2, "SELECT id FROM indexed WHERE id = 1 FOR UPDATE NOWAIT", "IC2003")
	if s2.TransactionStatus() != 'E' {
		t.Fatalf("status s2 setelah NOWAIT = %c", s2.TransactionStatus())
	}
	mustExecSQL(t, s2, "ROLLBACK")
	// Pemegang SHARE masih kompatibel dengan SHARE.
	assertQueryRows(t, s1, "SELECT id FROM indexed WHERE id = 2 FOR SHARE", []string{"id"}, [][]string{{"2"}})
	mustExecSQL(t, s2, "BEGIN")
	assertQueryRows(t, s2, "SELECT id FROM indexed WHERE id = 2 FOR SHARE", []string{"id"}, [][]string{{"2"}})
	mustExecSQL(t, s2, "ROLLBACK")
	mustExecSQL(t, s1, "ROLLBACK")

	// Kunci dilepas setelah rollback.
	mustExecSQL(t, s1, "BEGIN")
	mustExecSQL(t, s2, "BEGIN")
	assertQueryRows(t, s2, "SELECT id FROM indexed WHERE id = 1 FOR UPDATE NOWAIT", []string{"id"}, [][]string{{"1"}})
	mustExecSQL(t, s2, "COMMIT")
	mustExecSQL(t, s1, "COMMIT")
}

func TestTransaction_implicitAPICommitRollback(t *testing.T) {
	s1, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	s2 := newSecondSession(t, s1)

	if err := s1.BeginImplicit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !s1.ImplicitTransaction() || s1.TransactionStatus() != 'T' {
		t.Fatalf("status implisit = %c", s1.TransactionStatus())
	}
	mustExecSQL(t, s1, "INSERT INTO indexed VALUES (1, 'a', 1)")
	if err := s1.FinishImplicit(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if s1.InTransaction() {
		t.Fatal("transaksi implisit masih aktif setelah rollback")
	}
	assertSingleInt(t, s2, "SELECT count(*) FROM indexed WHERE id = 1", 0)

	if err := s1.BeginImplicit(context.Background()); err != nil {
		t.Fatal(err)
	}
	mustExecSQL(t, s1, "INSERT INTO indexed VALUES (1, 'a', 1)")
	if err := s1.FinishImplicit(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	assertSingleInt(t, s2, "SELECT umur FROM indexed WHERE id = 1", 1)

	// Error menandai status E; FinishImplicit(true) melakukan rollback.
	if err := s1.BeginImplicit(context.Background()); err != nil {
		t.Fatal(err)
	}
	mustExecSQL(t, s1, "INSERT INTO indexed VALUES (2, 'b', 2)")
	assertSQLCode(t, s1, "INSERT INTO indexed VALUES (2, 'c', 3)", "IC3005")
	s1.MarkTransactionFailed()
	if s1.TransactionStatus() != 'E' {
		t.Fatalf("status implisit gagal = %c", s1.TransactionStatus())
	}
	if err := s1.FinishImplicit(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	assertSingleInt(t, s2, "SELECT count(*) FROM indexed WHERE id = 2", 0)
}

func TestTransaction_ddlImplisitMultiDitolak(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	if err := s.BeginImplicitMulti(context.Background()); err != nil {
		t.Fatal(err)
	}
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (1, 'a', 1)")
	if err := execErr(s, "CREATE TABLE ditolak_multi (id INT)"); !errs.Is(err, "IC3012") {
		t.Fatalf("DDL implicit multi = %v, mau IC3012", err)
	}
	if s.TransactionStatus() != 'E' {
		t.Fatalf("status = %c, mau E", s.TransactionStatus())
	}
	s.AbortImplicit()
	assertSingleInt(t, s, "SELECT count(*) FROM indexed WHERE id = 1", 0)
}

func TestTransaction_readOnlyMenolakCopyDanDml(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "BEGIN READ ONLY")
	if err := execErr(s, "INSERT INTO indexed VALUES (1, 'a', 1)"); !errs.Is(err, "IC2006") {
		t.Fatalf("INSERT read-only = %v", err)
	}
	if s.TransactionStatus() != 'E' {
		t.Fatalf("status = %c", s.TransactionStatus())
	}
	mustExecSQL(t, s, "ROLLBACK")

	mustExecSQL(t, s, "BEGIN READ ONLY")
	stmt := mustParseOne(t, "COPY indexed (id, nama, umur) FROM STDIN", Postgres).(*CopyStmt)
	if _, err := s.CopyFrom(context.Background(), stmt, []byte("1\ta\t1\n")); !errs.Is(err, "IC2006") {
		t.Fatalf("COPY read-only = %v, mau IC2006", err)
	}
	if s.TransactionStatus() != 'E' {
		t.Fatalf("status COPY read-only = %c", s.TransactionStatus())
	}
	mustExecSQL(t, s, "ROLLBACK")
}

func TestTransaction_copyDalamTransaksi(t *testing.T) {
	s1, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	s2 := newSecondSession(t, s1)
	stmt := mustParseOne(t, "COPY indexed (id, nama, umur) FROM STDIN", Postgres).(*CopyStmt)

	mustExecSQL(t, s1, "BEGIN")
	if _, err := s1.CopyFrom(context.Background(), stmt, []byte("1\ta\t10\n2\tb\t20\n")); err != nil {
		t.Fatal(err)
	}
	assertSingleInt(t, s1, "SELECT count(*) FROM indexed", 2)
	assertSingleInt(t, s2, "SELECT count(*) FROM indexed", 0)
	mustExecSQL(t, s1, "ROLLBACK")
	assertSingleInt(t, s2, "SELECT count(*) FROM indexed", 0)

	mustExecSQL(t, s1, "BEGIN")
	if _, err := s1.CopyFrom(context.Background(), stmt, []byte("1\ta\t10\n")); err != nil {
		t.Fatal(err)
	}
	mustExecSQL(t, s1, "COMMIT")
	assertSingleInt(t, s2, "SELECT count(*) FROM indexed", 1)
}

func TestTransaction_ddlImplisitDitundaSampaiCommit(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()

	if err := s.BeginImplicit(context.Background()); err != nil {
		t.Fatal(err)
	}
	mustExecSQL(t, s, "CREATE TABLE tunda_ddl (id INT)")
	if err := s.FinishImplicit(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	assertSQLCode(t, s, "SELECT count(*) FROM tunda_ddl", "IC3002")

	if err := s.BeginImplicit(context.Background()); err != nil {
		t.Fatal(err)
	}
	mustExecSQL(t, s, "CREATE TABLE tunda_ddl (id INT)")
	if err := s.FinishImplicit(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	assertSingleInt(t, s, "SELECT count(*) FROM tunda_ddl", 0)

	if err := s.BeginImplicit(context.Background()); err != nil {
		t.Fatal(err)
	}
	mustExecSQL(t, s, "CREATE TABLE tunda_gagal (id INT)")
	if err := execErr(s, "INSERT INTO tunda_gagal (id) VALUES (1)"); !errs.Is(err, "IC3012") {
		t.Fatalf("pernyataan setelah DDL = %v, mau IC3012", err)
	}
	s.MarkTransactionFailed()
	if err := s.FinishImplicit(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	assertSQLCode(t, s, "SELECT count(*) FROM tunda_gagal", "IC3002")
}
