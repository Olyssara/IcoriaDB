package txn

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/mvcc"
)

func newOptionsManager(t *testing.T, seed uint64, limits TransactionLimits) (*Manager, *env.SimEnv) {
	t.Helper()
	sim := env.NewSim(seed)
	sim.Advance(time.Second)
	m, err := NewManagerWithOptions(mvcc.NewClock(sim.Clock()), ManagerOptions{
		Clock:  sim.Clock(),
		Limits: limits,
	})
	if err != nil {
		t.Fatalf("NewManagerWithOptions: %v", err)
	}
	return m, sim
}

func TestTransactionLimits_validasiDanDefault(t *testing.T) {
	bad := []TransactionLimits{
		{MaxAge: -time.Second},
		{MaxWrites: -1},
		{MaxBytes: -1},
	}
	for _, lim := range bad {
		if err := lim.Validate(); !errors.Is(err, ErrInvalidLimits) {
			t.Fatalf("Validate(%+v) = %v, mau ErrInvalidLimits", lim, err)
		}
		if _, err := NewManagerWithOptions(nil, ManagerOptions{Limits: lim}); !errors.Is(err, ErrInvalidLimits) {
			t.Fatalf("NewManagerWithOptions(%+v) = %v, mau ErrInvalidLimits", lim, err)
		}
		if _, err := NewManagerWithLimits(nil, lim); !errors.Is(err, ErrInvalidLimits) {
			t.Fatalf("NewManagerWithLimits(%+v) = %v, mau ErrInvalidLimits", lim, err)
		}
	}
	m := NewManager(nil)
	want := DefaultTransactionLimits()
	if m.Limits() != want {
		t.Fatalf("Limits default = %+v, mau %+v", m.Limits(), want)
	}
	unlimited, err := NewManagerWithLimits(nil, TransactionLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if unlimited.Limits() != (TransactionLimits{}) {
		t.Fatalf("Limits nol = %+v, mau nol", unlimited.Limits())
	}
	var nilM *Manager
	if nilM.Limits() != (TransactionLimits{}) {
		t.Fatalf("Limits manager nil = %+v", nilM.Limits())
	}
}

func TestTxn_limitJumlahTulisan(t *testing.T) {
	m, err := NewManagerWithLimits(nil, TransactionLimits{MaxWrites: 2})
	if err != nil {
		t.Fatal(err)
	}
	tx := m.Begin()
	mustSet(t, tx, "a", "1")
	mustSet(t, tx, "b", "2")
	if err := tx.Set([]byte("c"), []byte("3")); !errors.Is(err, ErrTxnTooLarge) {
		t.Fatalf("Set c = %v, mau ErrTxnTooLarge", err)
	}
	mustNotFound(t, tx, "c")
	// Mengubah kunci yang sudah ada tidak menambah jumlah kunci.
	mustSet(t, tx, "a", "9")
	// Menghapus kunci yang sudah ada juga tidak menambah jumlah kunci.
	mustDelete(t, tx, "b")
	if err := tx.Delete([]byte("c")); !errors.Is(err, ErrTxnTooLarge) {
		t.Fatalf("Delete c = %v, mau ErrTxnTooLarge", err)
	}
	// Kunci yang dihapus tetap di buffer sampai commit, sehingga masih penuh.
	if err := tx.Set([]byte("d"), []byte("4")); !errors.Is(err, ErrTxnTooLarge) {
		t.Fatalf("Set d = %v, mau ErrTxnTooLarge", err)
	}
	mustCommit(t, tx)
	check := m.Begin()
	mustGet(t, check, "a", "9")
	mustNotFound(t, check, "b")
	mustNotFound(t, check, "c")
	mustNotFound(t, check, "d")

	// Savepoint memulihkan jumlah kunci sehingga ruang dapat dipakai lagi.
	sp := m.Begin()
	mustSet(t, sp, "a", "1")
	mustSavepoint(t, sp, "sp")
	mustSet(t, sp, "b", "2")
	if err := sp.Set([]byte("c"), []byte("3")); !errors.Is(err, ErrTxnTooLarge) {
		t.Fatalf("Set c sebelum rollback = %v, mau ErrTxnTooLarge", err)
	}
	mustRollbackTo(t, sp, "sp")
	mustNotFound(t, sp, "b")
	mustSet(t, sp, "c", "3")
	mustCommit(t, sp)
	check2 := m.Begin()
	mustGet(t, check2, "a", "1")
	mustGet(t, check2, "c", "3")
}

func TestTxn_limitByteBuffer(t *testing.T) {
	m, err := NewManagerWithLimits(nil, TransactionLimits{MaxBytes: 5})
	if err != nil {
		t.Fatal(err)
	}
	tx := m.Begin()
	// key "a" (1) + value "1234" (4) = 5 byte, tepat di batas.
	mustSet(t, tx, "a", "1234")
	if err := tx.Set([]byte("b"), nil); !errors.Is(err, ErrTxnTooLarge) {
		t.Fatalf("Set b = %v, mau ErrTxnTooLarge", err)
	}
	mustNotFound(t, tx, "b")
	if err := tx.Delete([]byte("b")); !errors.Is(err, ErrTxnTooLarge) {
		t.Fatalf("Delete b = %v, mau ErrTxnTooLarge", err)
	}
	// Menimpa nilai dengan lebih pendek mengurangi pemakaian byte.
	mustSet(t, tx, "a", "1")
	mustSet(t, tx, "b", "xy") // 1+1 + 1+2 = 5
	mustDelete(t, tx, "a")    // hanya key "b" (1) + "xy" (2) = 3
	mustSet(t, tx, "c", "")   // key "c" (1) => 4
	mustCommit(t, tx)
	check := m.Begin()
	mustGet(t, check, "b", "xy")
	mustGet(t, check, "c", "")
	mustNotFound(t, check, "a")

	// Savepoint memulihkan pemakaian byte sebelum perubahan.
	m2, err := NewManagerWithLimits(nil, TransactionLimits{MaxBytes: 5})
	if err != nil {
		t.Fatal(err)
	}
	sp := m2.Begin()
	mustSet(t, sp, "a", "1234")
	mustSavepoint(t, sp, "sp")
	mustDelete(t, sp, "a")
	mustSet(t, sp, "b", "xxx")
	if _, err := sp.Get([]byte("b")); err != nil {
		t.Fatalf("Get b sebelum rollback: %v", err)
	}
	mustRollbackTo(t, sp, "sp")
	mustGet(t, sp, "a", "1234")
	mustNotFound(t, sp, "b")
	if err := sp.Set([]byte("b"), []byte("x")); !errors.Is(err, ErrTxnTooLarge) {
		t.Fatalf("Set b setelah rollback = %v, mau ErrTxnTooLarge", err)
	}
	mustCommit(t, sp)
}

func TestTxn_maxAge_mengabortDanMelepasResource(t *testing.T) {
	for _, level := range []IsolationLevel{RepeatableRead, Serializable} {
		t.Run(level.String(), func(t *testing.T) {
			m, sim := newOptionsManager(t, 811, TransactionLimits{MaxAge: time.Second})
			seed := m.Begin()
			mustSet(t, seed, "x", "0")
			mustCommit(t, seed)
			c1 := m.LastCommit()

			tx, err := m.BeginWithIsolation(level)
			if err != nil {
				t.Fatal(err)
			}
			if tx.SnapshotTimestamp() != c1 {
				t.Fatalf("snapshot = %s, mau %s", tx.SnapshotTimestamp(), c1)
			}
			writer := m.Begin()
			mustSet(t, writer, "x", "1")
			mustCommit(t, writer)
			c2 := m.LastCommit()
			mustSet(t, tx, "y", "1")
			mustLock(t, tx, "k", LockExclusive, WaitBlock)
			if stats, err := m.GC(); err != nil || stats.Watermark != c1 {
				t.Fatalf("GC sebelum kedaluwarsa = %+v, %v; mau watermark %s", stats, err, c1)
			}

			// Tepat pada batas umur transaksi dianggap kedaluwarsa.
			sim.Advance(time.Second)
			if _, err := tx.Get([]byte("x")); !errors.Is(err, ErrTxnExpired) {
				t.Fatalf("Get setelah kedaluwarsa = %v, mau ErrTxnExpired", err)
			}
			if err := tx.Commit(); !errors.Is(err, ErrTxnClosed) {
				t.Fatalf("Commit setelah abort = %v, mau ErrTxnClosed", err)
			}
			// Tulisan transaksi kedaluwarsa tidak boleh diterapkan.
			check := m.Begin()
			mustGet(t, check, "x", "1")
			mustNotFound(t, check, "y")
			// Kunci dilepas dan pin GC dilepas.
			other := m.Begin()
			mustLock(t, other, "k", LockExclusive, WaitNoWait)
			if m.ssiActive != nil {
				m.ssiMu.Lock()
				_, stillActive := m.ssiActive[tx.id]
				m.ssiMu.Unlock()
				if stillActive {
					t.Fatal("transaksi kedaluwarsa masih terdaftar di SSI")
				}
			}
			stats, err := m.GC()
			if err != nil {
				t.Fatal(err)
			}
			if stats.Watermark != c2 {
				t.Fatalf("GC setelah kedaluwarsa = %+v, mau watermark %s", stats, c2)
			}
			other.Rollback()
			check.Rollback()
		})
	}
}

func TestTxn_maxAge_berlakuPadaSemuaOperasi(t *testing.T) {
	type operation struct {
		name  string
		run   func(tx *Txn) error
		setup func(t *testing.T, tx *Txn)
	}
	ops := []operation{
		{name: "Get", run: func(tx *Txn) error { _, err := tx.Get([]byte("a")); return err }},
		{name: "Set", run: func(tx *Txn) error { return tx.Set([]byte("a"), []byte("1")) }},
		{name: "Delete", run: func(tx *Txn) error { return tx.Delete([]byte("a")) }},
		{name: "Scan", run: func(tx *Txn) error { _, err := tx.Scan(nil, nil); return err }},
		{name: "Lock", run: func(tx *Txn) error {
			return tx.Lock(context.Background(), []byte("k"), LockExclusive, WaitNoWait)
		}},
		{name: "Savepoint", run: func(tx *Txn) error { return tx.Savepoint("sp") }},
		{
			name:  "RollbackToSavepoint",
			setup: func(t *testing.T, tx *Txn) { mustSavepoint(t, tx, "sp") },
			run:   func(tx *Txn) error { return tx.RollbackToSavepoint("sp") },
		},
		{
			name:  "ReleaseSavepoint",
			setup: func(t *testing.T, tx *Txn) { mustSavepoint(t, tx, "sp") },
			run:   func(tx *Txn) error { return tx.ReleaseSavepoint("sp") },
		},
		{name: "Commit", run: func(tx *Txn) error { return tx.Commit() }},
	}
	for i, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			m, sim := newOptionsManager(t, uint64(820+i), TransactionLimits{MaxAge: time.Second})
			tx := m.Begin()
			if op.setup != nil {
				op.setup(t, tx)
			}
			// Sebelum batas, transaksi masih menerima tulisan.
			sim.Advance(999 * time.Millisecond)
			if err := tx.Set([]byte("ok"), []byte("1")); err != nil {
				t.Fatalf("Set sebelum kedaluwarsa: %v", err)
			}
			sim.Advance(time.Millisecond)
			err := op.run(tx)
			if !errors.Is(err, ErrTxnExpired) {
				t.Fatalf("%s setelah batas = %v, mau ErrTxnExpired", op.name, err)
			}
			if err := tx.Set([]byte("late"), []byte("1")); !errors.Is(err, ErrTxnClosed) {
				t.Fatalf("Set setelah kedaluwarsa = %v, mau ErrTxnClosed", err)
			}
			if _, err := m.GC(); err != nil {
				t.Fatalf("GC setelah transaksi kedaluwarsa: %v", err)
			}
		})
	}
}

