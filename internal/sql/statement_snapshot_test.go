package sql

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

// runWhileWriting menjalankan read berulang selama write berjalan di Session
// lain, lalu mengembalikan error pertama dari masing-masing sisi.
func runWhileWriting(t *testing.T, base *Session, read, write func(s *Session, i int) error, writes int) {
	t.Helper()
	other, err := NewSession(base.Catalog(), base.Store())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	var writeErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(done)
		for i := range writes {
			if writeErr = write(other, i); writeErr != nil {
				return
			}
		}
	}()
	var readErr error
	for i := 0; readErr == nil; i++ {
		readErr = read(base, i)
		select {
		case <-done:
			wg.Wait()
			if writeErr != nil {
				t.Fatalf("penulis: %v", writeErr)
			}
			if readErr != nil {
				t.Fatalf("pembaca: %v", readErr)
			}
			return
		default:
		}
	}
	wg.Wait()
	t.Fatalf("pembaca: %v", readErr)
}

func newSnapshotTestSession(t *testing.T) *Session {
	t.Helper()
	s, db := newDMLTestSession(t)
	t.Cleanup(func() { _ = db.Close() })
	mustExecSQL(t, s, "CREATE TABLE snap (id INT PRIMARY KEY, grup INT, n INT)")
	mustExecSQL(t, s, "CREATE INDEX snap_grup ON snap (grup)")
	for i := range 20 {
		mustExecSQL(t, s, fmt.Sprintf("INSERT INTO snap VALUES (%d, 1, 0)", i))
	}
	return s
}

func countEquals(s *Session, src string, want int64) error {
	res, err := s.ExecuteSQL(context.Background(), src, Postgres)
	if err != nil {
		return err
	}
	if got := res.Rows[0][0].Int; got != want {
		return fmt.Errorf("%s = %d, mau %d", src, got, want)
	}
	return nil
}

func TestStatementSnapshot_scanIndeksSaatUpdate_konsisten(t *testing.T) {
	s := newSnapshotTestSession(t)
	runWhileWriting(t, s, func(s *Session, _ int) error {
		return countEquals(s, "SELECT count(*) FROM snap WHERE grup >= 1", 20)
	}, func(s *Session, i int) error {
		return execErr(s, fmt.Sprintf("UPDATE snap SET grup = %d", i%7+1))
	}, 150)
}

func TestStatementSnapshot_scanIndeksSaatDropIndex_konsisten(t *testing.T) {
	s := newSnapshotTestSession(t)
	runWhileWriting(t, s, func(s *Session, _ int) error {
		return countEquals(s, "SELECT count(*) FROM snap WHERE grup = 1", 20)
	}, func(s *Session, _ int) error {
		if err := execErr(s, "DROP INDEX snap_grup ON snap"); err != nil {
			return err
		}
		return execErr(s, "CREATE INDEX snap_grup ON snap (grup)")
	}, 400)
}

// TestStatementSnapshot_skemaDanData_satuTitik menyisipkan DDL dan DML di
// tengah pernyataan secara deterministik.
func TestStatementSnapshot_skemaDanData_satuTitik(t *testing.T) {
	ctx := context.Background()
	stmts, err := Parse("SELECT count(*) FROM snap WHERE grup = 1 AND n = 0", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	count := func(run *Session) (*Result, error) { return run.execSelect(ctx, stmts[0].(*SelectStmt), nil) }
	for _, change := range []string{
		"UPDATE snap SET n = 5",
		"UPDATE snap SET grup = 2",
		"DROP INDEX snap_grup ON snap",
		"DELETE FROM snap",
		"DROP TABLE snap",
	} {
		t.Run(change, func(t *testing.T) {
			s := newSnapshotTestSession(t)
			res, err := readSnapshot(s, func(run *Session) (*Result, error) {
				mustExecSQL(t, s, change)
				return count(run)
			})
			if err != nil || len(res.Rows) != 1 || res.Rows[0][0].Int != 20 {
				t.Fatalf("hasil = %+v, err = %v", res, err)
			}
		})
	}
}

func TestWriteStatement_gagal_tidakMeninggalkanJejak(t *testing.T) {
	ctx := context.Background()
	s := newSnapshotTestSession(t)
	for _, src := range []string{
		"INSERT INTO snap VALUES (100, 1, 0), (1, 1, 0)",
		"UPDATE snap SET id = 1",
		"INSERT INTO tidak_ada VALUES (1)",
	} {
		if err := execErr(s, src); err == nil {
			t.Fatalf("%s seharusnya gagal", src)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	if _, err := writeStatement(canceled, s, func(run *Session) (int, error) {
		cancel() // batal setelah menulis ke write set, sebelum commit
		return 0, run.store.Apply(ctx, nil, [][]byte{RowIDKey(1)})
	}); err == nil {
		t.Fatal("commit dengan context batal seharusnya gagal")
	}
	assertSingleInt(t, s, "SELECT count(*) FROM snap", 20)
	c := s.Catalog().commits
	if len(c.active) != 0 || len(c.recent) != 0 {
		t.Fatalf("sisa penulis aktif %v, commit terbaru %d", c.active, len(c.recent))
	}
	mustExecSQL(t, s, "INSERT INTO snap VALUES (100, 1, 0)")
}
