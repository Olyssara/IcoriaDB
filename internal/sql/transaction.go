package sql

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/txn"
)

const (
	txnStatusIdle   byte = 'I'
	txnStatusActive byte = 'T'
	txnStatusFailed byte = 'E'
)

// sessionTxn adalah state transaksi SQL eksplisit atau implisit pada Session.
// Write set dan kunci bertahan lintas pernyataan sampai COMMIT/ROLLBACK.
type sessionTxn struct {
	status     byte
	isolation  txn.IsolationLevel
	readOnly   bool
	implicit   bool
	started    bool
	owner      uint64
	wlocks     *writeLocks
	store      *TxnStore
	cat        *Catalog
	settings   map[string]string
	commitSeq  uint64
	commitHeld bool

	// baseCatalog adalah salinan katalog saat transaksi dimulai. ddlState
	// adalah katalog hasil DDL transaksional yang belum di-commit; ddlKeys
	// berisi kunci katalog/indeks yang dikelola DDL dan dikecualikan dari
	// validasi readSeq karena dilindungi kunci katalog/tabel eksklusif.
	baseCatalog catalogState
	ddlState    *catalogState
	ddlBaseVer  uint64
	ddlKeys     map[string]struct{}
	ssi         *ssiReadSet

	limits       txn.TransactionLimits
	idleTimeout  time.Duration
	startedAt    time.Time
	lastActivity time.Time
	savepoints   []sqlSavepoint
}

// TransactionStatus mengembalikan status transaksi SQL protokol: 'I' idle,
// 'T' dalam transaksi, atau 'E' transaksi gagal menunggu ROLLBACK.
func (s *Session) TransactionStatus() byte {
	if s == nil {
		return txnStatusIdle
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.txn == nil {
		return txnStatusIdle
	}
	if s.txn.status == txnStatusFailed {
		return txnStatusFailed
	}
	return txnStatusActive
}

// InTransaction melaporkan apakah Session sedang berada dalam transaksi SQL.
func (s *Session) InTransaction() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.txn != nil
}

// ImplicitTransaction melaporkan apakah transaksi aktif adalah transaksi
// implisit protokol (Simple Query multi-pernyataan atau Extended sampai Sync).
func (s *Session) ImplicitTransaction() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.txn != nil && s.txn.implicit
}

// MarkTransactionFailed menandai transaksi aktif menjadi status gagal (E)
// setelah error di dalam transaksi. Transaksi implisit tetap ditandai sampai
// protokol melakukan rollback pada Sync.
func (s *Session) MarkTransactionFailed() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markTransactionFailedLocked()
}

func (s *Session) markTransactionFailedLocked() {
	if s.txn != nil && s.txn.status == txnStatusActive {
		s.txn.status = txnStatusFailed
	}
}

func (s *Session) transactionIsolationName() string {
	if s != nil && s.txn != nil {
		return s.txn.isolation.String()
	}
	return txn.ReadCommitted.String()
}

