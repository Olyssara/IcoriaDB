package txn

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/mvcc"
)

func mustLock(t *testing.T, tx *Txn, key string, mode LockMode, policy WaitPolicy) {
	t.Helper()
	if err := tx.Lock(context.Background(), []byte(key), mode, policy); err != nil {
		t.Fatalf("Lock(%q, %s, %s) error: %v", key, mode, policy, err)
	}
}

func waitForWaiter(t *testing.T, lm *LockManager, owner uint64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		lm.mu.Lock()
		found := false
		for _, kl := range lm.locks {
			for _, w := range kl.waiters {
				if w.owner == owner {
					found = true
					break
				}
			}
		}
		lm.mu.Unlock()
		if found {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pemilik %d tidak masuk antrean tunggu", owner)
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
}

func waitResult(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("operasi kunci tidak selesai dalam batas waktu")
		return nil
	}
}

func TestLockManager_sharedKompatibelExclusiveKonflik(t *testing.T) {
	ctx := context.Background()
	lm := NewLockManager()
	if err := lm.Acquire(ctx, 1, []byte("k"), LockShared, WaitBlock); err != nil {
		t.Fatal(err)
	}
	if err := lm.Acquire(ctx, 2, []byte("k"), LockShared, WaitBlock); err != nil {
		t.Fatal(err)
	}
	if err := lm.Acquire(ctx, 1, []byte("k"), LockShared, WaitNoWait); err != nil {
		t.Fatalf("shared reentrant = %v", err)
	}
	if err := lm.Acquire(ctx, 3, []byte("k"), LockExclusive, WaitNoWait); !errors.Is(err, ErrLockNotAvailable) {
		t.Fatalf("exclusive NOWAIT = %v, mau ErrLockNotAvailable", err)
	}
	if err := lm.Acquire(ctx, 3, []byte("k"), LockExclusive, WaitSkipLocked); !errors.Is(err, ErrLockSkipped) {
		t.Fatalf("exclusive SKIP LOCKED = %v, mau ErrLockSkipped", err)
	}
	lm.Release(1)
	if err := lm.Acquire(ctx, 3, []byte("k"), LockExclusive, WaitNoWait); !errors.Is(err, ErrLockNotAvailable) {
		t.Fatalf("exclusive setelah satu shared lepas = %v", err)
	}
	lm.Release(2)
	if err := lm.Acquire(ctx, 3, []byte("k"), LockExclusive, WaitNoWait); err != nil {
		t.Fatalf("exclusive setelah semua shared lepas = %v", err)
	}
	if err := lm.Acquire(ctx, 4, []byte("k"), LockShared, WaitNoWait); !errors.Is(err, ErrLockNotAvailable) {
		t.Fatalf("shared saat exclusive = %v", err)
	}
	if err := lm.Acquire(ctx, 3, []byte("k"), LockExclusive, WaitBlock); err != nil {
		t.Fatalf("exclusive reentrant = %v", err)
	}
	lm.Release(3)
	if err := lm.Acquire(ctx, 4, []byte("k"), LockShared, WaitNoWait); err != nil {
		t.Fatalf("shared setelah exclusive lepas = %v", err)
	}
	lm.Release(4)
}

func TestLockManager_validasiArgumen(t *testing.T) {
	ctx := context.Background()
	lm := NewLockManager()
	if err := lm.Acquire(ctx, 0, []byte("k"), LockShared, WaitBlock); !errors.Is(err, ErrInvalidLockOwner) {
		t.Fatalf("owner nol = %v", err)
	}
	if err := lm.Acquire(ctx, 1, nil, LockShared, WaitBlock); !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("kunci kosong = %v", err)
	}
	if err := lm.Acquire(ctx, 1, []byte("k"), 0, WaitBlock); !errors.Is(err, ErrInvalidLockMode) {
		t.Fatalf("mode nol = %v", err)
	}
	if err := lm.Acquire(ctx, 1, []byte("k"), LockShared, WaitPolicy(99)); !errors.Is(err, ErrInvalidWaitPolicy) {
		t.Fatalf("wait policy asing = %v", err)
	}
	if LockShared.String() != "shared" || LockExclusive.String() != "exclusive" ||
		LockMode(0).String() != "invalid" {
		t.Fatal("String mode kunci salah")
	}
	if WaitBlock.String() != "block" || WaitNoWait.String() != "nowait" ||
		WaitSkipLocked.String() != "skip locked" || WaitPolicy(99).String() != "invalid" {
		t.Fatal("String kebijakan tunggu salah")
	}
	var nilLM *LockManager
	if err := nilLM.Acquire(ctx, 1, []byte("k"), LockShared, WaitBlock); err == nil {
		t.Fatal("Acquire nil lock manager harus error")
	}
	nilLM.Release(1)
	lm.Release(0)
}

