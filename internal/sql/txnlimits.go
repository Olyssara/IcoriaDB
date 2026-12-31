package sql

import (
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/txn"
)

const (
	// DefaultIdleInTransactionTimeout adalah batas diam transaksi eksplisit
	// sebelum pengawas me-rollback dan memutus sesi (25P03).
	DefaultIdleInTransactionTimeout = 5 * time.Minute
	// DefaultMaxTransactionAge adalah umur maksimum transaksi SQL sebelum
	// pengawas me-rollback (IC2005).
	DefaultMaxTransactionAge = time.Hour
)

// BatchCapProvider antarmuka opsional Store yang melaporkan kapasitas batch
// engine maksimum (0 berarti tanpa batas).
type BatchCapProvider interface {
	MaxBatchBytes() int64
}

// SessionTxnConfig konfigurasi batas transaksi SQL satu Session. Nilai nol
// pada Limits berarti tanpa batas untuk field tersebut; IdleTimeout nol
// menonaktifkan pengawas idle.
type SessionTxnConfig struct {
	Limits      txn.TransactionLimits
	IdleTimeout time.Duration
	Clock       env.Clock
}

// DefaultSessionTxnConfig mengembalikan batas default Session: umur 1 jam,
// idle 5 menit, 100.000 kunci, dan 64 MiB write set (dibatasi kapasitas
// batch engine bila lebih kecil).
func DefaultSessionTxnConfig() SessionTxnConfig {
	return SessionTxnConfig{
		Limits: txn.TransactionLimits{
			MaxAge:    DefaultMaxTransactionAge,
			MaxWrites: txn.DefaultMaxTransactionWrites,
			MaxBytes:  txn.DefaultMaxTransactionBytes,
		},
		IdleTimeout: DefaultIdleInTransactionTimeout,
		Clock:       env.RealClock{},
	}
}

func validateSessionTxnConfig(cfg SessionTxnConfig) error {
	if err := cfg.Limits.Validate(); err != nil {
		return errs.New("IC2004", "batas transaksi SQL tidak valid", err)
	}
	if cfg.IdleTimeout < 0 {
		return errs.New("IC2004", "idle_in_transaction_timeout tidak boleh negatif", nil)
	}
	return nil
}

