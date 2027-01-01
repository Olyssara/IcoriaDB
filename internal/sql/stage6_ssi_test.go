package sql

import (
	"context"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

func TestStage6_SerializableWriteSkewDitolak(t *testing.T) {
	s1, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	s2 := newSecondSession(t, s1)
	mustExecSQL(t, s1, "CREATE TABLE ssi_pair (id INT PRIMARY KEY, v INT NOT NULL)")
	mustExecSQL(t, s1, "INSERT INTO ssi_pair VALUES (1, 0), (2, 0)")

	mustExecSQL(t, s1, "BEGIN ISOLATION LEVEL SERIALIZABLE")
	mustExecSQL(t, s2, "BEGIN ISOLATION LEVEL SERIALIZABLE")
	assertSingleInt(t, s1, "SELECT count(*) FROM ssi_pair", 2)
	assertSingleInt(t, s2, "SELECT count(*) FROM ssi_pair", 2)
	mustExecSQL(t, s1, "UPDATE ssi_pair SET v = 1 WHERE id = 1")
	mustExecSQL(t, s2, "UPDATE ssi_pair SET v = 1 WHERE id = 2")
	mustExecSQL(t, s1, "COMMIT")

	err := execErr(s2, "COMMIT")
	assertErrorCode(t, err, "IC2001", "40001")
	if s2.TransactionStatus() != 'I' {
		t.Fatalf("status setelah abort SSI = %c, mau I", s2.TransactionStatus())
	}
	assertSingleInt(t, s1, "SELECT v FROM ssi_pair WHERE id = 1", 1)
	assertSingleInt(t, s1, "SELECT v FROM ssi_pair WHERE id = 2", 0)
}

func TestStage6_ReadonlyAnomaliDitolak(t *testing.T) {
	s1, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	s2 := newSecondSession(t, s1)
	ro := newSecondSession(t, s1)
	mustExecSQL(t, s1, "CREATE TABLE ssi_x (id INT PRIMARY KEY, v INT NOT NULL)")
	mustExecSQL(t, s1, "CREATE TABLE ssi_y (id INT PRIMARY KEY, v INT NOT NULL)")
	mustExecSQL(t, s1, "INSERT INTO ssi_x VALUES (1, 0)")
	mustExecSQL(t, s1, "INSERT INTO ssi_y VALUES (1, 0)")

	mustExecSQL(t, s1, "BEGIN ISOLATION LEVEL SERIALIZABLE")
	mustExecSQL(t, s2, "BEGIN ISOLATION LEVEL SERIALIZABLE")
	mustExecSQL(t, s1, "SELECT v FROM ssi_x WHERE id = 1")
	mustExecSQL(t, s1, "UPDATE ssi_x SET v = 1 WHERE id = 1")
	mustExecSQL(t, s2, "SELECT v FROM ssi_x")
	mustExecSQL(t, s2, "SELECT v FROM ssi_y")
	mustExecSQL(t, s2, "UPDATE ssi_y SET v = 1 WHERE id = 1")
	mustExecSQL(t, s1, "COMMIT")

	mustExecSQL(t, ro, "BEGIN ISOLATION LEVEL SERIALIZABLE")
	assertSingleInt(t, ro, "SELECT v FROM ssi_x", 1)
	assertSingleInt(t, ro, "SELECT v FROM ssi_y", 0)
	mustExecSQL(t, s2, "COMMIT")

	err := execErr(ro, "COMMIT")
	assertErrorCode(t, err, "IC2001", "40001")
	assertSingleInt(t, s1, "SELECT v FROM ssi_x", 1)
	assertSingleInt(t, s1, "SELECT v FROM ssi_y", 1)
}

func TestStage6_ReadonlyTanpaTulisBerhasil(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "BEGIN ISOLATION LEVEL SERIALIZABLE")
	mustExecSQL(t, s, "COMMIT")

	mustExecSQL(t, s, "BEGIN ISOLATION LEVEL SERIALIZABLE")
	assertSingleInt(t, s, "SELECT 1", 1)
	mustExecSQL(t, s, "COMMIT")
}