func TestLockManager_upgradeMenungguPemegangSharedLain(t *testing.T) {
	ctx := context.Background()
	m := newTestManager(101)
	tx1 := m.Begin()
	tx2 := m.Begin()
	mustLock(t, tx1, "k", LockShared, WaitBlock)
	mustLock(t, tx2, "k", LockShared, WaitBlock)

	done := make(chan error, 1)
	go func() {
		done <- tx1.Lock(ctx, []byte("k"), LockExclusive, WaitBlock)
	}()
	waitForWaiter(t, m.LockManager(), tx1.id)

	if err := tx2.Lock(ctx, []byte("k"), LockExclusive, WaitNoWait); !errors.Is(err, ErrLockNotAvailable) {
		t.Fatalf("upgrade tx2 saat tx1 menunggu = %v", err)
	}
	tx2.Rollback()
	if err := waitResult(t, done); err != nil {
		t.Fatalf("upgrade tx1 = %v", err)
	}
	tx3 := m.Begin()
	if err := tx3.Lock(ctx, []byte("k"), LockShared, WaitNoWait); !errors.Is(err, ErrLockNotAvailable) {
		t.Fatalf("shared saat tx1 sudah exclusive = %v", err)
	}
	tx1.Rollback()
	if err := tx3.Lock(ctx, []byte("k"), LockShared, WaitNoWait); err != nil {
		t.Fatalf("shared setelah tx1 rollback = %v", err)
	}
	tx3.Rollback()
}

func TestLockManager_blockingDilepasCommitAtauRollback(t *testing.T) {
	for _, mode := range []struct {
		name string
		end  func(*testing.T, *Txn)
	}{
		{name: "rollback", end: func(_ *testing.T, tx *Txn) { tx.Rollback() }},
		{name: "commit", end: func(t *testing.T, tx *Txn) { mustCommit(t, tx) }},
	} {
		t.Run(mode.name, func(t *testing.T) {
			ctx := context.Background()
			m := newTestManager(102)
			tx1 := m.Begin()
			tx2 := m.Begin()
			mustLock(t, tx1, "k", LockExclusive, WaitBlock)

			done := make(chan error, 1)
			go func() {
				done <- tx2.Lock(ctx, []byte("k"), LockShared, WaitBlock)
			}()
			waitForWaiter(t, m.LockManager(), tx2.id)

			tx3 := m.Begin()
			if err := tx3.Lock(ctx, []byte("k"), LockShared, WaitNoWait); !errors.Is(err, ErrLockNotAvailable) {
				t.Fatalf("selagi menunggu, shared NOWAIT = %v", err)
			}
			mode.end(t, tx1)
			if err := waitResult(t, done); err != nil {
				t.Fatalf("Lock tx2 setelah %s = %v", mode.name, err)
			}
			if err := tx3.Lock(ctx, []byte("k"), LockExclusive, WaitNoWait); !errors.Is(err, ErrLockNotAvailable) {
				t.Fatalf("tx2 memegang shared, exclusive NOWAIT = %v", err)
			}
			mode.end(t, tx2)
			if err := tx3.Lock(ctx, []byte("k"), LockExclusive, WaitNoWait); err != nil {
				t.Fatalf("Lock tx3 setelah tx2 %s = %v", mode.name, err)
			}
			tx3.Rollback()
		})
	}
}

