package sql

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/txn"
)

// runConcurrentSessions menjalankan fn serentak, masing-masing pada Session
// sendiri yang berbagi katalog dan store seperti koneksi server.
func runConcurrentSessions(t *testing.T, base *Session, n int, fn func(s *Session, i int) error) []error {
	t.Helper()
	sessions := make([]*Session, n)
	for i := range sessions {
		s, err := NewSession(base.Catalog(), base.Store())
		if err != nil {
			t.Fatal(err)
		}
		sessions[i] = s
	}
	results := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, s := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i] = fn(s, i)
		}()
	}
	close(start)
	wg.Wait()
	return results
}

func execErr(s *Session, src string) error {
	_, err := s.ExecuteSQL(context.Background(), src, Postgres)
	return err
}

func assertSingleInt(t *testing.T, s *Session, src string, want int64) {
	t.Helper()
	res := mustExecSQL(t, s, src)
	if len(res.Rows) != 1 || len(res.Rows[0]) != 1 {
		t.Fatalf("%s: bentuk hasil %v", src, res.Rows)
	}
	if got := res.Rows[0][0].Int; got != want {
		t.Fatalf("%s = %d, mau %d", src, got, want)
	}
}

func TestConcurrency_updateIncrement_tanpaLostUpdate(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "INSERT INTO indexed VALUES (1, 'a', 0)")
	const workers, loops = 8, 25
	for _, err := range runConcurrentSessions(t, s, workers, func(s *Session, _ int) error {
		for range loops {
			if err := execErr(s, "UPDATE indexed SET umur = umur + 1 WHERE id = 1"); err != nil {
				return err
			}
		}
		return nil
	}) {
		if err != nil {
			t.Fatal(err)
		}
	}
	assertSingleInt(t, s, "SELECT umur FROM indexed WHERE id = 1", workers*loops)
}