func TestTxn_maxAge_umurNormalDanRollbackTetapMelepasPin(t *testing.T) {
	m, sim := newOptionsManager(t, 850, TransactionLimits{MaxAge: time.Second})
	seed := m.Begin()
	mustSet(t, seed, "a", "0")
	mustCommit(t, seed)
	c1 := m.LastCommit()

	tx := m.Begin()
	sim.Advance(500 * time.Millisecond)
	mustGet(t, tx, "a", "0")
	writer := m.Begin()
	mustSet(t, writer, "a", "1")
	mustCommit(t, writer)
	c2 := m.LastCommit()
	if stats, err := m.GC(); err != nil || stats.Watermark != c1 {
		t.Fatalf("GC saat tx aktif = %+v, %v; mau watermark %s", stats, err, c1)
	}

	// Rollback tetap melepas pin tanpa menuntut pemeriksaan umur.
	sim.Advance(time.Second)
	tx.Rollback()
	stats, err := m.GC()
	if err != nil {
		t.Fatal(err)
	}
	if stats.Watermark != c2 {
		t.Fatalf("GC setelah rollback = %+v, mau watermark %s", stats, c2)
	}
}

func TestTxn_maxAge_serializableCommitKedaluwarsa(t *testing.T) {
	m, sim := newOptionsManager(t, 860, TransactionLimits{MaxAge: time.Second})
	seed := m.Begin()
	mustSet(t, seed, "x", "0")
	mustCommit(t, seed)

	tx, err := m.BeginWithIsolation(Serializable)
	if err != nil {
		t.Fatal(err)
	}
	mustSet(t, tx, "y", "1")
	mustLock(t, tx, "k", LockExclusive, WaitNoWait)

	writer := m.Begin()
	mustSet(t, writer, "x", "1")
	mustCommit(t, writer)
	last := m.LastCommit()

	sim.Advance(time.Second)
	if err := tx.Commit(); !errors.Is(err, ErrTxnExpired) {
		t.Fatalf("Commit Serializable kedaluwarsa = %v, mau ErrTxnExpired", err)
	}
	check := m.Begin()
	mustGet(t, check, "x", "1")
	mustNotFound(t, check, "y")
	check.Rollback()

	other := m.Begin()
	mustLock(t, other, "k", LockExclusive, WaitNoWait)
	other.Rollback()

	m.ssiMu.Lock()
	_, stillActive := m.ssiActive[tx.id]
	m.ssiMu.Unlock()
	if stillActive {
		t.Fatal("transaksi Serializable kedaluwarsa masih terdaftar di SSI")
	}
	stats, err := m.GC()
	if err != nil {
		t.Fatal(err)
	}
	if stats.Watermark != last {
		t.Fatalf("GC watermark = %s, mau %s", stats.Watermark, last)
	}
}
