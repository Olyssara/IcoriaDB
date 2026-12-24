package txn

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

var (
	// ErrDeadlock menandai siklus tunggu antar transaksi. Transaksi yang
	// meminta kunci (victim) dibatalkan dan seluruh kuncinya dilepas.
	ErrDeadlock = errors.New("txn: deadlock terdeteksi")
	// ErrLockNotAvailable menandai kunci tidak dapat diperoleh dengan NOWAIT.
	ErrLockNotAvailable = errors.New("txn: kunci tidak tersedia")
	// ErrLockSkipped menandai kunci dilewati karena SKIP LOCKED.
	ErrLockSkipped = errors.New("txn: kunci dilewati")
	// ErrInvalidLockOwner menandai pemilik kunci nol.
	ErrInvalidLockOwner = errors.New("txn: pemilik kunci tidak valid")
	// ErrInvalidLockMode menandai mode kunci yang tidak dikenal.
	ErrInvalidLockMode = errors.New("txn: mode kunci tidak dikenal")
	// ErrInvalidWaitPolicy menandai kebijakan tunggu yang tidak dikenal.
	ErrInvalidWaitPolicy = errors.New("txn: kebijakan tunggu tidak dikenal")
)

// LockMode mode kunci baris/kunci. Shared kompatibel dengan Shared lain,
// sedangkan Exclusive memerlukan akses tunggal.
type LockMode uint8

const (
	// LockShared kunci baca bersama (mis. SELECT FOR SHARE).
	LockShared LockMode = iota + 1
	// LockExclusive kunci tulis eksklusif (mis. SELECT FOR UPDATE).
	LockExclusive
)

// String mengembalikan nama mode kunci.
func (m LockMode) String() string {
	switch m {
	case LockShared:
		return "shared"
	case LockExclusive:
		return "exclusive"
	default:
		return "invalid"
	}
}

// WaitPolicy perilaku saat kunci tidak dapat langsung diperoleh.
type WaitPolicy uint8

const (
	// WaitBlock menunggu sampai kunci tersedia, context dibatalkan, atau
	// deadlock terdeteksi.
	WaitBlock WaitPolicy = iota
	// WaitNoWait langsung mengembalikan ErrLockNotAvailable.
	WaitNoWait
	// WaitSkipLocked langsung mengembalikan ErrLockSkipped.
	WaitSkipLocked
)

// String mengembalikan nama kebijakan tunggu.
func (p WaitPolicy) String() string {
	switch p {
	case WaitBlock:
		return "block"
	case WaitNoWait:
		return "nowait"
	case WaitSkipLocked:
		return "skip locked"
	default:
		return "invalid"
	}
}

// LockManager mengelola kunci shared/exclusive per kunci atas nama pemilik
// transaksi, menunggu pelepasan kunci, serta mendeteksi deadlock lewat
// graf tunggu. LockManager aman dipakai goroutine bersamaan.
type LockManager struct {
	mu    sync.Mutex
	locks map[string]*keyLock
	held  map[uint64]map[string]LockMode
}

type keyLock struct {
	holders map[uint64]LockMode
	waiters []*lockWaiter
}

type lockWaiter struct {
	owner uint64
	mode  LockMode
	wake  chan struct{}
	ctx   context.Context
}

// NewLockManager membuat LockManager kosong.
func NewLockManager() *LockManager {
	return &LockManager{
		locks: make(map[string]*keyLock),
		held:  make(map[uint64]map[string]LockMode),
	}
}

// Acquire meminta kunci key dengan mode tertentu untuk owner. Pemilik yang
// sudah memegang kunci kompatibel dapat meminta ulang secara idempoten;
// permintaan Exclusive atas kunci Shared miliknya sendiri melakukan upgrade.
//
// Bila kunci tidak dapat langsung diperoleh: WaitNoWait mengembalikan
// ErrLockNotAvailable, WaitSkipLocked mengembalikan ErrLockSkipped, dan
// WaitBlock menunggu sampai kunci dilepas atau context selesai. Sebelum
// menunggu, graf tunggu diperiksa; siklus yang melibatkan owner membuat
// seluruh kunci owner dilepas dan mengembalikan ErrDeadlock.
func (lm *LockManager) Acquire(ctx context.Context, owner uint64, key []byte, mode LockMode, policy WaitPolicy) error {
	if lm == nil {
		return fmt.Errorf("txn: lock manager nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if owner == 0 {
		return fmt.Errorf("%w: pemilik nol", ErrInvalidLockOwner)
	}
	if len(key) == 0 {
		return ErrEmptyKey
	}
	if mode != LockShared && mode != LockExclusive {
		return fmt.Errorf("%w: %d", ErrInvalidLockMode, mode)
	}
	if policy > WaitSkipLocked {
		return fmt.Errorf("%w: %d", ErrInvalidWaitPolicy, policy)
	}

	k := string(key)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		lm.mu.Lock()
		kl := lm.locks[k]
		if lm.canGrantLocked(kl, owner, mode) {
			lm.grantLocked(k, kl, owner, mode)
			lm.mu.Unlock()
			return nil
		}
		switch policy {
		case WaitNoWait:
			lm.mu.Unlock()
			return fmt.Errorf("%w: kunci %q", ErrLockNotAvailable, key)
		case WaitSkipLocked:
			lm.mu.Unlock()
			return fmt.Errorf("%w: kunci %q", ErrLockSkipped, key)
		}
		if lm.detectDeadlockLocked(owner, mode, kl) {
			lm.releaseAllLocked(owner)
			lm.mu.Unlock()
			return fmt.Errorf("%w: pemilik=%d kunci=%q", ErrDeadlock, owner, key)
		}
		w := &lockWaiter{
			owner: owner,
			mode:  mode,
			wake:  make(chan struct{}),
			ctx:   ctx,
		}
		kl.waiters = append(kl.waiters, w)
		lm.mu.Unlock()

		select {
		case <-w.wake:
		case <-ctx.Done():
			lm.mu.Lock()
			lm.removeWaiterLocked(k, w)
			lm.mu.Unlock()
			return ctx.Err()
		}
	}
}