func TestConcurrency_insertKunciSama_hanyaSatuSukses(t *testing.T) {
	copyStmt := func(t *testing.T) *CopyStmt {
		t.Helper()
		stmts, err := Parse("COPY swap FROM STDIN", Postgres)
		if err != nil {
			t.Fatal(err)
		}
		return stmts[0].(*CopyStmt)
	}
	tests := []struct {
		name string
		fn   func(t *testing.T) func(s *Session, i int) error
	}{
		{"primary key", func(*testing.T) func(*Session, int) error {
			return func(s *Session, i int) error {
				return execErr(s, fmt.Sprintf("INSERT INTO swap VALUES (1, 'x', %d)", i))
			}
		}},
		{"unique", func(*testing.T) func(*Session, int) error {
			return func(s *Session, i int) error {
				return execErr(s, fmt.Sprintf("INSERT INTO swap VALUES (%d, 'x', 7)", i))
			}
		}},
		{"copy dan insert", func(t *testing.T) func(*Session, int) error {
			stmt := copyStmt(t)
			return func(s *Session, i int) error {
				if i%2 == 0 {
					return execErr(s, fmt.Sprintf("INSERT INTO swap VALUES (%d, 'x', 7)", i))
				}
				_, err := s.CopyFrom(context.Background(), stmt, fmt.Appendf(nil, "%d\tx\t7\n", i))
				return err
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, db := newDMLTestSession(t)
			defer func() { _ = db.Close() }()
			ok := 0
			for _, err := range runConcurrentSessions(t, s, 32, tt.fn(t)) {
				if err == nil {
					ok++
					continue
				}
				var coded *errs.Error
				if !errors.As(err, &coded) || coded.Code != "IC3005" {
					t.Fatalf("error = %v, mau IC3005", err)
				}
			}
			if ok != 1 {
				t.Fatalf("%d penulis sukses, mau 1", ok)
			}
			assertSingleInt(t, s, "SELECT count(*) FROM swap", 1)
		})
	}
}

func TestConcurrency_rowidTersembunyi_semuaBarisTersimpan(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	for _, err := range runConcurrentSessions(t, s, 32, func(s *Session, i int) error {
		return execErr(s, fmt.Sprintf("INSERT INTO logs VALUES ('x', %d)", i))
	}) {
		if err != nil {
			t.Fatal(err)
		}
	}
	assertSingleInt(t, s, "SELECT count(*) FROM logs", 32)
}

func TestConcurrency_hapusIndukVsInsertAnak_tanpaYatim(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	for round := range 20 {
		mustExecSQL(t, s, fmt.Sprintf("INSERT INTO kode_induk VALUES (%d, 'k%d')", round, round))
		results := runConcurrentSessions(t, s, 2, func(s *Session, i int) error {
			if i == 0 {
				return execErr(s, fmt.Sprintf("DELETE FROM kode_induk WHERE id = %d", round))
			}
			return execErr(s, fmt.Sprintf("INSERT INTO kode_anak VALUES (%d, 'k%d')", round, round))
		})
		if (results[0] == nil) == (results[1] == nil) {
			t.Fatalf("ronde %d: tepat satu harus sukses, dapat %v", round, results)
		}
	}
}

func TestConcurrency_createIndexVsInsert_indeksLengkap(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	for _, err := range runConcurrentSessions(t, s, 32, func(s *Session, i int) error {
		if i == 16 {
			return execErr(s, "CREATE INDEX idx_umur ON indexed (umur)")
		}
		return execErr(s, fmt.Sprintf("INSERT INTO indexed VALUES (%d, 'x', 9)", i))
	}) {
		if err != nil {
			t.Fatal(err)
		}
	}
	table, ok := s.Catalog().LookupTable(QualifiedName{"indexed"})
	if !ok || len(table.Indexes) != 1 {
		t.Fatalf("indeks tidak ada: %+v", table)
	}
	rows, err := s.newDMLExec(context.Background(), nil).loadRows(table)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 31 {
		t.Fatalf("%d baris, mau 31", len(rows))
	}
	for _, row := range rows {
		key, err := IndexEntryKey(table, table.Indexes[0], row.vals, row.loc)
		if err != nil {
			t.Fatal(err)
		}
		if _, found, err := s.Store().Get(key); err != nil || !found {
			t.Fatalf("entri indeks hilang untuk %v (err=%v)", row.vals, err)
		}
	}
}

func TestConcurrency_tungguTulisDibatalkan_errorTanpaMutasi(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "INSERT INTO swap VALUES (1, 'lama', 1)")
	owner := s.Catalog().newLockOwner()
	if err := s.Catalog().locks.Acquire(context.Background(), owner, tableLockKey(QualifiedName{"swap"}), txn.LockExclusive, txn.WaitBlock); err != nil {
		t.Fatal(err)
	}
	unlock := func() { s.Catalog().locks.Release(owner) }
	copyStmts, err := Parse("COPY swap FROM STDIN", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	ops := map[string]func(ctx context.Context) error{
		"copy": func(ctx context.Context) error {
			_, err := s.CopyFrom(ctx, copyStmts[0].(*CopyStmt), []byte("2\tx\t2\n"))
			return err
		},
	}
	for _, src := range []string{
		"INSERT INTO swap VALUES (2, 'x', 2)",
		"UPDATE swap SET v = 'baru'",
		"DELETE FROM swap",
		"DROP TABLE swap",
	} {
		ops[src] = func(ctx context.Context) error {
			_, err := s.ExecuteSQL(ctx, src, Postgres)
			return err
		}
	}
	for name, op := range ops {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		err := op(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: error = %v, mau deadline", name, err)
		}
	}
	// Pembaca tidak ikut antre di belakang penulis.
	assertSingleInt(t, s, "SELECT count(*) FROM swap WHERE v = 'lama'", 1)
	unlock()
	mustExecSQL(t, s, "INSERT INTO swap VALUES (2, 'x', 2)")
	assertSingleInt(t, s, "SELECT count(*) FROM swap", 2)
}
