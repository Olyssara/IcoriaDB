package txn

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/mvcc"
)

func TestManager_gcMenghormatiSnapshotTransaksiAktif(t *testing.T) {
	m := newTestManager(501)
	seed := m.Begin()
	mustSet(t, seed, "a", "1")
	mustSet(t, seed, "b", "1")
	mustCommit(t, seed)
	c1 := m.LastCommit()

	old := m.Begin()
	if old.SnapshotTimestamp() != c1 {
		t.Fatalf("snapshot old = %s, mau %s", old.SnapshotTimestamp(), c1)
	}
	writer := m.Begin()
	mustSet(t, writer, "a", "2")
	mustDelete(t, writer, "b")
	mustSet(t, writer, "c", "3")
	mustCommit(t, writer)
	c2 := m.LastCommit()
	if c2 <= c1 {
		t.Fatalf("commit kedua %s tidak naik dari %s", c2, c1)
	}

	stats, err := m.GC()
	if err != nil {
		t.Fatal(err)
	}
	if stats.Watermark != c1 || stats.VersionsRemoved != 0 {
		t.Fatalf("GC saat old aktif = %+v, mau watermark=%s removed=0", stats, c1)
	}
	if m.GCWatermark() != c1 {
		t.Fatalf("GCWatermark = %s, mau %s", m.GCWatermark(), c1)
	}
	// Snapshot old dibaca ulang setelah GC dan commit baru tetap konsisten.
	mustGet(t, old, "a", "1")
	mustGet(t, old, "b", "1")
	mustNotFound(t, old, "c")
	rows, err := old.Scan(nil, nil)
	if err != nil || len(rows) != 2 || string(rows[0].Key) != "a" || string(rows[1].Key) != "b" {
		t.Fatalf("Scan old = %#v, %v; mau a,b", rows, err)
	}

	newTx := m.Begin()
	if newTx.SnapshotTimestamp() != c2 {
		t.Fatalf("snapshot newTx = %s, mau %s", newTx.SnapshotTimestamp(), c2)
	}
	old.Rollback()
	stats, err = m.GC()
	if err != nil {
		t.Fatal(err)
	}
	if stats.Watermark != c2 || stats.VersionsRemoved != 3 || stats.KeysRemoved != 1 {
		t.Fatalf("GC setelah old selesai = %+v, mau watermark=%s removed=3 removedKeys=1", stats, c2)
	}
	mustGet(t, newTx, "a", "2")
	mustNotFound(t, newTx, "b")
	mustGet(t, newTx, "c", "3")
	if _, err := old.Get([]byte("a")); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("old.Get setelah rollback = %v, mau ErrTxnClosed", err)
	}
	newTx.Rollback()
}

func TestManager_gcMelepasPinPadaAkhirTransaksi(t *testing.T) {
	cases := []struct {
		name   string
		level  IsolationLevel
		finish func(t *testing.T, m *Manager, tx *Txn)
	}{
		{
			name:  "commit tanpa tulisan",
			level: RepeatableRead,
			finish: func(t *testing.T, _ *Manager, tx *Txn) {
				t.Helper()
				mustCommit(t, tx)
			},
		},
		{
			name:  "commit serializable tanpa tulisan",
			level: Serializable,
			finish: func(t *testing.T, _ *Manager, tx *Txn) {
				t.Helper()
				mustCommit(t, tx)
			},
		},
		{
			name:  "rollback",
			level: RepeatableRead,
			finish: func(_ *testing.T, _ *Manager, tx *Txn) {
				tx.Rollback()
			},
		},
		{
			name:  "abort konflik tulis",
			level: RepeatableRead,
			finish: func(t *testing.T, _ *Manager, tx *Txn) {
				t.Helper()
				mustSet(t, tx, "x", "2")
				if err := tx.Commit(); !errors.Is(err, ErrWriteConflict) {
					t.Fatalf("Commit konflik = %v, mau ErrWriteConflict", err)
				}
			},
		},
		{
			name:  "abort konflik tulis serializable",
			level: Serializable,
			finish: func(t *testing.T, _ *Manager, tx *Txn) {
				t.Helper()
				mustSet(t, tx, "x", "2")
				if err := tx.Commit(); !errors.Is(err, ErrWriteConflict) {
					t.Fatalf("Commit serializable konflik = %v, mau ErrWriteConflict", err)
				}
			},
		},
		{
			name:  "abort siklus SSI",
			level: Serializable,
			finish: func(t *testing.T, m *Manager, tx *Txn) {
				t.Helper()
				mustGet(t, tx, "a", "0")
				mustGet(t, tx, "b", "0")
				other := beginSerializable(t, m)
				mustGet(t, other, "a", "0")
				mustGet(t, other, "b", "0")
				mustSet(t, tx, "a", "1")
				mustSet(t, other, "b", "1")
				mustCommit(t, other)
				if err := tx.Commit(); !errors.Is(err, ErrSerializationFailure) {
					t.Fatalf("Commit siklus SSI = %v, mau ErrSerializationFailure", err)
				}
			},
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestManager(uint64(600 + i))
			seed := m.Begin()
			mustSet(t, seed, "x", "0")
			mustSet(t, seed, "a", "0")
			mustSet(t, seed, "b", "0")
			mustCommit(t, seed)
			c1 := m.LastCommit()

			tx, err := m.BeginWithIsolation(tc.level)
			if err != nil {
				t.Fatal(err)
			}
			if tx.SnapshotTimestamp() != c1 {
				t.Fatalf("snapshot tx = %s, mau %s", tx.SnapshotTimestamp(), c1)
			}
			other := m.Begin()
			mustSet(t, other, "x", "1")
			mustCommit(t, other)
			c2 := m.LastCommit()

			if stats, err := m.GC(); err != nil || stats.Watermark != c1 {
				t.Fatalf("GC saat tx aktif = %+v, %v; mau watermark %s", stats, err, c1)
			}
			tc.finish(t, m, tx)
			stats, err := m.GC()
			if err != nil {
				t.Fatal(err)
			}
			want := m.LastCommit()
			if want < c2 {
				t.Fatalf("LastCommit %s mundur dari %s", want, c2)
			}
			if stats.Watermark != want || m.GCWatermark() != want {
				t.Fatalf("GC setelah tx selesai = %+v, watermark=%s; mau %s", stats, m.GCWatermark(), want)
			}
			mustGet(t, m.Begin(), "x", "1")
		})
	}
}