func TestTxn_lockSkipLockedNowaitDanValidasi(t *testing.T) {
	ctx := context.Background()
	m := newTestManager(103)
	tx1 := m.Begin()
	tx2 := m.Begin()
	tx3 := m.Begin()
	mustLock(t, tx1, "k", LockExclusive, WaitBlock)

	if err := tx2.Lock(ctx, []byte("k"), LockExclusive, WaitSkipLocked); !errors.Is(err, ErrLockSkipped) {
		t.Fatalf("SKIP LOCKED = %v", err)
	}
	if _, err := tx2.Get([]byte("k")); !errors.Is(err, mvcc.ErrNotFound) {
		t.Fatalf("tx2 harus tetap aktif setelah skip: %v", err)
	}
	mustCommit(t, tx2)

	if err := tx3.Lock(ctx, []byte("k"), LockShared, WaitNoWait); !errors.Is(err, ErrLockNotAvailable) {
		t.Fatalf("NOWAIT = %v", err)
	}
	mustCommit(t, tx3)

	var nilCtx context.Context
	if err := tx1.Lock(nilCtx, []byte("k"), LockExclusive, WaitBlock); err != nil {
		t.Fatalf("Lock context nil = %v", err)
	}
	if err := tx1.Lock(ctx, nil, LockExclusive, WaitBlock); !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("Lock kunci kosong = %v", err)
	}
	if err := tx1.Lock(ctx, []byte("k"), 0, WaitBlock); !errors.Is(err, ErrInvalidLockMode) {
		t.Fatalf("Lock mode asing = %v", err)
	}
	tx1.Rollback()
	tx1.Rollback()
	if err := tx1.Lock(ctx, []byte("k"), LockShared, WaitBlock); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Lock setelah rollback = %v", err)
	}
	var nilTx *Txn
	if err := nilTx.Lock(ctx, []byte("k"), LockShared, WaitBlock); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Lock txn nil = %v", err)
	}
	check := m.Begin()
	mustLock(t, check, "k", LockExclusive, WaitNoWait)
	check.Rollback()
}

func TestLockManager_contextCancelMelepasAntrean(t *testing.T) {
	ctx := context.Background()
	m := newTestManager(104)
	tx1 := m.Begin()
	tx2 := m.Begin()
	mustLock(t, tx1, "k", LockExclusive, WaitBlock)

	waitCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- tx2.Lock(waitCtx, []byte("k"), LockShared, WaitBlock)
	}()
	waitForWaiter(t, m.LockManager(), tx2.id)
	cancel()
	if err := waitResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Lock dibatalkan = %v, mau context.Canceled", err)
	}
	if err := tx2.Lock(ctx, []byte("k"), LockShared, WaitSkipLocked); !errors.Is(err, ErrLockSkipped) {
		t.Fatalf("tx2 harus tetap aktif setelah cancel: %v", err)
	}
	tx1.Rollback()
	mustLock(t, tx2, "k", LockShared, WaitNoWait)
	tx2.Rollback()
}

func TestLockManager_deadlockDuaTransaksi(t *testing.T) {
	ctx := context.Background()
	m := newTestManager(105)
	tx1 := m.Begin()
	tx2 := m.Begin()
	mustLock(t, tx1, "a", LockExclusive, WaitBlock)
	mustLock(t, tx2, "b", LockExclusive, WaitBlock)

	done := make(chan error, 1)
	go func() {
		done <- tx1.Lock(ctx, []byte("b"), LockExclusive, WaitBlock)
	}()
	waitForWaiter(t, m.LockManager(), tx1.id)

	err := tx2.Lock(ctx, []byte("a"), LockExclusive, WaitBlock)
	if !errors.Is(err, ErrDeadlock) {
		t.Fatalf("tx2 Lock(a) = %v, mau ErrDeadlock", err)
	}
	if _, err := tx2.Get([]byte("a")); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("tx2 harus aborted setelah deadlock: %v", err)
	}
	if err := tx2.Commit(); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Commit tx2 setelah deadlock = %v", err)
	}
	if err := waitResult(t, done); err != nil {
		t.Fatalf("tx1 harus mendapat b setelah tx2 victim: %v", err)
	}

	tx3 := m.Begin()
	if err := tx3.Lock(ctx, []byte("a"), LockExclusive, WaitNoWait); !errors.Is(err, ErrLockNotAvailable) {
		t.Fatalf("a masih dipegang tx1: %v", err)
	}
	if err := tx3.Lock(ctx, []byte("b"), LockExclusive, WaitNoWait); !errors.Is(err, ErrLockNotAvailable) {
		t.Fatalf("b sudah dipegang tx1: %v", err)
	}
	mustCommit(t, tx1)
	mustLock(t, tx3, "a", LockExclusive, WaitNoWait)
	mustLock(t, tx3, "b", LockExclusive, WaitNoWait)
	tx3.Rollback()
}

