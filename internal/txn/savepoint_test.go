package txn

import (
	"errors"
	"sync"
	"testing"
)

func mustSavepoint(t *testing.T, tx *Txn, name string) {
	t.Helper()
	if err := tx.Savepoint(name); err != nil {
		t.Fatalf("Savepoint(%q) error: %v", name, err)
	}
}

func mustRollbackTo(t *testing.T, tx *Txn, name string) {
	t.Helper()
	if err := tx.RollbackToSavepoint(name); err != nil {
		t.Fatalf("RollbackToSavepoint(%q) error: %v", name, err)
	}
}

func mustRelease(t *testing.T, tx *Txn, name string) {
	t.Helper()
	if err := tx.ReleaseSavepoint(name); err != nil {
		t.Fatalf("ReleaseSavepoint(%q) error: %v", name, err)
	}
}

func TestTxn_savepoint_danRollbackDasar(t *testing.T) {
	m := newTestManager(301)
	setup := m.Begin()
	mustSet(t, setup, "c", "0")
	mustCommit(t, setup)

	tx := m.Begin()
	mustSet(t, tx, "a", "1")
	mustSavepoint(t, tx, "sp1")
	mustSet(t, tx, "a", "2")
	mustSet(t, tx, "b", "3")
	mustDelete(t, tx, "c")
	mustRollbackTo(t, tx, "sp1")

	mustGet(t, tx, "a", "1")
	mustNotFound(t, tx, "b")
	mustGet(t, tx, "c", "0")

	// Rollback berulang ke savepoint yang sama tetap sah dan idempoten.
	mustRollbackTo(t, tx, "sp1")
	mustGet(t, tx, "a", "1")
	mustCommit(t, tx)

	check := m.Begin()
	mustGet(t, check, "a", "1")
	mustNotFound(t, check, "b")
	mustGet(t, check, "c", "0")

	for _, call := range []func() error{
		func() error { return tx.Savepoint("x") },
		func() error { return tx.RollbackToSavepoint("sp1") },
		func() error { return tx.ReleaseSavepoint("sp1") },
	} {
		if err := call(); !errors.Is(err, ErrTxnClosed) {
			t.Fatalf("operasi savepoint setelah commit = %v, mau ErrTxnClosed", err)
		}
	}
}

func TestTxn_savepoint_validasiNama(t *testing.T) {
	m := newTestManager(302)
	tx := m.Begin()
	if err := tx.Savepoint(""); !errors.Is(err, ErrEmptySavepointName) {
		t.Fatalf("Savepoint kosong = %v, mau ErrEmptySavepointName", err)
	}
	if err := tx.RollbackToSavepoint("tidak-ada"); !errors.Is(err, ErrSavepointNotFound) {
		t.Fatalf("RollbackToSavepoint tak ada = %v, mau ErrSavepointNotFound", err)
	}
	if err := tx.ReleaseSavepoint("tidak-ada"); !errors.Is(err, ErrSavepointNotFound) {
		t.Fatalf("ReleaseSavepoint tak ada = %v, mau ErrSavepointNotFound", err)
	}
	mustSet(t, tx, "a", "1")
	mustCommit(t, tx)

	var nilTx *Txn
	if err := nilTx.Savepoint("x"); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("nil Tx Savepoint = %v, mau ErrTxnClosed", err)
	}
}

func TestTxn_savepoint_bersarangDanRelease(t *testing.T) {
	m := newTestManager(303)
	tx := m.Begin()
	mustSet(t, tx, "a", "1")
	mustSavepoint(t, tx, "sp1")
	mustSet(t, tx, "b", "2")
	mustSavepoint(t, tx, "sp2")
	mustSet(t, tx, "c", "3")

	mustRollbackTo(t, tx, "sp2")
	mustGet(t, tx, "a", "1")
	mustGet(t, tx, "b", "2")
	mustNotFound(t, tx, "c")

	// Savepoint terbaru tetap aktif setelah rollback ke dirinya sendiri.
	mustSet(t, tx, "c", "4")
	mustRollbackTo(t, tx, "sp2")
	mustNotFound(t, tx, "c")

	// Rollback ke sp1 membuang sp2.
	mustRollbackTo(t, tx, "sp1")
	mustGet(t, tx, "a", "1")
	mustNotFound(t, tx, "b")
	if err := tx.RollbackToSavepoint("sp2"); !errors.Is(err, ErrSavepointNotFound) {
		t.Fatalf("sp2 setelah rollback sp1 = %v, mau ErrSavepointNotFound", err)
	}

	mustRelease(t, tx, "sp1")
	if err := tx.RollbackToSavepoint("sp1"); !errors.Is(err, ErrSavepointNotFound) {
		t.Fatalf("sp1 setelah release = %v, mau ErrSavepointNotFound", err)
	}
	mustSet(t, tx, "b", "5")
	mustCommit(t, tx)
	check := m.Begin()
	mustGet(t, check, "a", "1")
	mustGet(t, check, "b", "5")
	mustNotFound(t, check, "c")
}

