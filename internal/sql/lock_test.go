package sql

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/mvcc"
	"github.com/Olyssara/IcoriaDB/internal/txn"
)

func TestParser_selectLockClause(t *testing.T) {
	valid := []struct {
		src     string
		dialect Dialect
		want    *LockClause
	}{
		{
			src:     "SELECT id FROM t WHERE id = $1 FOR UPDATE",
			dialect: Postgres,
			want:    &LockClause{Strength: "UPDATE"},
		},
		{
			src:     "select id from t order by id limit 10 offset 2 for update nowait",
			dialect: Postgres,
			want:    &LockClause{Strength: "UPDATE", Nowait: true},
		},
		{
			src:     "SELECT id FROM t FOR UPDATE SKIP LOCKED",
			dialect: Postgres,
			want:    &LockClause{Strength: "UPDATE", SkipLocked: true},
		},
		{
			src:     "SELECT id FROM t FOR SHARE",
			dialect: Postgres,
			want:    &LockClause{Strength: "SHARE"},
		},
		{
			src:     "SELECT id FROM t FOR SHARE NOWAIT",
			dialect: Postgres,
			want:    &LockClause{Strength: "SHARE", Nowait: true},
		},
		{
			src:     "SELECT `id` FROM `t` LIMIT 1 FOR SHARE SKIP LOCKED",
			dialect: MySQL,
			want:    &LockClause{Strength: "SHARE", SkipLocked: true},
		},
	}
	for _, tc := range valid {
		stmt := mustParseOne(t, tc.src, tc.dialect).(*SelectStmt)
		if !reflect.DeepEqual(stmt.Lock, tc.want) {
			t.Fatalf("Parse(%q) Lock = %+v, mau %+v", tc.src, stmt.Lock, tc.want)
		}
	}

	invalid := []string{
		"SELECT id FROM t FOR",
		"SELECT id FROM t FOR DELETE",
		"SELECT id FROM t FOR UPDATE SKIP",
		"SELECT id FROM t FOR UPDATE NOWAIT SKIP LOCKED",
		"SELECT id FROM t FOR UPDATE SKIP LOCKED NOWAIT",
		"SELECT id FROM t FOR SHARE NOWAIT EXTRA",
	}
	for _, src := range invalid {
		if _, err := Parse(src, Postgres); err == nil {
			t.Fatalf("Parse(%q) harus error", src)
		}
	}
}

func newLockedSQLSession(t *testing.T, base *Session, tx *txn.Txn) *Session {
	t.Helper()
	s, err := NewSessionWithTransaction(base.Catalog(), base.store, tx)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func executeSQLExpectCode(t *testing.T, s *Session, src, code string) {
	t.Helper()
	_, err := s.ExecuteSQL(context.Background(), src, Postgres)
	if !errs.Is(err, code) {
		t.Fatalf("SQL %q error = %v, mau %s", src, err, code)
	}
}

func TestExecutor_selectForUpdateNowaitSkipLocked(t *testing.T) {
	base, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, base)

	m := txn.NewManager(nil)
	ctx := context.Background()

	hold := m.Begin()
	sHold := newLockedSQLSession(t, base, hold)
	if sHold.Transaction() != hold {
		t.Fatal("Transaction() tidak mengembalikan transaksi")
	}
	assertQueryRows(t, sHold,
		`SELECT id, nama FROM users WHERE id = 1 FOR UPDATE`,
		[]string{"id", "nama"},
		[][]string{{"1", "Ani"}})

	nowait := m.Begin()
	sNowait := newLockedSQLSession(t, base, nowait)
	executeSQLExpectCode(t, sNowait,
		`SELECT id FROM users WHERE id = 1 FOR UPDATE NOWAIT`, "IC2003")
	executeSQLExpectCode(t, sNowait,
		`SELECT id FROM users WHERE id = 1 FOR SHARE NOWAIT`, "IC2003")

	skip := m.Begin()
	sSkip := newLockedSQLSession(t, base, skip)
	res, err := sSkip.ExecuteSQL(ctx,
		`SELECT id FROM users WHERE id = 1 FOR UPDATE SKIP LOCKED`, Postgres)
	if err != nil {
		t.Fatalf("SKIP LOCKED error: %v", err)
	}
	if len(res.Rows) != 0 {
		t.Fatalf("SKIP LOCKED baris = %v, mau kosong", res.Rows)
	}
	assertQueryRows(t, sSkip,
		`SELECT id FROM users WHERE id = 2 FOR UPDATE NOWAIT`,
		[]string{"id"},
		[][]string{{"2"}})

	// Kunci dilepas saat transaksi selesai sehingga NOWAIT berikutnya berhasil.
	hold.Rollback()
	assertQueryRows(t, sNowait,
		`SELECT id FROM users WHERE id = 1 FOR UPDATE NOWAIT`,
		[]string{"id"},
		[][]string{{"1"}})
	nowait.Rollback()
	skip.Rollback()

	// Tanpa transaksi atau transaksi nil, SELECT FOR UPDATE ditolak.
	executeSQLExpectCode(t, base,
		`SELECT id FROM users WHERE id = 1 FOR UPDATE`, "IC3012")
	if _, err := NewSessionWithTransaction(base.Catalog(), base.store, nil); !errs.Is(err, "IC2004") {
		t.Fatalf("NewSessionWithTransaction(nil) = %v, mau IC2004", err)
	}
}