func cloneSettings(src map[string]string) map[string]string {
	if src == nil {
		return nil
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func cloneLocalWrites(src map[string]localWrite) map[string]localWrite {
	if src == nil {
		return nil
	}
	out := make(map[string]localWrite, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func resolveTransactionMode(mode TransactionMode, currentIsolation txn.IsolationLevel, currentReadOnly bool) (txn.IsolationLevel, bool, error) {
	isolation := currentIsolation
	readOnly := currentReadOnly
	if mode.IsolationSet {
		switch mode.Isolation {
		case IsolationReadCommitted:
			isolation = txn.ReadCommitted
		case IsolationRepeatableRead:
			isolation = txn.RepeatableRead
		case IsolationSerializable:
			isolation = txn.Serializable
		default:
			return 0, false, errs.New("IC3010", "level isolasi tidak dikenal", nil)
		}
	}
	if mode.ReadOnlySet {
		readOnly = mode.ReadOnly
	}
	return isolation, readOnly, nil
}

func (s *Session) beginSessionTxn(isolation txn.IsolationLevel, readOnly, implicit bool) (*sessionTxn, error) {
	if s == nil || s.catalog == nil || s.catalog.locks == nil {
		return nil, errs.New("IC2004", "katalog Session belum siap untuk transaksi", nil)
	}
	if isolation == 0 {
		isolation = txn.ReadCommitted
	}
	owner := s.catalog.newLockOwner()
	wl := newWriteLocks(s.catalog, owner)
	wl.isolation = isolation
	s.catalog.mu.Lock()
	baseCatalog := s.catalog.state.clone()
	s.catalog.mu.Unlock()
	var ssiRead *ssiReadSet
	if isolation == txn.Serializable {
		ssiRead = s.catalog.commits.newSSIReadSet(0)
	}
	now := s.txnNow()
	tx := &sessionTxn{
		status:       txnStatusActive,
		isolation:    isolation,
		readOnly:     readOnly,
		implicit:     implicit,
		owner:        owner,
		wlocks:       wl,
		settings:     cloneSettings(s.runtime.settings),
		baseCatalog:  baseCatalog,
		ssi:          ssiRead,
		limits:       s.txnConfig.Limits,
		idleTimeout:  s.txnConfig.IdleTimeout,
		startedAt:    now,
		lastActivity: now,
	}
	s.txn = tx
	return tx, nil
}

func (s *Session) finishSessionTxn(restoreSettings bool) {
	tx := s.txn
	if tx == nil {
		return
	}
	s.txn = nil
	if tx.store != nil {
		tx.store.release()
	}
	if tx.wlocks != nil && s.catalog != nil && s.catalog.locks != nil {
		s.catalog.locks.Release(tx.wlocks.owner)
	}
	if tx.commitHeld && s.catalog != nil && s.catalog.commits != nil {
		tx.commitHeld = false
		s.catalog.commits.end(tx.commitSeq)
	}
	if restoreSettings {
		s.runtime.settings = cloneSettings(tx.settings)
	}
}

func (s *Session) commitSessionTxn(ctx context.Context) error {
	tx := s.txn
	if tx == nil {
		return nil
	}
	commits := s.catalog.commits
	readOnly := tx.store == nil || len(tx.store.writes) == 0
	if readOnly && tx.isolation == txn.Serializable && tx.ssi != nil {
		readSeq := uint64(0)
		if tx.store != nil {
			readSeq = tx.store.readSeq()
		}
		if readSeq < tx.wlocks.readSeq {
			readSeq = tx.wlocks.readSeq
		}
		if err := commits.begin(func() (uint64, error) { return readSeq, nil }); err != nil {
			s.finishSessionTxn(true)
			return err
		}
		err := commits.commitSerializableReadOnly(readSeq, tx.ssi)
		commits.end(readSeq)
		if err != nil {
			s.finishSessionTxn(true)
			return err
		}
		s.finishSessionTxn(false)
		return nil
	}
	if readOnly {
		s.finishSessionTxn(false)
		return nil
	}
	puts, deletes := tx.store.writeSet()
	readSeq := tx.store.readSeq()
	if readSeq < tx.wlocks.readSeq {
		readSeq = tx.wlocks.readSeq
	}
	if err := commits.begin(func() (uint64, error) { return readSeq, nil }); err != nil {
		s.finishSessionTxn(true)
		return err
	}
	_, err := commits.commitWithLocksExempt(
		ctx, s.store, readSeq, puts, deletes,
		tx.wlocks.recordKeys(), tx.wlocks.conflictKeys(), tx.ddlKeys,
		tx.ssi, tx.isolation == txn.Serializable,
	)
	commits.end(readSeq)
	if err != nil {
		s.finishSessionTxn(true)
		return err
	}
	if tx.ddlState != nil {
		if installErr := s.catalog.installTxnState(*tx.ddlState, tx.ddlBaseVer); installErr != nil {
			s.finishSessionTxn(false)
			return installErr
		}
	}
	s.finishSessionTxn(false)
	return nil
}

// BeginImplicit memulai transaksi implisit protokol bila belum ada transaksi.
// Transaksi eksplisit yang sedang aktif tidak diubah.
func (s *Session) BeginImplicit(ctx context.Context) error {
	if s == nil {
		return errs.New("IC2004", "Session belum diinisialisasi", nil)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beginImplicit(ctx)
}

// BeginImplicitMulti memulai transaksi implisit untuk Simple Query
// multi-pernyataan. Seluruh rangkaian, termasuk DDL, kini atomik.
func (s *Session) BeginImplicitMulti(ctx context.Context) error {
	if s == nil {
		return errs.New("IC2004", "Session belum diinisialisasi", nil)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beginImplicit(ctx)
}

func (s *Session) beginImplicit(ctx context.Context) error {
	if s == nil || s.catalog == nil || s.store == nil {
		return errs.New("IC2004", "Session belum diinisialisasi", nil)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if s.txn != nil {
		return nil
	}
	if _, err := s.beginSessionTxn(txn.ReadCommitted, false, true); err != nil {
		return err
	}
	return nil
}

// FinishImplicit mengakhiri transaksi implisit: commit bila commit=true dan
// status T, rollback bila status E atau commit=false. Transaksi eksplisit
// dibiarkan aktif.
func (s *Session) FinishImplicit(ctx context.Context, commit bool) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.txn == nil || !s.txn.implicit {
		return nil
	}
	if !commit || s.txn.status == txnStatusFailed {
		s.finishSessionTxn(true)
		return nil
	}
	return s.commitSessionTxn(ctx)
}

// AbortImplicit me-rollback transaksi implisit aktif, mis. setelah error
// pernyataan pada Simple Query multi-pernyataan.
func (s *Session) AbortImplicit() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.txn != nil && s.txn.implicit {
		s.finishSessionTxn(true)
	}
}

// RollbackActive me-rollback transaksi SQL aktif apa pun. Dipakai saat
// koneksi putus, Terminate, atau shutdown server.
func (s *Session) RollbackActive() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.txn != nil {
		s.finishSessionTxn(true)
	}
}

// openTxnStatementView menyiapkan katalog dan snapshot untuk satu pernyataan
// di dalam transaksi. READ COMMITTED mengambil snapshot baru sambil
// mempertahankan write set, REPEATABLE READ memakai snapshot pertama.
// Snapshot didaftarkan ke committer: untuk REPEATABLE READ pendaftaran
// dipegang sampai transaksi selesai, untuk READ COMMITTED sampai pernyataan
// ini selesai (held=true).
func (s *Session) openTxnStatementView(tx *sessionTxn) (cat *Catalog, st *TxnStore, seq uint64, held bool, err error) {
	commits := s.catalog.commits
	open := func() error {
		c, t, oerr := s.catalog.openView(s.store)
		if oerr != nil {
			return oerr
		}
		cat, st = c, t
		s.configureTxnStore(st)
		applyTxnCatalogOverlay(tx, cat)
		seq = t.readSeq()
		if tx.ssi != nil {
			if tx.ssi.startSeq == 0 {
				tx.ssi.startSeq = seq
			}
			st.reads = tx.ssi
		}
		return nil
	}
	if tx.store == nil {
		if err := commits.begin(func() (uint64, error) {
			if oerr := open(); oerr != nil {
				return 0, oerr
			}
			return seq, nil
		}); err != nil {
			return nil, nil, 0, false, err
		}
		tx.cat = cat
		tx.store = st
		if tx.isolation == txn.RepeatableRead || tx.isolation == txn.Serializable {
			tx.commitSeq = seq
			tx.commitHeld = true
			return cat, st, seq, false, nil
		}
		return cat, st, seq, true, nil
	}
	if tx.isolation == txn.RepeatableRead || tx.isolation == txn.Serializable {
		applyTxnCatalogOverlay(tx, tx.cat)
		if tx.ssi != nil && tx.store != nil {
			tx.store.reads = tx.ssi
		}
		return tx.cat, tx.store, tx.store.readSeq(), false, nil
	}
	if err := commits.begin(func() (uint64, error) {
		if oerr := open(); oerr != nil {
			return 0, oerr
		}
		return seq, nil
	}); err != nil {
		return nil, nil, 0, false, err
	}
	st.writes = tx.store.writes
	st.writeBytes = tx.store.writeBytes
	tx.store.writes = nil
	tx.store.writeBytes = 0
	tx.store.release()
	tx.cat = cat
	tx.store = st
	return cat, st, seq, true, nil
}

// runTxnStatement menjalankan fn di dalam transaksi aktif dengan retry
// READ COMMITTED saat kunci yang diperoleh bertabrakan dengan commit baru.
func runTxnStatement[T any](ctx context.Context, s *Session, targets []QualifiedName, fn func(run *Session) (T, error)) (T, error) {
	var zero T
	tx := s.txn
	if tx == nil {
		return zero, errs.New("IC2008", "transaksi tidak aktif", nil)
	}
	if tx.wlocks == nil {
		return zero, errs.New("IC2004", "kunci tulis transaksi tidak tersedia", nil)
	}
	if len(targets) > 0 {
		if err := s.lockStatementTables(ctx, targets, tx.wlocks); err != nil {
			return zero, err
		}
	}
	for range maxStatementRetries {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		cat, store, seq, held, err := s.openTxnStatementView(tx)
		if err != nil {
			return zero, err
		}
		release := func() {
			if held {
				s.catalog.commits.end(seq)
			}
		}
		tx.wlocks.isolation = tx.isolation
		tx.wlocks.readSeq = seq
		saved := cloneLocalWrites(tx.store.writes)
		savedBytes := tx.store.writeBytes
		run, err := s.withStore(cat, store)
		if err != nil {
			release()
			return zero, err
		}
		run.wlocks = tx.wlocks
		run.txn = tx
		res, err := fn(run)
		if errors.Is(err, errRetryStatement) {
			release()
			tx.store.writes = saved
			tx.store.writeBytes = savedBytes
			continue
		}
		release()
		if err != nil {
			tx.store.writes = saved
			tx.store.writeBytes = savedBytes
			return zero, err
		}
		return res, nil
	}
	return zero, errs.New("IC2001", "konflik berulang saat menulis; ulangi transaksi", nil)
}

func isWriteStatement(stmt Statement) bool {
	switch st := stmt.(type) {
	case *InsertStmt, *UpdateStmt, *DeleteStmt,
		*CreateTableStmt, *DropTableStmt, *CreateIndexStmt, *DropIndexStmt:
		return true
	case *CopyStmt:
		return st != nil && st.Direction == CopyIn && st.Query == nil
	case *SelectStmt:
		return st != nil && st.Lock != nil
	}
	return false
}

func (s *Session) execBegin(st *BeginStmt) (*Result, error) {
	tag := "BEGIN"
	if st.Start {
		tag = "START TRANSACTION"
	}
	if s.txn != nil {
		if s.txn.status == txnStatusFailed {
			return nil, errs.New("IC2011", "transaksi dibatalkan; lakukan ROLLBACK", nil)
		}
		if s.txn.implicit && !s.txn.started {
			iso, ro, err := resolveTransactionMode(st.Mode, s.txn.isolation, s.txn.readOnly)
			if err != nil {
				return nil, err
			}
			s.txn.isolation = iso
			s.txn.readOnly = ro
			s.txn.wlocks.isolation = iso
			s.txn.implicit = false
			return &Result{CommandTag: tag}, nil
		}
		return &Result{
			CommandTag: tag,
			Notices: []Notice{{
				Severity: "WARNING",
				Code:     "25001",
				Message:  "transaksi sudah aktif",
			}},
		}, nil
	}
	iso, ro, err := resolveTransactionMode(st.Mode, txn.ReadCommitted, false)
	if err != nil {
		return nil, err
	}
	if _, err := s.beginSessionTxn(iso, ro, false); err != nil {
		return nil, err
	}
	return &Result{CommandTag: tag}, nil
}

func (s *Session) execCommit(ctx context.Context) (*Result, error) {
	if s.txn == nil || s.txn.implicit {
		return &Result{
			CommandTag: "COMMIT",
			Notices: []Notice{{
				Severity: "WARNING",
				Code:     "25P01",
				Message:  "tidak ada transaksi aktif",
			}},
		}, nil
	}
	if s.txn.status == txnStatusFailed {
		s.finishSessionTxn(true)
		return &Result{CommandTag: "ROLLBACK"}, nil
	}
	if err := s.commitSessionTxn(ctx); err != nil {
		return nil, err
	}
	return &Result{CommandTag: "COMMIT"}, nil
}

func (s *Session) execRollback() (*Result, error) {
	if s.txn == nil || s.txn.implicit {
		return &Result{
			CommandTag: "ROLLBACK",
			Notices: []Notice{{
				Severity: "WARNING",
				Code:     "25P01",
				Message:  "tidak ada transaksi aktif",
			}},
		}, nil
	}
	s.finishSessionTxn(true)
	return &Result{CommandTag: "ROLLBACK"}, nil
}

func (s *Session) execSetTransaction(st *SetTransactionStmt) (*Result, error) {
	if s.txn == nil {
		return &Result{
			CommandTag: "SET",
			Notices: []Notice{{
				Severity: "WARNING",
				Code:     "25P01",
				Message:  "SET TRANSACTION hanya dapat dipakai dalam transaksi",
			}},
		}, nil
	}
	if s.txn.status == txnStatusFailed {
		return nil, errs.New("IC2011", "transaksi dibatalkan; lakukan ROLLBACK", nil)
	}
	iso, ro, err := resolveTransactionMode(st.Mode, s.txn.isolation, s.txn.readOnly)
	if err != nil {
		return nil, err
	}
	if s.txn.started && ((st.Mode.IsolationSet && iso != s.txn.isolation) || (st.Mode.ReadOnlySet && ro != s.txn.readOnly)) {
		return nil, errs.New("IC2010", "mode transaksi hanya dapat diubah sebelum pernyataan pertama", nil)
	}
	s.txn.isolation = iso
	s.txn.readOnly = ro
	s.txn.wlocks.isolation = iso
	return &Result{CommandTag: "SET"}, nil
}

func (s *Session) executeInTransaction(ctx context.Context, stmt Statement, params []Value, dialect Dialect) (*Result, error) {
	tx := s.txn
	if tx == nil {
		return nil, errs.New("IC2008", "transaksi tidak aktif", nil)
	}
	if isWriteStatement(stmt) && tx.readOnly {
		return nil, errs.New("IC2006", "tulis pada transaksi atau replika read-only", nil)
	}
	switch st := stmt.(type) {
	case *SelectStmt:
		if st == nil {
			return nil, errs.New("IC3001", "SELECT nil", nil)
		}
		tx.started = true
		if err := s.validateSelectLock(st); err != nil {
			return nil, err
		}
		if st.Lock != nil {
			if err := s.lockSelectTable(ctx, st); err != nil {
				return nil, err
			}
		}
		return runTxnStatement(ctx, s, nil, func(run *Session) (*Result, error) {
			return run.execSelect(ctx, st, params)
		})
	case *ConfigStmt:
		return s.execConfig(st)
	case *InsertStmt:
		if st == nil {
			return nil, errs.New("IC3001", "pernyataan INSERT nil", nil)
		}
		tx.started = true
		return runTxnStatement(ctx, s, []QualifiedName{st.Table}, func(run *Session) (*Result, error) {
			return run.execInsert(ctx, st, params)
		})
	case *UpdateStmt:
		if st == nil {
			return nil, errs.New("IC3001", "pernyataan UPDATE nil", nil)
		}
		tx.started = true
		return runTxnStatement(ctx, s, []QualifiedName{st.Table}, func(run *Session) (*Result, error) {
			return run.execUpdate(ctx, st, params)
		})
	case *DeleteStmt:
		if st == nil {
			return nil, errs.New("IC3001", "pernyataan DELETE nil", nil)
		}
		tx.started = true
		return runTxnStatement(ctx, s, []QualifiedName{st.Table}, func(run *Session) (*Result, error) {
			return run.execDelete(ctx, st, params)
		})
	case *CreateTableStmt, *DropTableStmt, *CreateIndexStmt, *DropIndexStmt:
		tx.started = true
		return s.stageTxnDDL(ctx, tx, stmt)
	case *CopyStmt:
		return nil, errs.New("IC3012", "COPY hanya didukung lewat protokol COPY atau API CopyFrom/CopyTo", nil)
	case *PrepareStmt:
		return s.execPrepare(ctx, st, dialect)
	case *ExecuteStmt:
		tx.started = true
		return s.execExecute(ctx, st, params)
	case *DeallocateStmt:
		return s.execDeallocate(ctx, st)
	case nil:
		return nil, errs.New("IC3001", "pernyataan nil", nil)
	default:
		return nil, errs.New("IC3012", fmt.Sprintf("pernyataan %T belum didukung executor", stmt), nil)
	}
}

// handleTransactionControl menjalankan pernyataan kontrol transaksi dan
// melaporkan apakah stmt sudah ditangani.
func (s *Session) handleTransactionControl(ctx context.Context, stmt Statement) (*Result, bool, error) {
	switch st := stmt.(type) {
	case *BeginStmt:
		res, err := s.execBegin(st)
		return res, true, err
	case *CommitStmt:
		res, err := s.execCommit(ctx)
		return res, true, err
	case *RollbackStmt:
		res, err := s.execRollback()
		return res, true, err
	case *SetTransactionStmt:
		res, err := s.execSetTransaction(st)
		return res, true, err
	case *SavepointStmt:
		res, err := s.execSavepoint(st)
		return res, true, err
	case *ReleaseStmt:
		res, err := s.execRelease(st)
		return res, true, err
	case *RollbackToStmt:
		res, err := s.execRollbackTo(st)
		return res, true, err
	default:
		return nil, false, nil
	}
}

// withWriteTargets menjalankan pernyataan tulis di dalam transaksi aktif
// atau autocommit bila Session tidak bertransaksi.
func withWriteTargets[T any](ctx context.Context, s *Session, targets []QualifiedName, fn func(run *Session) (T, error)) (T, error) {
	var zero T
	if s.txn != nil {
		if s.txn.status == txnStatusFailed {
			return zero, errs.New("IC2011", "transaksi dibatalkan; lakukan ROLLBACK", nil)
		}
		if s.txn.readOnly {
			s.txn.status = txnStatusFailed
			return zero, errs.New("IC2006", "tulis pada transaksi atau replika read-only", nil)
		}
		s.txn.started = true
		res, err := runTxnStatement(ctx, s, targets, fn)
		if err != nil && s.txn != nil && s.txn.status == txnStatusActive {
			s.txn.status = txnStatusFailed
		}
		return res, err
	}
	return writeStatementTargets(ctx, s, targets, fn)
}

// withReadStatement menjalankan pembacaan di dalam transaksi aktif atau
// snapshot autocommit.
func withReadStatement[T any](ctx context.Context, s *Session, fn func(run *Session) (T, error)) (T, error) {
	var zero T
	if s.txn != nil {
		if s.txn.status == txnStatusFailed {
			return zero, errs.New("IC2011", "transaksi dibatalkan; lakukan ROLLBACK", nil)
		}
		s.txn.started = true
		res, err := runTxnStatement(ctx, s, nil, fn)
		if err != nil && s.txn != nil && s.txn.status == txnStatusActive {
			s.txn.status = txnStatusFailed
		}
		return res, err
	}
	return readSnapshot(s, fn)
}
