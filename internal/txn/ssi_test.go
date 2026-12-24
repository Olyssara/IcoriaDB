package txn

import (
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/mvcc"
)

func beginSerializable(t *testing.T, m *Manager) *Txn {
	t.Helper()
	tx, err := m.BeginWithIsolation(Serializable)
	if err != nil {
		t.Fatalf("BeginWithIsolation(Serializable) error: %v", err)
	}
	return tx
}

func mustSerializationFailure(t *testing.T, tx *Txn) {
	t.Helper()
	err := tx.Commit()
	if !errors.Is(err, ErrSerializationFailure) {
		t.Fatalf("Commit serializable = %v, mau ErrSerializationFailure", err)
	}
	if tx.CommitTimestamp() != 0 {
		t.Fatalf("CommitTimestamp transaksi gagal = %s", tx.CommitTimestamp())
	}
	if _, err := tx.Get([]byte("a")); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Get setelah gagal SSI = %v, mau ErrTxnClosed", err)
	}
	if err := tx.Commit(); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Commit ulang setelah gagal SSI = %v, mau ErrTxnClosed", err)
	}
}

func TestTxn_serializable_mencegahWriteSkew(t *testing.T) {
	for _, first := range []int{1, 2} {
		t.Run(fmt.Sprintf("commit_pertama_tx%d", first), func(t *testing.T) {
			m := newTestManager(201)
			setup := m.Begin()
			mustSet(t, setup, "a", "1")
			mustSet(t, setup, "b", "1")
			mustCommit(t, setup)

			tx1 := beginSerializable(t, m)
			tx2 := beginSerializable(t, m)
			mustGet(t, tx1, "a", "1")
			mustGet(t, tx1, "b", "1")
			mustGet(t, tx2, "a", "1")
			mustGet(t, tx2, "b", "1")
			mustSet(t, tx1, "a", "0")
			mustSet(t, tx2, "b", "0")

			if first == 1 {
				mustCommit(t, tx1)
				mustSerializationFailure(t, tx2)
			} else {
				mustCommit(t, tx2)
				mustSerializationFailure(t, tx1)
			}

			check := m.Begin()
			if first == 1 {
				mustGet(t, check, "a", "0")
				mustGet(t, check, "b", "1")
			} else {
				mustGet(t, check, "a", "1")
				mustGet(t, check, "b", "0")
			}
		})
	}
}

func TestTxn_serializable_scanRangeDanAbsenMencegahAnomali(t *testing.T) {
	m := newTestManager(202)
	setup := m.Begin()
	mustSet(t, setup, "a", "0")
	mustSet(t, setup, "z", "0")
	mustCommit(t, setup)

	// T1 membaca rentang [a,m) yang mencakup kunci yang ditulis T2, dan
	// menulis kunci di luar rentang yang dibaca T2.
	tx1 := beginSerializable(t, m)
	tx2 := beginSerializable(t, m)
	lower := []byte("a")
	upper := []byte("m")
	if _, err := tx1.Scan(lower, upper); err != nil {
		t.Fatal(err)
	}
	// Mutasi buffer batas setelah Scan tidak boleh mengubah read set.
	lower[0], upper[0] = 'z', 'z'
	mustNotFound(t, tx2, "x")
	mustSet(t, tx1, "x", "1")
	mustSet(t, tx2, "b", "1")
	mustCommit(t, tx1)
	mustSerializationFailure(t, tx2)

	// Get kunci yang tidak ada tetap dicatat sebagai pembacaan predikat.
	tx3 := beginSerializable(t, m)
	tx4 := beginSerializable(t, m)
	mustNotFound(t, tx3, "absent")
	mustGet(t, tx4, "a", "0")
	mustSet(t, tx3, "a", "1")
	mustSet(t, tx4, "absent", "1")
	mustCommit(t, tx3)
	mustSerializationFailure(t, tx4)

	check := m.Begin()
	mustGet(t, check, "x", "1")
	mustNotFound(t, check, "absent")
	mustGet(t, check, "a", "1")
}

func TestTxn_serializable_readOnlyAnomaly(t *testing.T) {
	m := newTestManager(203)
	setup := m.Begin()
	mustSet(t, setup, "x", "0")
	mustSet(t, setup, "y", "0")
	mustCommit(t, setup)

	tx1 := beginSerializable(t, m)
	tx2 := beginSerializable(t, m)
	mustGet(t, tx1, "x", "0")
	mustSet(t, tx1, "x", "1")
	mustGet(t, tx2, "x", "0")
	mustGet(t, tx2, "y", "0")
	mustSet(t, tx2, "y", "1")

	mustCommit(t, tx1)

	// Read-only dimulai setelah tx1 commit tetapi sebelum tx2 commit:
	// melihat x=1 (dari tx1) dan y=0 (sebelum tx2), lalu membentuk siklus
	// tx2 -> tx1 -> readOnly -> tx2 ketika commit setelah tx2.
	readOnly := beginSerializable(t, m)
	mustGet(t, readOnly, "x", "1")
	mustGet(t, readOnly, "y", "0")
	mustCommit(t, tx2)
	mustSerializationFailure(t, readOnly)

	// Read-only yang membaca setelah semua commit konsisten boleh selesai.
	okReadOnly := beginSerializable(t, m)
	mustGet(t, okReadOnly, "x", "1")
	mustGet(t, okReadOnly, "y", "1")
	if err := okReadOnly.Commit(); err != nil {
		t.Fatalf("read-only konsisten error: %v", err)
	}
	if okReadOnly.CommitTimestamp() != 0 {
		t.Fatalf("read-only CommitTimestamp = %s, mau 0", okReadOnly.CommitTimestamp())
	}
	check := m.Begin()
	mustGet(t, check, "x", "1")
	mustGet(t, check, "y", "1")
}

