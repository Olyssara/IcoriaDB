package txn

import (
	"errors"
	"fmt"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/mvcc"
)

const (
	// DefaultMaxTransactionAge adalah umur maksimum transaksi pada Manager
	// default sebelum operasi berikutnya meng-abort transaksi.
	DefaultMaxTransactionAge = 5 * time.Minute
	// DefaultMaxTransactionWrites adalah jumlah maksimum kunci berbeda yang
	// dapat disangga dalam satu transaksi pada Manager default.
	DefaultMaxTransactionWrites = 100000
	// DefaultMaxTransactionBytes adalah jumlah maksimum byte kunci+nilai
	// yang disangga dalam satu transaksi pada Manager default.
	DefaultMaxTransactionBytes = 64 << 20
)

var (
	// ErrTxnExpired menandai transaksi yang melewati umur maksimum; transaksi
	// sudah di-abort saat error ini dikembalikan.
	ErrTxnExpired = errors.New("txn: batas umur transaksi terlampaui")
	// ErrTxnTooLarge menandai Set/Delete yang akan melewati batas jumlah
	// kunci atau byte buffer tulisan; buffer transaksi tidak berubah.
	ErrTxnTooLarge = errors.New("txn: batas ukuran transaksi terlampaui")
	// ErrInvalidLimits menandai konfigurasi batas transaksi negatif.
	ErrInvalidLimits = errors.New("txn: batas transaksi tidak valid")
)

// TransactionLimits batas umur dan ukuran transaksi. Nilai nol berarti
// tidak dibatasi untuk field tersebut.
type TransactionLimits struct {
	// MaxAge umur maksimum sejak Begin; nol berarti tanpa batas umur.
	MaxAge time.Duration
	// MaxWrites jumlah maksimum kunci berbeda dalam buffer tulisan; nol
	// berarti tanpa batas.
	MaxWrites int
	// MaxBytes jumlah maksimum byte kunci+nilai dalam buffer tulisan; nol
	// berarti tanpa batas.
	MaxBytes int
}

// DefaultTransactionLimits mengembalikan batas default Manager.
func DefaultTransactionLimits() TransactionLimits {
	return TransactionLimits{
		MaxAge:    DefaultMaxTransactionAge,
		MaxWrites: DefaultMaxTransactionWrites,
		MaxBytes:  DefaultMaxTransactionBytes,
	}
}

// Validate memeriksa nilai batas tidak negatif.
func (l TransactionLimits) Validate() error {
	if l.MaxAge < 0 {
		return fmt.Errorf("%w: MaxAge=%s", ErrInvalidLimits, l.MaxAge)
	}
	if l.MaxWrites < 0 {
		return fmt.Errorf("%w: MaxWrites=%d", ErrInvalidLimits, l.MaxWrites)
	}
	if l.MaxBytes < 0 {
		return fmt.Errorf("%w: MaxBytes=%d", ErrInvalidLimits, l.MaxBytes)
	}
	return nil
}

// ManagerOptions konfigurasi Manager. Clock dipakai untuk batas umur
// transaksi (default env.RealClock); Limits nol berarti tanpa batas.
type ManagerOptions struct {
	Clock  env.Clock
	Limits TransactionLimits
}

// NewManagerWithOptions membuat Manager dengan batas transaksi dan jam
// pengukuran umur eksplisit. Mengembalikan ErrInvalidLimits bila batas
// negatif.
func NewManagerWithOptions(clock *mvcc.Clock, opts ManagerOptions) (*Manager, error) {
	if err := opts.Limits.Validate(); err != nil {
		return nil, err
	}
	if clock == nil {
		clock = mvcc.NewClock(nil)
	}
	if opts.Clock == nil {
		opts.Clock = env.RealClock{}
	}
	return &Manager{
		clock:     clock,
		txClock:   opts.Clock,
		limits:    opts.Limits,
		store:     mvcc.NewStore(),
		locks:     NewLockManager(),
		ssiActive: make(map[uint64]mvcc.Timestamp),
	}, nil
}

// NewManagerWithLimits membuat Manager dengan batas transaksi tertentu dan
// jam pengukuran umur nyata. Batas nol berarti tanpa batas.
func NewManagerWithLimits(clock *mvcc.Clock, limits TransactionLimits) (*Manager, error) {
	return NewManagerWithOptions(clock, ManagerOptions{Limits: limits})
}

// Limits mengembalikan batas transaksi aktif Manager.
func (m *Manager) Limits() TransactionLimits {
	if m == nil {
		return TransactionLimits{}
	}
	return m.limits
}

// checkLimits meng-abort transaksi yang sudah melewati MaxAge dan
// mengembalikan ErrTxnExpired; pemanggil wajib memastikan transaksi aktif.
func (t *Txn) checkLimits() error {
	lim := t.manager.limits
	if lim.MaxAge <= 0 {
		return nil
	}
	age := t.manager.txClock.Since(t.started)
	if age < lim.MaxAge {
		return nil
	}
	t.abort()
	return fmt.Errorf("%w: umur=%s batas=%s", ErrTxnExpired, age, lim.MaxAge)
}

// checkWriteSize memvalidasi penambahan/perubahan satu tulisan tanpa
// mengubah buffer. Nilai yang dikembalikan adalah total byte baru buffer.
func (t *Txn) checkWriteSize(k string, op writeOp) (int, error) {
	lim := t.manager.limits
	existing, exists := t.writes[k]
	if lim.MaxWrites > 0 && !exists && len(t.writes) >= lim.MaxWrites {
		return t.writeBytes, fmt.Errorf("%w: jumlah kunci=%d batas=%d",
			ErrTxnTooLarge, len(t.writes)+1, lim.MaxWrites)
	}
	oldBytes := 0
	if exists {
		oldBytes = len(existing.key) + len(existing.value)
	}
	total := t.writeBytes - oldBytes + len(op.key) + len(op.value)
	if lim.MaxBytes > 0 && total > lim.MaxBytes {
		return t.writeBytes, fmt.Errorf("%w: ukuran=%d batas=%d",
			ErrTxnTooLarge, total, lim.MaxBytes)
	}
	return total, nil
}