// Release melepas seluruh kunci dan antrean tunggu milik owner lalu
// membangunkan transaksi yang menunggu kunci tersebut.
func (lm *LockManager) Release(owner uint64) {
	if lm == nil || owner == 0 {
		return
	}
	lm.mu.Lock()
	lm.releaseAllLocked(owner)
	lm.mu.Unlock()
}

func (lm *LockManager) canGrantLocked(kl *keyLock, owner uint64, mode LockMode) bool {
	if kl == nil {
		return true
	}
	cur, held := kl.holders[owner]
	if held && cur == LockExclusive {
		return true
	}
	if mode == LockShared {
		if held && cur == LockShared {
			return true
		}
		for h, hm := range kl.holders {
			if h != owner && hm == LockExclusive {
				return false
			}
		}
		return true
	}
	for h := range kl.holders {
		if h != owner {
			return false
		}
	}
	return true
}

func (lm *LockManager) grantLocked(k string, kl *keyLock, owner uint64, mode LockMode) {
	if kl == nil {
		kl = &keyLock{holders: make(map[uint64]LockMode)}
		lm.locks[k] = kl
	}
	if cur, ok := kl.holders[owner]; ok && cur == LockExclusive {
		mode = LockExclusive
	}
	kl.holders[owner] = mode
	held := lm.held[owner]
	if held == nil {
		held = make(map[string]LockMode)
		lm.held[owner] = held
	}
	if cur, ok := held[k]; !ok || cur != LockExclusive {
		held[k] = mode
	}
}

func blockersLocked(kl *keyLock, owner uint64, mode LockMode) []uint64 {
	if kl == nil {
		return nil
	}
	var out []uint64
	for h, hm := range kl.holders {
		if h == owner {
			continue
		}
		if mode == LockExclusive || hm == LockExclusive {
			out = append(out, h)
		}
	}
	return out
}

// detectDeadlockLocked memeriksa apakah menambahkan tepi tunggu owner ke
// pemegang kunci saat ini membentuk siklus pada graf tunggu seluruh waiter.
func (lm *LockManager) detectDeadlockLocked(owner uint64, mode LockMode, kl *keyLock) bool {
	adj := make(map[uint64][]uint64)
	add := func(from, to uint64) {
		if from != to {
			adj[from] = append(adj[from], to)
		}
	}
	for _, h := range blockersLocked(kl, owner, mode) {
		add(owner, h)
	}
	for _, lk := range lm.locks {
		if lk == nil {
			continue
		}
		for _, w := range lk.waiters {
			if w.ctx != nil && w.ctx.Err() != nil {
				continue
			}
			for _, h := range blockersLocked(lk, w.owner, w.mode) {
				add(w.owner, h)
			}
		}
	}
	seen := map[uint64]bool{owner: true}
	var visit func(node uint64) bool
	visit = func(node uint64) bool {
		for _, next := range adj[node] {
			if next == owner {
				return true
			}
			if seen[next] {
				continue
			}
			seen[next] = true
			if visit(next) {
				return true
			}
		}
		return false
	}
	return visit(owner)
}

func (lm *LockManager) releaseAllLocked(owner uint64) {
	if held, ok := lm.held[owner]; ok {
		for k := range held {
			kl := lm.locks[k]
			if kl == nil {
				continue
			}
			if _, exists := kl.holders[owner]; exists {
				delete(kl.holders, owner)
				lm.wakeWaitersLocked(kl)
			}
		}
		delete(lm.held, owner)
	}
	for k, kl := range lm.locks {
		if kl == nil {
			continue
		}
		if len(kl.waiters) > 0 {
			kept := kl.waiters[:0]
			for _, w := range kl.waiters {
				if w.owner == owner {
					close(w.wake)
					continue
				}
				kept = append(kept, w)
			}
			kl.waiters = kept
		}
		if len(kl.holders) == 0 && len(kl.waiters) == 0 {
			delete(lm.locks, k)
		}
	}
}

func (lm *LockManager) wakeWaitersLocked(kl *keyLock) {
	if kl == nil || len(kl.waiters) == 0 {
		return
	}
	for _, w := range kl.waiters {
		close(w.wake)
	}
	kl.waiters = nil
}

func (lm *LockManager) removeWaiterLocked(key string, target *lockWaiter) {
	kl := lm.locks[key]
	if kl == nil {
		return
	}
	for i, w := range kl.waiters {
		if w != target {
			continue
		}
		copy(kl.waiters[i:], kl.waiters[i+1:])
		kl.waiters[len(kl.waiters)-1] = nil
		kl.waiters = kl.waiters[:len(kl.waiters)-1]
		break
	}
	if len(kl.holders) == 0 && len(kl.waiters) == 0 {
		delete(lm.locks, key)
	}
}