// SetTransactionConfig memasang konfigurasi transaksi untuk transaksi baru
// pada Session. Transaksi yang sedang aktif memakai batas saat dimulai.
func (s *Session) SetTransactionConfig(cfg SessionTxnConfig) error {
	if s == nil {
		return errs.New("IC2004", "Session nil", nil)
	}
	if err := validateSessionTxnConfig(cfg); err != nil {
		return err
	}
	if cfg.Clock == nil {
		cfg.Clock = env.RealClock{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.txnConfig = cfg
	return nil
}

// SetTransactionLimits mengubah Limits tanpa mengubah IdleTimeout/Clock.
func (s *Session) SetTransactionLimits(limits txn.TransactionLimits) error {
	if s == nil {
		return errs.New("IC2004", "Session nil", nil)
	}
	s.mu.Lock()
	cfg := s.txnConfig
	s.mu.Unlock()
	cfg.Limits = limits
	return s.SetTransactionConfig(cfg)
}

// SetIdleInTransactionTimeout mengubah IdleTimeout tanpa mengubah Limits.
func (s *Session) SetIdleInTransactionTimeout(d time.Duration) error {
	if s == nil {
		return errs.New("IC2004", "Session nil", nil)
	}
	s.mu.Lock()
	cfg := s.txnConfig
	s.mu.Unlock()
	cfg.IdleTimeout = d
	return s.SetTransactionConfig(cfg)
}

// SetTransactionClock memasang sumber waktu untuk batas umur/idle transaksi.
func (s *Session) SetTransactionClock(clock env.Clock) error {
	if s == nil {
		return errs.New("IC2004", "Session nil", nil)
	}
	if clock == nil {
		clock = env.RealClock{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.txnConfig.Clock = clock
	return nil
}

// TransactionConfig menyalin konfigurasi transaksi Session.
func (s *Session) TransactionConfig() SessionTxnConfig {
	if s == nil {
		return DefaultSessionTxnConfig()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.txnConfig
}

// TransactionTimeouts mengembalikan idle timeout dan umur maksimum untuk
// pengawas; nol berarti tidak dibatasi.
func (s *Session) TransactionTimeouts() (idle, maxAge time.Duration) {
	if s == nil {
		return 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.txnConfig.IdleTimeout, s.txnConfig.Limits.MaxAge
}

// effectiveMaxBytes menerapkan batas efektif min(txn_max_size, kapasitas
// batch engine) agar pelanggaran dilaporkan saat pernyataan, bukan COMMIT.
func (s *Session) effectiveMaxBytes(configured int64) int64 {
	if s.batchCap > 0 && (configured == 0 || s.batchCap < configured) {
		return s.batchCap
	}
	return configured
}

// configureTxnStore memasang batas write set pada TxnStore milik transaksi.
func (s *Session) configureTxnStore(st *TxnStore) {
	if s == nil || st == nil {
		return
	}
	limits := s.txnConfig.Limits
	st.setLimits(limits.MaxWrites, s.effectiveMaxBytes(int64(limits.MaxBytes)))
}

func (s *Session) txnNow() time.Time {
	if s.txnConfig.Clock == nil {
		return env.RealClock{}.Now()
	}
	return s.txnConfig.Clock.Now()
}

// expiredTxnError memeriksa batas idle dan umur transaksi aktif.
func (s *Session) expiredTxnError(tx *sessionTxn, now time.Time) error {
	if tx == nil {
		return nil
	}
	if tx.idleTimeout > 0 && !tx.lastActivity.IsZero() && now.Sub(tx.lastActivity) >= tx.idleTimeout {
		return errs.New("IC4003", "timeout idle dalam transaksi", txn.ErrTxnExpired)
	}
	if tx.limits.MaxAge > 0 && !tx.startedAt.IsZero() && now.Sub(tx.startedAt) >= tx.limits.MaxAge {
		return errs.New("IC2005", "transaksi melebihi max_txn_age", txn.ErrTxnExpired)
	}
	return nil
}

// checkSessionTxnTimeouts dijalankan di awal setiap pernyataan saat lock
// Session dipegang. Transaksi yang kedaluwarsa langsung di-abort agar kunci
// dan snapshot dilepas.
func (s *Session) checkSessionTxnTimeouts(now time.Time) error {
	if s.txn == nil {
		return nil
	}
	if err := s.expiredTxnError(s.txn, now); err != nil {
		s.finishSessionTxn(true)
		return err
	}
	s.txn.lastActivity = now
	return nil
}

// touchTransactionActivityLocked menandai transaksi masih aktif bekerja.
// Dipakai setelah operasi panjang yang tidak melewati executeStmt.
func (s *Session) touchTransactionActivityLocked() {
	if s != nil && s.txn != nil {
		s.txn.lastActivity = s.txnNow()
	}
}

// SetWireActive menandai bahwa handler protokol sedang memproses satu pesan
// klien, termasuk menulis hasilnya. Pengawas tidak me-rollback transaksi pada
// fase ini karena waktu pemrosesan bukan idle dan penulisan protokol tidak
// boleh bersaing dengan pembatalan dari goroutine lain.
func (s *Session) SetWireActive(active bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wireActive = active
	if !active && s.txn != nil {
		s.txn.lastActivity = s.txnNow()
	}
}

// WireActive melaporkan apakah handler protokol sedang memproses pesan.
func (s *Session) WireActive() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wireActive
}

// ExpireTransactionIfTimedOut dipanggil pengawas aktif. Bila transaksi
// melewati idle_in_transaction_timeout atau max_txn_age, transaksi di-rollback,
// kunci/snapshot dilepas, dan error fatal dicatat untuk dikirim wire pada
// pesan berikutnya. Mengembalikan error yang sama.
func (s *Session) ExpireTransactionIfTimedOut(now time.Time) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.txn == nil || s.wireActive {
		return nil
	}
	err := s.expiredTxnError(s.txn, now)
	if err == nil {
		return nil
	}
	s.finishSessionTxn(true)
	s.fatalErr = err
	return err
}

// ConsumeFatalError mengambil dan menghapus error fatal tertunda dari
// pengawas timeout.
func (s *Session) ConsumeFatalError() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.fatalErr
	s.fatalErr = nil
	return err
}