func TestExecutor_selectForShareKompatibelExclusiveKonflik(t *testing.T) {
	base, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, base)

	m := txn.NewManager(nil)
	tx1 := m.Begin()
	tx2 := m.Begin()
	s1 := newLockedSQLSession(t, base, tx1)
	s2 := newLockedSQLSession(t, base, tx2)

	assertQueryRows(t, s1,
		`SELECT id FROM users WHERE id = 1 FOR SHARE`,
		[]string{"id"}, [][]string{{"1"}})
	assertQueryRows(t, s2,
		`SELECT id FROM users WHERE id = 1 FOR SHARE`,
		[]string{"id"}, [][]string{{"1"}})

	tx3 := m.Begin()
	s3 := newLockedSQLSession(t, base, tx3)
	executeSQLExpectCode(t, s3,
		`SELECT id FROM users WHERE id = 1 FOR UPDATE NOWAIT`, "IC2003")
	assertQueryRows(t, s3,
		`SELECT id FROM users WHERE id = 1 FOR SHARE NOWAIT`,
		[]string{"id"}, [][]string{{"1"}})

	tx1.Rollback()
	executeSQLExpectCode(t, s3,
		`SELECT id FROM users WHERE id = 1 FOR UPDATE NOWAIT`, "IC2003")
	tx2.Rollback()
	assertQueryRows(t, s3,
		`SELECT id FROM users WHERE id = 1 FOR UPDATE NOWAIT`,
		[]string{"id"}, [][]string{{"1"}})
	tx3.Rollback()
}

func TestExecutor_selectLockOrderSkipLimitOffset(t *testing.T) {
	base, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, base)

	m := txn.NewManager(nil)
	hold := m.Begin()
	sHold := newLockedSQLSession(t, base, hold)
	assertQueryRows(t, sHold,
		`SELECT id FROM users WHERE id = 1 FOR UPDATE`,
		[]string{"id"}, [][]string{{"1"}})

	tx := m.Begin()
	s := newLockedSQLSession(t, base, tx)
	// Baris 1 terkunci dilewati lebih dulu, lalu LIMIT 3 dipenuhi dari baris
	// berikutnya yang belum terkunci.
	assertQueryRows(t, s,
		`SELECT id FROM users ORDER BY id LIMIT 3 FOR UPDATE SKIP LOCKED`,
		[]string{"id"}, [][]string{{"2"}, {"3"}, {"4"}})
	tx2 := m.Begin()
	s2 := newLockedSQLSession(t, base, tx2)
	executeSQLExpectCode(t, s2,
		`SELECT id FROM users WHERE id = 2 FOR UPDATE NOWAIT`, "IC2003")
	assertQueryRows(t, s2,
		`SELECT id FROM users WHERE id = 5 FOR UPDATE NOWAIT`,
		[]string{"id"}, [][]string{{"5"}})
	tx2.Rollback()

	// LIMIT 0 tidak boleh mengunci baris apa pun, termasuk baris 1 yang
	// terkunci oleh transaksi lain.
	res, err := s.ExecuteSQL(context.Background(),
		`SELECT id FROM users LIMIT 0 FOR UPDATE NOWAIT`, Postgres)
	if err != nil || len(res.Rows) != 0 {
		t.Fatalf("LIMIT 0 FOR UPDATE = %v, %v", res, err)
	}
	tx.Rollback()

	// OFFSET menghitung baris yang berhasil dikunci (baris 1 dilewati).
	tx3 := m.Begin()
	s3 := newLockedSQLSession(t, base, tx3)
	assertQueryRows(t, s3,
		`SELECT id FROM users ORDER BY id LIMIT 1 OFFSET 2 FOR UPDATE SKIP LOCKED`,
		[]string{"id"}, [][]string{{"4"}})
	tx3.Rollback()
	hold.Rollback()
}

func TestExecutor_selectLockValidasiBentuk(t *testing.T) {
	base, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, base)

	m := txn.NewManager(nil)
	tx := m.Begin()
	defer tx.Rollback()
	s := newLockedSQLSession(t, base, tx)
	ctx := context.Background()

	shapes := []string{
		`SELECT id FROM users u JOIN orders o ON o.user_id = u.id FOR UPDATE`,
		`SELECT id FROM users u, orders o FOR UPDATE`,
		`SELECT DISTINCT kota FROM users FOR UPDATE`,
		`SELECT kota, count(*) FROM users GROUP BY kota FOR UPDATE`,
		`SELECT count(*) FROM users FOR UPDATE`,
		`SELECT 1 FOR UPDATE`,
	}
	for _, src := range shapes {
		executeSQLExpectCode(t, s, src, "IC3012")
	}

	stmt := mustParseOne(t, `SELECT id FROM users FOR UPDATE`, Postgres).(*SelectStmt)
	stmt.Lock.Strength = "DELETE"
	if _, err := s.Execute(ctx, stmt); !errs.Is(err, "IC3001") {
		t.Fatalf("kekuatan kunci asing = %v, mau IC3001", err)
	}
	stmt = mustParseOne(t, `SELECT id FROM users FOR UPDATE`, Postgres).(*SelectStmt)
	stmt.Lock.Nowait = true
	stmt.Lock.SkipLocked = true
	if _, err := s.Execute(ctx, stmt); !errs.Is(err, "IC3001") {
		t.Fatalf("NOWAIT+SKIP LOCKED = %v, mau IC3001", err)
	}
}

