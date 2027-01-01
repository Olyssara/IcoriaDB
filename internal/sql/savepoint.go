package sql

import (
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/txn"
)

// sqlSavepoint menyimpan keadaan transaksi SQL pada titik SAVEPOINT:
// write set, ukuran byte, pengaturan sesi, dan kunci yang tercatat untuk
// validasi commit. Kunci LockManager sendiri sengaja tidak dilepas saat
// ROLLBACK TO (sama seperti PostgreSQL) dan baru dilepas saat transaksi
// selesai.
type sqlSavepoint struct {
	name       string
	writes     map[string]localWrite
	writeBytes int64
	settings   map[string]string
	recorded   map[string]txn.LockMode
	catalog    *catalogState
	ddlKeys    map[string]struct{}
	readKeys   map[string]struct{}
	readRanges []sqlSSIRange
}

func cloneRecordedLocks(src map[string]txn.LockMode) map[string]txn.LockMode {
	if src == nil {
		return nil
	}
	out := make(map[string]txn.LockMode, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func savepointIndex(sp []sqlSavepoint, name string) int {
	for i := len(sp) - 1; i >= 0; i-- {
		if sp[i].name == name {
			return i
		}
	}
	return -1
}

func (s *Session) execSavepoint(st *SavepointStmt) (*Result, error) {
	if s.txn == nil {
		return nil, errs.New("IC2009", "SAVEPOINT hanya dapat dipakai dalam transaksi", nil)
	}
	if s.txn.status == txnStatusFailed {
		return nil, errs.New("IC2011", "transaksi dibatalkan; lakukan ROLLBACK", nil)
	}
	if st == nil || st.Name == "" {
		return nil, errs.New("IC3001", "nama savepoint kosong", nil)
	}
	tx := s.txn
	// Savepoint menandai transaksi sudah memiliki operasi setelah BEGIN.
	tx.started = true
	sp := sqlSavepoint{
		name:     st.Name,
		settings: cloneSettings(s.runtime.settings),
	}
	if tx.wlocks != nil {
		sp.recorded = cloneRecordedLocks(tx.wlocks.recorded)
	}
	if tx.store != nil {
		sp.writes = cloneLocalWrites(tx.store.writes)
		sp.writeBytes = tx.store.writeBytes
	}
	sp.catalog = tx.ddlState
	if tx.ddlKeys != nil {
		sp.ddlKeys = make(map[string]struct{}, len(tx.ddlKeys))
		for k := range tx.ddlKeys {
			sp.ddlKeys[k] = struct{}{}
		}
	}
	if tx.ssi != nil {
		if clone := tx.ssi.clone(); clone != nil {
			sp.readKeys = clone.readKeys
			sp.readRanges = clone.readRanges
		}
	}
	tx.savepoints = append(tx.savepoints, sp)
	return &Result{CommandTag: "SAVEPOINT"}, nil
}

func (s *Session) execRollbackTo(st *RollbackToStmt) (*Result, error) {
	if s.txn == nil {
		return nil, errs.New("IC2009", "ROLLBACK TO SAVEPOINT hanya dapat dipakai dalam transaksi", nil)
	}
	if st == nil || st.Name == "" {
		return nil, errs.New("IC3001", "nama savepoint kosong", nil)
	}
	tx := s.txn
	idx := savepointIndex(tx.savepoints, st.Name)
	if idx < 0 {
		return nil, errs.New("IC2012", "savepoint "+st.Name+" tidak ada", txn.ErrSavepointNotFound)
	}
	sp := tx.savepoints[idx]
	if tx.store != nil {
		tx.store.writes = cloneLocalWrites(sp.writes)
		tx.store.writeBytes = sp.writeBytes
	}
	if tx.wlocks != nil {
		tx.wlocks.recorded = cloneRecordedLocks(sp.recorded)
	}
	s.runtime.settings = cloneSettings(sp.settings)
	tx.ddlState = sp.catalog
	if sp.ddlKeys == nil {
		tx.ddlKeys = nil
	} else {
		tx.ddlKeys = make(map[string]struct{}, len(sp.ddlKeys))
		for k := range sp.ddlKeys {
			tx.ddlKeys[k] = struct{}{}
		}
	}
	if tx.ssi != nil {
		restored := (&ssiReadSet{readKeys: sp.readKeys, readRanges: sp.readRanges}).clone()
		tx.ssi.readKeys = restored.readKeys
		tx.ssi.readRanges = restored.readRanges
	}
	if tx.cat != nil {
		if sp.catalog != nil {
			tx.cat.state = *sp.catalog
		} else {
			tx.cat.state = tx.baseCatalog
		}
	}
	tx.savepoints = tx.savepoints[:idx+1]
	// ROLLBACK TO pada transaksi gagal memulihkan status ke T.
	tx.status = txnStatusActive
	return &Result{CommandTag: "ROLLBACK"}, nil
}

func (s *Session) execRelease(st *ReleaseStmt) (*Result, error) {
	if s.txn == nil {
		return nil, errs.New("IC2009", "RELEASE SAVEPOINT hanya dapat dipakai dalam transaksi", nil)
	}
	if s.txn.status == txnStatusFailed {
		return nil, errs.New("IC2011", "transaksi dibatalkan; lakukan ROLLBACK", nil)
	}
	if st == nil || st.Name == "" {
		return nil, errs.New("IC3001", "nama savepoint kosong", nil)
	}
	tx := s.txn
	idx := savepointIndex(tx.savepoints, st.Name)
	if idx < 0 {
		return nil, errs.New("IC2012", "savepoint "+st.Name+" tidak ada", txn.ErrSavepointNotFound)
	}
	tx.savepoints = tx.savepoints[:idx]
	return &Result{CommandTag: "RELEASE"}, nil
}
