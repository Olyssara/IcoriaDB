package sql

import (
	"context"
	"errors"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/txn"
)

// validateSelectLock memvalidasi klausa penguncian SELECT sebelum query
// dijalankan agar kegagalan tidak meninggalkan kunci pada transaksi.
func (s *Session) validateSelectLock(stmt *SelectStmt) error {
	if stmt == nil || stmt.Lock == nil {
		return nil
	}
	lock := stmt.Lock
	if lock.Nowait && lock.SkipLocked {
		return errs.New("IC3001", "NOWAIT dan SKIP LOCKED tidak boleh bersamaan", nil)
	}
	switch lock.Strength {
	case "UPDATE", "SHARE":
	default:
		return errs.New("IC3001", "kekuatan kunci SELECT tidak dikenal: "+lock.Strength, nil)
	}
	if s.tx == nil && s.txn == nil {
		return errs.New("IC3012", "SELECT FOR UPDATE/SHARE memerlukan transaksi", nil)
	}
	if len(stmt.From) != 1 || len(stmt.From[0].Joins) != 0 {
		return errs.New("IC3012", "penguncian SELECT hanya didukung untuk satu tabel tanpa JOIN", nil)
	}
	if stmt.Distinct || len(stmt.GroupBy) > 0 || stmt.Having != nil || hasSelectAggregate(stmt) {
		return errs.New("IC3012", "penguncian SELECT tidak didukung dengan DISTINCT, GROUP BY, atau agregat", nil)
	}
	return nil
}

// lockSelectTable mengambil kunci tabel shared untuk SELECT FOR UPDATE/SHARE
// agar DDL tidak mengubah tabel selama transaksi memegang kunci barisnya.
// Kunci tabel memakai ruang kunci yang sama dengan kunci baris transaksi.
func (s *Session) lockSelectTable(ctx context.Context, stmt *SelectStmt) error {
	if stmt == nil || stmt.Lock == nil {
		return nil
	}
	if s.tx == nil && s.txn == nil {
		return errs.New("IC3012", "SELECT FOR UPDATE/SHARE memerlukan transaksi", nil)
	}
	if len(stmt.From) != 1 {
		return errs.New("IC3012", "penguncian SELECT hanya didukung untuk satu tabel tanpa JOIN", nil)
	}
	key := tableLockKey(stmt.From[0].Base.Name)
	if s.tx != nil {
		if err := s.tx.Lock(ctx, key, txn.LockShared, txn.WaitBlock); err != nil {
			return mapSelectLockError(err)
		}
		return nil
	}
	if s.txn.wlocks == nil {
		return errs.New("IC2004", "kunci tulis transaksi tidak tersedia", nil)
	}
	return s.txn.wlocks.acquire(ctx, key, txn.LockShared, false)
}

// lockSelectRow mengunci satu baris hasil SELECT. locked=false berarti
// baris dilewati oleh SKIP LOCKED tanpa error.
func (s *Session) lockSelectRow(ctx context.Context, env *rowEnv, lock *LockClause) (bool, error) {
	if s.tx == nil && s.txn == nil {
		return false, errs.New("IC3012", "SELECT FOR UPDATE/SHARE memerlukan transaksi", nil)
	}
	if env == nil || len(env.rowKey) == 0 {
		return false, errs.New("IC1003", "kunci baris SELECT tidak tersedia", nil)
	}
	mode := txn.LockExclusive
	if lock.Strength == "SHARE" {
		mode = txn.LockShared
	}
	policy := txn.WaitBlock
	switch {
	case lock.SkipLocked:
		policy = txn.WaitSkipLocked
	case lock.Nowait:
		policy = txn.WaitNoWait
	}
	if s.tx != nil {
		err := s.tx.Lock(ctx, env.rowKey, mode, policy)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, txn.ErrLockSkipped) {
			return false, nil
		}
		return false, mapSelectLockError(err)
	}
	if s.txn.wlocks == nil {
		return false, errs.New("IC2004", "kunci tulis transaksi tidak tersedia", nil)
	}
	err := s.txn.wlocks.acquirePolicy(ctx, rowLockKey(env.rowKey), mode, policy, true)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, txn.ErrLockSkipped) {
		return false, nil
	}
	return false, err
}

func mapSelectLockError(err error) error {
	switch {
	case errors.Is(err, txn.ErrDeadlock):
		return errs.New("IC2002", "deadlock terdeteksi saat menunggu kunci", err)
	case errors.Is(err, txn.ErrLockNotAvailable):
		return errs.New("IC2003", "baris terkunci", err)
	case errors.Is(err, txn.ErrTxnClosed), errors.Is(err, txn.ErrTxnExpired):
		return errs.New("IC2008", "transaksi tidak aktif", err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return errs.New("IC3013", "query dibatalkan saat menunggu kunci", err)
	default:
		return err
	}
}