func TestExecutor_selectForUpdateDeadlockSQL(t *testing.T) {
	base, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, base)

	m := txn.NewManager(nil)
	tx1 := m.Begin()
	tx2 := m.Begin()
	s1 := newLockedSQLSession(t, base, tx1)
	s2 := newLockedSQLSession(t, base, tx2)
	ctx := context.Background()

	assertQueryRows(t, s1,
		`SELECT id FROM users WHERE id = 1 FOR UPDATE`,
		[]string{"id"}, [][]string{{"1"}})
	assertQueryRows(t, s2,
		`SELECT id FROM users WHERE id = 2 FOR UPDATE`,
		[]string{"id"}, [][]string{{"2"}})

	type outcome struct {
		who int
		err error
	}
	ch := make(chan outcome, 2)
	go func() {
		_, err := s1.ExecuteSQL(ctx,
			`SELECT id FROM users WHERE id = 2 FOR UPDATE`, Postgres)
		ch <- outcome{who: 1, err: err}
	}()
	go func() {
		_, err := s2.ExecuteSQL(ctx,
			`SELECT id FROM users WHERE id = 1 FOR UPDATE`, Postgres)
		ch <- outcome{who: 2, err: err}
	}()

	var deadlocks, successes int
	var victim *Session
	for i := 0; i < 2; i++ {
		select {
		case out := <-ch:
			if out.err == nil {
				successes++
				continue
			}
			if !errs.Is(out.err, "IC2002") {
				t.Fatalf("transaksi %d error = %v, mau IC2002", out.who, out.err)
			}
			deadlocks++
			if out.who == 1 {
				victim = s1
			} else {
				victim = s2
			}
		case <-time.After(3 * time.Second):
			t.Fatal("deadlock SQL tidak selesai tepat waktu")
		}
	}
	if deadlocks != 1 || successes != 1 {
		t.Fatalf("deadlock=%d sukses=%d, mau masing-masing 1", deadlocks, successes)
	}
	if victim != nil {
		executeSQLExpectCode(t, victim,
			`SELECT id FROM users WHERE id = 1 FOR UPDATE`, "IC2008")
	}
	// Transaksi pemenang masih memegang kedua baris; setelah rollback
	// kunci keduanya dilepas.
	tx1.Rollback()
	tx2.Rollback()
	holder := m.Begin()
	sHolder := newLockedSQLSession(t, base, holder)
	assertQueryRows(t, sHolder,
		`SELECT id FROM users WHERE id IN (1, 2) ORDER BY id FOR UPDATE NOWAIT`,
		[]string{"id"}, [][]string{{"1"}, {"2"}})
	holder.Rollback()
}

func TestPrepared_selectForUpdate(t *testing.T) {
	base, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, base)

	m := txn.NewManager(nil)
	tx := m.Begin()
	s := newLockedSQLSession(t, base, tx)
	prep, err := s.Prepare(`SELECT id, nama FROM users WHERE id = $1 FOR UPDATE`, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if prep.ParameterCount() != 1 {
		t.Fatalf("ParameterCount = %d, mau 1", prep.ParameterCount())
	}
	res, err := prep.Execute(context.Background(), NewIntValue(2))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || valueText(res.Rows[0][0]) != "2" || valueText(res.Rows[0][1]) != "Budi" {
		t.Fatalf("hasil prepared FOR UPDATE = %v", res.Rows)
	}
	other := m.Begin()
	defer other.Rollback()
	otherSession := newLockedSQLSession(t, base, other)
	executeSQLExpectCode(t, otherSession,
		`SELECT id FROM users WHERE id = 2 FOR UPDATE NOWAIT`, "IC2003")
	tx.Rollback()
}

func TestExecutor_selectForUpdate_transaksiKedaluwarsa(t *testing.T) {
	base, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, base)

	sim := env.NewSim(991)
	sim.Advance(time.Second)
	m, err := txn.NewManagerWithOptions(mvcc.NewClock(sim.Clock()), txn.ManagerOptions{
		Clock:  sim.Clock(),
		Limits: txn.TransactionLimits{MaxAge: time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	tx := m.Begin()
	s := newLockedSQLSession(t, base, tx)
	sim.Advance(time.Second)
	executeSQLExpectCode(t, s, `SELECT id FROM users WHERE id = 1 FOR UPDATE`, "IC2008")
}