func TestTxn_savepoint_releaseMembuangSavepointBerikutnya(t *testing.T) {
	m := newTestManager(304)
	tx := m.Begin()
	mustSet(t, tx, "a", "1")
	mustSavepoint(t, tx, "sp1")
	mustSet(t, tx, "b", "2")
	mustSavepoint(t, tx, "sp2")
	mustSet(t, tx, "c", "3")
	mustRelease(t, tx, "sp1")
	if err := tx.RollbackToSavepoint("sp2"); !errors.Is(err, ErrSavepointNotFound) {
		t.Fatalf("sp2 setelah release sp1 = %v, mau ErrSavepointNotFound", err)
	}
	// Release tidak membatalkan tulisan yang sudah dilakukan.
	mustGet(t, tx, "a", "1")
	mustGet(t, tx, "b", "2")
	mustGet(t, tx, "c", "3")
	mustCommit(t, tx)
	check := m.Begin()
	mustGet(t, check, "a", "1")
	mustGet(t, check, "b", "2")
	mustGet(t, check, "c", "3")
}

func TestTxn_savepoint_namaDuplikat(t *testing.T) {
	m := newTestManager(305)
	tx := m.Begin()
	mustSet(t, tx, "a", "1")
	mustSavepoint(t, tx, "x")
	mustSet(t, tx, "b", "2")
	mustSavepoint(t, tx, "x")
	mustSet(t, tx, "c", "3")

	mustRollbackTo(t, tx, "x")
	mustGet(t, tx, "a", "1")
	mustGet(t, tx, "b", "2")
	mustNotFound(t, tx, "c")

	// Release "x" menghapus yang terbaru dan membuka "x" sebelumnya.
	mustRelease(t, tx, "x")
	mustRollbackTo(t, tx, "x")
	mustGet(t, tx, "a", "1")
	mustNotFound(t, tx, "b")
	mustCommit(t, tx)

	check := m.Begin()
	mustGet(t, check, "a", "1")
	mustNotFound(t, check, "b")
	mustNotFound(t, check, "c")
}

func TestTxn_savepoint_ssiReadSetDikembalikan(t *testing.T) {
	t.Run("read_set_dibatalkan_tidak_memicu_siklus", func(t *testing.T) {
		m := newTestManager(306)
		setup := m.Begin()
		mustSet(t, setup, "a", "0")
		mustSet(t, setup, "b", "0")
		mustCommit(t, setup)

		tx1 := beginSerializable(t, m)
		tx2 := beginSerializable(t, m)
		mustSavepoint(t, tx1, "sp")
		mustGet(t, tx1, "a", "0")
		mustRollbackTo(t, tx1, "sp")
		mustSet(t, tx1, "b", "1")

		mustGet(t, tx2, "b", "0")
		mustSet(t, tx2, "a", "1")
		mustCommit(t, tx2)
		// Pembacaan a sebelum rollback to savepoint sudah dibuang, sehingga
		// tidak ada tepi read-write tx1 -> tx2 yang membentuk siklus.
		mustCommit(t, tx1)

		check := m.Begin()
		mustGet(t, check, "a", "1")
		mustGet(t, check, "b", "1")
	})

	t.Run("read_set_sebelum_savepoint_dipertahankan", func(t *testing.T) {
		m := newTestManager(307)
		setup := m.Begin()
		mustSet(t, setup, "a", "0")
		mustSet(t, setup, "c", "0")
		mustCommit(t, setup)

		tx1 := beginSerializable(t, m)
		tx2 := beginSerializable(t, m)
		mustGet(t, tx1, "a", "0")
		mustSavepoint(t, tx1, "sp")
		mustSet(t, tx1, "c", "1")
		mustRollbackTo(t, tx1, "sp")
		mustGet(t, tx1, "c", "0")
		mustSet(t, tx1, "c", "1")

		mustGet(t, tx2, "c", "0")
		mustSet(t, tx2, "a", "1")
		mustCommit(t, tx2)
		mustSerializationFailure(t, tx1)

		check := m.Begin()
		mustGet(t, check, "a", "1")
		mustGet(t, check, "c", "0")
	})

	t.Run("tulisan_dibatalkan_tidak_diterapkan", func(t *testing.T) {
		m := newTestManager(308)
		before := m.LastCommit()
		tx := beginSerializable(t, m)
		mustSet(t, tx, "x", "1")
		mustSavepoint(t, tx, "sp")
		mustSet(t, tx, "x", "2")
		mustDelete(t, tx, "y")
		mustRollbackTo(t, tx, "sp")
		// Setelah rollback tulisan x=2 dan tombstone y dibatalkan; x=1 dari
		// sebelum savepoint tetap ada.
		mustGet(t, tx, "x", "1")
		mustCommit(t, tx)
		if m.LastCommit() == before {
			t.Fatal("commit dengan tulisan x harus mengalokasikan timestamp")
		}
		check := m.Begin()
		mustGet(t, check, "x", "1")
	})
}