func TestStage6_SavepointMemulihkanReadSet(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "CREATE TABLE ssi_sp (id INT PRIMARY KEY, v INT NOT NULL)")
	mustExecSQL(t, s, "INSERT INTO ssi_sp VALUES (1, 0)")

	mustExecSQL(t, s, "BEGIN ISOLATION LEVEL SERIALIZABLE")
	mustExecSQL(t, s, "SAVEPOINT sebelum_baca")
	assertSingleInt(t, s, "SELECT count(*) FROM ssi_sp", 1)
	s.mu.Lock()
	if s.txn.ssi == nil || len(s.txn.ssi.readRanges) == 0 {
		s.mu.Unlock()
		t.Fatal("read range SSI tidak tercatat")
	}
	s.mu.Unlock()
	mustExecSQL(t, s, "ROLLBACK TO SAVEPOINT sebelum_baca")
	s.mu.Lock()
	ranges := len(s.txn.ssi.readRanges)
	keys := len(s.txn.ssi.readKeys)
	s.mu.Unlock()
	if ranges != 0 || keys != 0 {
		t.Fatalf("read set setelah rollback = ranges=%d keys=%d, mau 0", ranges, keys)
	}
	mustExecSQL(t, s, "COMMIT")
}

func TestStage6_GrafSSIMendeteksiSiklus(t *testing.T) {
	// Uji unit kecil untuk memastikan port graf tetap menangkap siklus dua
	// arah dan tidak salah pada transaksi tanpa read set.
	a := &sqlSSIRecord{id: 1, startSeq: 1, commitSeq: 3, writes: map[string]struct{}{"b": {}}, readKeys: map[string]struct{}{"a": {}}}
	b := &sqlSSIRecord{id: 2, startSeq: 2, commitSeq: 4, writes: map[string]struct{}{"a": {}}, readKeys: map[string]struct{}{"b": {}}}
	if !sqlSSIHasCycle([]*sqlSSIRecord{a, b}) {
		t.Fatal("graf dua arah harus membentuk siklus")
	}
	c := &sqlSSIRecord{id: 3, startSeq: 5, commitSeq: 6, writes: map[string]struct{}{"z": {}}}
	if sqlSSIHasCycle([]*sqlSSIRecord{a, c}) {
		t.Fatal("transaksi tanpa overlap tidak boleh membentuk siklus")
	}
}

func TestStage6_ConcurrentIncrementSerializable(t *testing.T) {
	base, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, base, "CREATE TABLE ssi_counter (id INT PRIMARY KEY, n INT NOT NULL)")
	mustExecSQL(t, base, "INSERT INTO ssi_counter VALUES (1, 0)")

	errsCh := runConcurrentSessions(t, base, 4, func(s *Session, _ int) error {
		ctx := context.Background()
		for attempt := 0; attempt < 100; attempt++ {
			if _, err := s.ExecuteSQL(ctx, "BEGIN ISOLATION LEVEL SERIALIZABLE", Postgres); err != nil {
				return err
			}
			_, updErr := s.ExecuteSQL(ctx, "UPDATE ssi_counter SET n = n + 1 WHERE id = 1", Postgres)
			var commitErr error
			if updErr == nil {
				_, commitErr = s.ExecuteSQL(ctx, "COMMIT", Postgres)
			}
			if updErr == nil && commitErr == nil {
				return nil
			}
			_, _ = s.ExecuteSQL(ctx, "ROLLBACK", Postgres)
			if errs.Is(updErr, "IC2001") || errs.Is(commitErr, "IC2001") {
				continue
			}
			if updErr != nil {
				return updErr
			}
			return commitErr
		}
		return context.DeadlineExceeded
	})
	for _, err := range errsCh {
		if err != nil {
			t.Fatal(err)
		}
	}
	assertSingleInt(t, base, "SELECT n FROM ssi_counter WHERE id = 1", 4)
}