func TestLockManager_deadlockTigaTransaksi(t *testing.T) {
	ctx := context.Background()
	m := newTestManager(106)
	tx1 := m.Begin()
	tx2 := m.Begin()
	tx3 := m.Begin()
	mustLock(t, tx1, "a", LockExclusive, WaitBlock)
	mustLock(t, tx2, "b", LockExclusive, WaitBlock)
	mustLock(t, tx3, "c", LockExclusive, WaitBlock)

	done1 := make(chan error, 1)
	go func() {
		done1 <- tx1.Lock(ctx, []byte("b"), LockExclusive, WaitBlock)
	}()
	waitForWaiter(t, m.LockManager(), tx1.id)

	done2 := make(chan error, 1)
	go func() {
		done2 <- tx2.Lock(ctx, []byte("c"), LockExclusive, WaitBlock)
	}()
	waitForWaiter(t, m.LockManager(), tx2.id)

	if err := tx3.Lock(ctx, []byte("a"), LockExclusive, WaitBlock); !errors.Is(err, ErrDeadlock) {
		t.Fatalf("tx3 membentuk siklus = %v, mau ErrDeadlock", err)
	}
	if err := waitResult(t, done2); err != nil {
		t.Fatalf("tx2 harus mendapat c setelah tx3 abort: %v", err)
	}
	select {
	case err := <-done1:
		t.Fatalf("tx1 tidak boleh selesai sebelum tx2 commit: %v", err)
	default:
	}
	mustCommit(t, tx2)
	if err := waitResult(t, done1); err != nil {
		t.Fatalf("tx1 harus mendapat b setelah tx2 commit: %v", err)
	}
	mustCommit(t, tx1)
}

func TestLockManager_deadlockUpgrade(t *testing.T) {
	ctx := context.Background()
	m := newTestManager(107)
	tx1 := m.Begin()
	tx2 := m.Begin()
	mustLock(t, tx1, "a", LockShared, WaitBlock)
	mustLock(t, tx2, "a", LockShared, WaitBlock)

	done := make(chan error, 1)
	go func() {
		done <- tx1.Lock(ctx, []byte("a"), LockExclusive, WaitBlock)
	}()
	waitForWaiter(t, m.LockManager(), tx1.id)

	if err := tx2.Lock(ctx, []byte("a"), LockExclusive, WaitBlock); !errors.Is(err, ErrDeadlock) {
		t.Fatalf("upgrade tx2 = %v, mau ErrDeadlock", err)
	}
	if err := waitResult(t, done); err != nil {
		t.Fatalf("upgrade tx1 setelah tx2 abort = %v", err)
	}
	tx3 := m.Begin()
	if err := tx3.Lock(ctx, []byte("a"), LockShared, WaitNoWait); !errors.Is(err, ErrLockNotAvailable) {
		t.Fatalf("tx1 harus memegang exclusive: %v", err)
	}
	mustCommit(t, tx1)
	mustLock(t, tx3, "a", LockShared, WaitNoWait)
	tx3.Rollback()
}

func TestTxn_abortMelepasKunciDanRollbackCommit(t *testing.T) {
	m := newTestManager(108)
	setup := m.Begin()
	mustSet(t, setup, "a", "0")
	mustCommit(t, setup)

	tx1 := m.Begin()
	mustLock(t, tx1, "a", LockExclusive, WaitBlock)
	writer := m.Begin()
	mustSet(t, writer, "a", "1")
	mustCommit(t, writer)
	mustSet(t, tx1, "a", "2")
	if err := tx1.Commit(); !errors.Is(err, ErrWriteConflict) {
		t.Fatalf("Commit tx1 = %v, mau ErrWriteConflict", err)
	}
	check := m.Begin()
	mustLock(t, check, "a", LockExclusive, WaitNoWait)
	check.Rollback()

	tx2 := m.Begin()
	mustLock(t, tx2, "k", LockShared, WaitBlock)
	tx2.Rollback()
	tx3 := m.Begin()
	mustLock(t, tx3, "k", LockExclusive, WaitNoWait)
	mustCommit(t, tx3)

	tx4 := m.Begin()
	mustLock(t, tx4, "r", LockExclusive, WaitBlock)
	mustSet(t, tx4, "r", "1")
	mustCommit(t, tx4)
	tx5 := m.Begin()
	mustLock(t, tx5, "r", LockExclusive, WaitNoWait)
	tx5.Rollback()

	var nilManager *Manager
	if nilManager.LockManager() != nil {
		t.Fatal("LockManager() manager nil harus nil")
	}
}

func TestLockManager_konkurensiSalingEksklusif(t *testing.T) {
	ctx := context.Background()
	lm := NewLockManager()
	const workers = 8
	const iterations = 80
	var counter int
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(owner uint64) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				if err := lm.Acquire(ctx, owner, []byte("shared"), LockExclusive, WaitBlock); err != nil {
					errCh <- err
					return
				}
				counter++
				lm.Release(owner)
			}
		}(uint64(w + 1))
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if counter != workers*iterations {
		t.Fatalf("counter = %d, mau %d", counter, workers*iterations)
	}
}