func TestTxn_serializable_skenarioValidTetapCommit(t *testing.T) {
	m := newTestManager(204)
	setup := m.Begin()
	mustSet(t, setup, "a", "0")
	mustSet(t, setup, "b", "0")
	mustCommit(t, setup)

	// Dua penulis buta pada kunci berbeda tidak saling bergantung.
	tx1 := beginSerializable(t, m)
	tx2 := beginSerializable(t, m)
	mustSet(t, tx1, "a", "1")
	mustSet(t, tx2, "b", "1")
	mustCommit(t, tx1)
	mustCommit(t, tx2)

	// T2 membaca versi lama a lalu menulis b; commit T1 lebih dulu sah
	// dengan urutan serial T2 sebelum T1.
	tx3 := beginSerializable(t, m)
	tx4 := beginSerializable(t, m)
	mustGet(t, tx3, "a", "1")
	mustSet(t, tx3, "b", "2")
	mustGet(t, tx4, "a", "1")
	mustSet(t, tx4, "a", "2")
	mustCommit(t, tx4)
	mustCommit(t, tx3)

	// Transaksi tanpa tulis tidak mengubah LastCommit.
	before := m.LastCommit()
	ro := beginSerializable(t, m)
	mustGet(t, ro, "a", "2")
	mustGet(t, ro, "b", "2")
	mustCommit(t, ro)
	if m.LastCommit() != before {
		t.Fatalf("read-only mengubah LastCommit: %s -> %s", before, m.LastCommit())
	}

	// First-committer-wins tetap berlaku untuk penulis buta kunci sama.
	wa := beginSerializable(t, m)
	wb := beginSerializable(t, m)
	mustSet(t, wa, "a", "3")
	mustSet(t, wb, "a", "4")
	mustCommit(t, wa)
	if err := wb.Commit(); !errors.Is(err, ErrWriteConflict) {
		t.Fatalf("Commit wb = %v, mau ErrWriteConflict", err)
	}
	check := m.Begin()
	mustGet(t, check, "a", "3")
	mustGet(t, check, "b", "2")
}

func TestTxn_serializable_rollbackMembersihkanRegistry(t *testing.T) {
	m := newTestManager(205)
	tx := beginSerializable(t, m)
	mustNotFound(t, tx, "a")
	m.ssiMu.Lock()
	if _, ok := m.ssiActive[tx.id]; !ok {
		m.ssiMu.Unlock()
		t.Fatal("transaksi serializable tidak terdaftar aktif")
	}
	m.ssiMu.Unlock()
	tx.Rollback()
	m.ssiMu.Lock()
	if _, ok := m.ssiActive[tx.id]; ok {
		m.ssiMu.Unlock()
		t.Fatal("transaksi rollback masih terdaftar aktif")
	}
	if len(m.ssiCommitted) != 0 {
		m.ssiMu.Unlock()
		t.Fatalf("record SSI tersisa setelah rollback: %d", len(m.ssiCommitted))
	}
	m.ssiMu.Unlock()

	// Deadlock lock manager juga mengabort transaksi dan melepas registry.
	holder := beginSerializable(t, m)
	other := beginSerializable(t, m)
	ctx := t.Context()
	mustLock(t, holder, "k1", LockExclusive, WaitBlock)
	mustLock(t, other, "k2", LockExclusive, WaitBlock)
	done := make(chan error, 1)
	go func() {
		done <- holder.Lock(ctx, []byte("k2"), LockExclusive, WaitBlock)
	}()
	waitForWaiter(t, m.LockManager(), holder.id)
	if err := other.Lock(ctx, []byte("k1"), LockExclusive, WaitBlock); !errors.Is(err, ErrDeadlock) {
		t.Fatalf("deadlock = %v, mau ErrDeadlock", err)
	}
	if err := waitResult(t, done); err != nil {
		t.Fatalf("holder setelah deadlock = %v", err)
	}
	m.ssiMu.Lock()
	if _, ok := m.ssiActive[other.id]; ok {
		m.ssiMu.Unlock()
		t.Fatal("transaksi deadlock masih terdaftar aktif")
	}
	m.ssiMu.Unlock()
	holder.Rollback()
}

func TestTxn_serializable_konkurenIncrement(t *testing.T) {
	m := NewManager(mvcc.NewClock(nil))
	setup := m.Begin()
	mustSet(t, setup, "counter", "0")
	mustCommit(t, setup)

	const goroutines = 4
	const increments = 20
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < increments; i++ {
				for {
					tx, err := m.BeginWithIsolation(Serializable)
					if err != nil {
						errCh <- fmt.Errorf("begin: %w", err)
						return
					}
					raw, err := tx.Get([]byte("counter"))
					if err != nil {
						errCh <- fmt.Errorf("get counter: %w", err)
						return
					}
					n, err := strconv.Atoi(string(raw))
					if err != nil {
						errCh <- fmt.Errorf("parse counter: %w", err)
						return
					}
					if err := tx.Set([]byte("counter"), []byte(strconv.Itoa(n+1))); err != nil {
						errCh <- fmt.Errorf("set counter: %w", err)
						return
					}
					err = tx.Commit()
					if err == nil {
						break
					}
					if !errors.Is(err, ErrWriteConflict) && !errors.Is(err, ErrSerializationFailure) {
						errCh <- fmt.Errorf("commit counter: %w", err)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	check := m.Begin()
	mustGet(t, check, "counter", strconv.Itoa(goroutines*increments))
}