func TestTxn_savepoint_dibersihkanSaatTransaksiSelesai(t *testing.T) {
	m := newTestManager(309)
	tx := m.Begin()
	mustSet(t, tx, "a", "1")
	mustSavepoint(t, tx, "sp")
	tx.Rollback()
	if len(tx.savepoints) != 0 {
		t.Fatalf("savepoint tersisa setelah rollback: %d", len(tx.savepoints))
	}
	if err := tx.RollbackToSavepoint("sp"); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("RollbackToSavepoint setelah rollback = %v, mau ErrTxnClosed", err)
	}

	tx2 := m.Begin()
	mustSet(t, tx2, "b", "2")
	mustSavepoint(t, tx2, "sp")
	mustCommit(t, tx2)
	if len(tx2.savepoints) != 0 {
		t.Fatalf("savepoint tersisa setelah commit: %d", len(tx2.savepoints))
	}

	sts := beginSerializable(t, m)
	mustSet(t, sts, "c", "3")
	mustSavepoint(t, sts, "sp")
	mustCommit(t, sts)
	if len(sts.savepoints) != 0 {
		t.Fatalf("savepoint tersisa setelah commit serializable: %d", len(sts.savepoints))
	}
}

func TestTxn_savepoint_tidakMelepasKunci(t *testing.T) {
	m := newTestManager(310)
	tx1 := m.Begin()
	tx2 := m.Begin()
	mustSavepoint(t, tx1, "sp")
	ctx := t.Context()
	mustLock(t, tx1, "row", LockExclusive, WaitBlock)
	mustRollbackTo(t, tx1, "sp")
	if err := tx2.Lock(ctx, []byte("row"), LockExclusive, WaitNoWait); !errors.Is(err, ErrLockNotAvailable) {
		t.Fatalf("kunci setelah rollback savepoint = %v, mau ErrLockNotAvailable", err)
	}
	tx1.Rollback()
	mustLock(t, tx2, "row", LockExclusive, WaitNoWait)
	tx2.Rollback()
}

func TestTxn_savepoint_konkuren(t *testing.T) {
	m := newTestManager(311)
	setup := m.Begin()
	mustSet(t, setup, "counter", "0")
	mustCommit(t, setup)

	const goroutines = 4
	const iterations = 10
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				tx := m.Begin()
				if err := tx.Savepoint("awal"); err != nil {
					errCh <- err
					return
				}
				if err := tx.Set([]byte("tmp"), []byte("buang")); err != nil {
					errCh <- err
					return
				}
				if err := tx.RollbackToSavepoint("awal"); err != nil {
					errCh <- err
					return
				}
				if err := tx.Savepoint("lanjut"); err != nil {
					errCh <- err
					return
				}
				if err := tx.ReleaseSavepoint("lanjut"); err != nil {
					errCh <- err
					return
				}
				if err := tx.Commit(); err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	check := m.Begin()
	mustGet(t, check, "counter", "0")
	mustNotFound(t, check, "tmp")
}