func TestManager_gcPinDilepasSaatAbortDeadlock(t *testing.T) {
	ctx := context.Background()
	m := newTestManager(701)
	seed := m.Begin()
	mustSet(t, seed, "x", "0")
	mustCommit(t, seed)
	c1 := m.LastCommit()

	korbankan := m.Begin()
	writer := m.Begin()
	mustSet(t, writer, "x", "1")
	mustCommit(t, writer)
	c2 := m.LastCommit()
	if c2 <= c1 {
		t.Fatalf("commit kedua %s tidak naik dari %s", c2, c1)
	}
	other := m.Begin()
	mustLock(t, korbankan, "a", LockExclusive, WaitBlock)
	mustLock(t, other, "b", LockExclusive, WaitBlock)

	done := make(chan error, 1)
	go func() {
		done <- other.Lock(ctx, []byte("a"), LockExclusive, WaitBlock)
	}()
	waitForWaiter(t, m.LockManager(), other.id)
	err := korbankan.Lock(ctx, []byte("b"), LockExclusive, WaitBlock)
	if !errors.Is(err, ErrDeadlock) {
		t.Fatalf("korbankan Lock(b) = %v, mau ErrDeadlock", err)
	}
	if err := waitResult(t, done); err != nil {
		t.Fatalf("other harus mendapat a setelah korban dilepas: %v", err)
	}
	if _, err := korbankan.Get([]byte("a")); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("korbankan.Get setelah deadlock = %v, mau ErrTxnClosed", err)
	}
	// Pin korban (c1) sudah dilepas; other masih aktif dengan pin c2 sehingga
	// GC boleh maju sampai c2.
	stats, err := m.GC()
	if err != nil {
		t.Fatal(err)
	}
	if stats.Watermark != c2 {
		t.Fatalf("GC setelah abort deadlock = %+v, mau watermark %s", stats, c2)
	}
	other.Rollback()
}

func TestManager_gcKonkurenTransaksiDanGC(t *testing.T) {
	m := newTestManager(777)
	seed := m.Begin()
	for _, k := range []string{"a", "b", "c", "d"} {
		mustSet(t, seed, k, "0")
	}
	mustCommit(t, seed)

	var workers, gcWG sync.WaitGroup
	errCh := make(chan error, 8)
	stop := make(chan struct{})

	for g := 0; g < 4; g++ {
		workers.Add(1)
		go func(id int) {
			defer workers.Done()
			for i := 0; i < 80; i++ {
				tx := m.Begin()
				key := fmt.Sprintf("%c", 'a'+((id+i)%4))
				val, err := tx.Get([]byte(key))
				if err != nil && !errors.Is(err, mvcc.ErrNotFound) {
					errCh <- err
					tx.Rollback()
					return
				}
				next := append(append([]byte(nil), val...), byte('0'+i%10))
				if err := tx.Set([]byte(key), next); err != nil {
					errCh <- err
					tx.Rollback()
					return
				}
				if err := tx.Commit(); err != nil && !errors.Is(err, ErrWriteConflict) {
					errCh <- err
					return
				}
			}
		}(g)
	}

	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if _, err := m.GC(); err != nil {
					errCh <- err
					return
				}
			}
		}
	}()

	workers.Wait()
	close(stop)
	gcWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if _, err := m.GC(); err != nil {
		t.Fatal(err)
	}
}
