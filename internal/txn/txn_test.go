package txn

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/mvcc"
)

func newTestManager(seed uint64) *Manager {
	sim := env.NewSim(seed)
	sim.Advance(time.Second)
	return NewManager(mvcc.NewClock(sim.Clock()))
}

func mustGet(t *testing.T, tx *Txn, key, want string) {
	t.Helper()
	got, err := tx.Get([]byte(key))
	if err != nil {
		t.Fatalf("Get(%q) error: %v", key, err)
	}
	if string(got) != want {
		t.Fatalf("Get(%q) = %q, mau %q", key, got, want)
	}
}

func mustNotFound(t *testing.T, tx *Txn, key string) {
	t.Helper()
	got, err := tx.Get([]byte(key))
	if !errors.Is(err, mvcc.ErrNotFound) {
		t.Fatalf("Get(%q) = %q, %v; mau ErrNotFound", key, got, err)
	}
}

func mustSet(t *testing.T, tx *Txn, key, value string) {
	t.Helper()
	if err := tx.Set([]byte(key), []byte(value)); err != nil {
		t.Fatalf("Set(%q) error: %v", key, err)
	}
}

func mustDelete(t *testing.T, tx *Txn, key string) {
	t.Helper()
	if err := tx.Delete([]byte(key)); err != nil {
		t.Fatalf("Delete(%q) error: %v", key, err)
	}
}

func mustCommit(t *testing.T, tx *Txn) {
	t.Helper()
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit error: %v", err)
	}
}

func TestTxn_snapshotIsolationDanReadYourWrites(t *testing.T) {
	m := newTestManager(1)
	old := m.Begin()
	if old.SnapshotTimestamp() != 0 {
		t.Fatalf("snapshot kosong = %s", old.SnapshotTimestamp())
	}

	tx1 := m.Begin()
	mustSet(t, tx1, "a", "1")
	mustSet(t, tx1, "b", "2")
	mustSet(t, tx1, "c", "3")
	mustGet(t, tx1, "a", "1")
	mustNotFound(t, tx1, "z")
	mustCommit(t, tx1)
	ts1 := tx1.CommitTimestamp()
	if ts1 == 0 || m.LastCommit() != ts1 {
		t.Fatalf("commit ts = %s, LastCommit = %s", ts1, m.LastCommit())
	}

	// Transaksi yang dimulai sebelum commit tetap melihat snapshot lama.
	mustNotFound(t, old, "a")

	tx2 := m.Begin()
	mustGet(t, tx2, "a", "1")
	mustGet(t, tx2, "b", "2")
	mustGet(t, tx2, "c", "3")
	mustSet(t, tx2, "a", "10")
	mustDelete(t, tx2, "b")
	mustSet(t, tx2, "d", "4")
	mustSet(t, tx2, "e", "")
	mustGet(t, tx2, "a", "10")
	mustNotFound(t, tx2, "b")
	mustGet(t, tx2, "e", "")

	// Scan dalam transaksi menggabungkan snapshot dengan tulisan lokal.
	rows, err := tx2.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantRows := []mvcc.KeyValue{
		{Key: []byte("a"), Value: []byte("10")},
		{Key: []byte("c"), Value: []byte("3")},
		{Key: []byte("d"), Value: []byte("4")},
		{Key: []byte("e"), Value: []byte{}},
	}
	if len(rows) != len(wantRows) {
		t.Fatalf("Scan = %#v, mau %#v", rows, wantRows)
	}
	for i := range rows {
		if !bytes.Equal(rows[i].Key, wantRows[i].Key) || !bytes.Equal(rows[i].Value, wantRows[i].Value) {
			t.Fatalf("Scan[%d] = %q=%q, mau %q=%q", i, rows[i].Key, rows[i].Value, wantRows[i].Key, wantRows[i].Value)
		}
	}
	ranged, err := tx2.Scan([]byte("b"), []byte("e"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ranged) != 2 || string(ranged[0].Key) != "c" || string(ranged[1].Key) != "d" {
		t.Fatalf("Scan(b,e) = %#v", ranged)
	}
	if empty, err := tx2.Scan([]byte("c"), []byte("c")); err != nil || len(empty) != 0 {
		t.Fatalf("Scan(c,c) = %#v, %v", empty, err)
	}
	if reversed, err := tx2.Scan([]byte("e"), []byte("b")); err != nil || len(reversed) != 0 {
		t.Fatalf("Scan(e,b) = %#v, %v", reversed, err)
	}

	mustCommit(t, tx2)
	tx3 := m.Begin()
	mustGet(t, tx3, "a", "10")
	mustNotFound(t, tx3, "b")
	mustGet(t, tx3, "c", "3")
	mustGet(t, tx3, "d", "4")
	mustGet(t, tx3, "e", "")
	rows, err = tx3.Scan(nil, nil)
	if err != nil || len(rows) != 4 {
		t.Fatalf("Scan akhir = %#v, %v", rows, err)
	}
}

func TestTxn_scanTulisanLokalYangDibatalkan(t *testing.T) {
	m := newTestManager(2)
	tx := m.Begin()
	mustSet(t, tx, "a", "1")
	mustSet(t, tx, "b", "2")
	mustDelete(t, tx, "a")
	mustSet(t, tx, "c", "3")
	rows, err := tx.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || string(rows[0].Key) != "b" || string(rows[1].Key) != "c" {
		t.Fatalf("Scan = %#v", rows)
	}
	mustDelete(t, tx, "c")
	rows, err = tx.Scan(nil, nil)
	if err != nil || len(rows) != 1 || string(rows[0].Key) != "b" {
		t.Fatalf("Scan setelah delete = %#v, %v", rows, err)
	}
}

func TestTxn_writeWriteConflict_firstCommitterWins(t *testing.T) {
	m := newTestManager(3)
	setup := m.Begin()
	mustSet(t, setup, "x", "0")
	mustSet(t, setup, "y", "0")
	mustSet(t, setup, "z", "0")
	mustCommit(t, setup)

	tx1 := m.Begin()
	tx2 := m.Begin()
	mustSet(t, tx1, "x", "1")
	mustSet(t, tx2, "x", "2")
	mustSet(t, tx2, "y", "2")
	mustCommit(t, tx1)

	err := tx2.Commit()
	if !errors.Is(err, ErrWriteConflict) {
		t.Fatalf("Commit tx2 = %v, mau ErrWriteConflict", err)
	}
	if tx2.CommitTimestamp() != 0 {
		t.Fatalf("CommitTimestamp tx2 = %s", tx2.CommitTimestamp())
	}
	if _, err := tx2.Get([]byte("x")); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Get setelah konflik = %v, mau ErrTxnClosed", err)
	}
	if err := tx2.Commit(); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Commit ulang = %v, mau ErrTxnClosed", err)
	}

	check := m.Begin()
	mustGet(t, check, "x", "1")
	mustGet(t, check, "y", "0") // tulisan tx2 tidak boleh ikut sebagian
	mustGet(t, check, "z", "0")

	// Tombstone setelah snapshot juga konflik dengan penulisan berikutnya.
	tx3 := m.Begin()
	tx4 := m.Begin()
	mustDelete(t, tx3, "z")
	mustSet(t, tx4, "z", "baru")
	mustCommit(t, tx3)
	if err := tx4.Commit(); !errors.Is(err, ErrWriteConflict) {
		t.Fatalf("konflik tombstone = %v, mau ErrWriteConflict", err)
	}
	check2 := m.Begin()
	mustNotFound(t, check2, "z")
}

func TestTxn_writeWriteConflict_hanyaKunciDitulis(t *testing.T) {
	m := newTestManager(4)
	tx1 := m.Begin()
	tx2 := m.Begin()
	mustSet(t, tx1, "a", "1")
	mustSet(t, tx2, "b", "2")
	mustCommit(t, tx1)
	mustCommit(t, tx2)

	check := m.Begin()
	mustGet(t, check, "a", "1")
	mustGet(t, check, "b", "2")

	// Blind write atas kunci yang sudah terlihat di snapshot tidak konflik.
	tx3 := m.Begin()
	mustSet(t, tx3, "a", "3")
	mustCommit(t, tx3)
	check2 := m.Begin()
	mustGet(t, check2, "a", "3")
	mustGet(t, check2, "b", "2")
}

func TestTxn_snapshotIsolation_mengizinkanWriteSkew(t *testing.T) {
	m := newTestManager(5)
	setup := m.Begin()
	mustSet(t, setup, "a", "1")
	mustSet(t, setup, "b", "1")
	mustCommit(t, setup)

	tx1 := m.Begin()
	tx2 := m.Begin()
	mustGet(t, tx1, "a", "1")
	mustGet(t, tx1, "b", "1")
	mustGet(t, tx2, "a", "1")
	mustGet(t, tx2, "b", "1")
	mustSet(t, tx1, "a", "0")
	mustSet(t, tx2, "b", "0")
	mustCommit(t, tx1)
	mustCommit(t, tx2)

	check := m.Begin()
	mustGet(t, check, "a", "0")
	mustGet(t, check, "b", "0")
}

func TestTxn_validasiRollbackDanSalinan(t *testing.T) {
	m := newTestManager(6)
	if err := m.Begin().Commit(); err != nil {
		t.Fatalf("commit tanpa tulisan = %v", err)
	}
	if m.LastCommit() != 0 {
		t.Fatalf("commit kosong mengubah LastCommit = %s", m.LastCommit())
	}

	tx := m.Begin()
	mustSet(t, tx, "a", "1")
	if err := tx.Set(nil, []byte("x")); !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("Set nil = %v, mau ErrEmptyKey", err)
	}
	if err := tx.Delete(nil); !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("Delete nil = %v, mau ErrEmptyKey", err)
	}
	if _, err := tx.Get(nil); !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("Get nil = %v, mau ErrEmptyKey", err)
	}
	tx.Rollback()
	tx.Rollback()
	if err := tx.Set([]byte("b"), []byte("2")); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Set setelah rollback = %v, mau ErrTxnClosed", err)
	}
	if _, err := tx.Get([]byte("a")); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Get setelah rollback = %v, mau ErrTxnClosed", err)
	}
	if _, err := tx.Scan(nil, nil); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Scan setelah rollback = %v, mau ErrTxnClosed", err)
	}
	if err := tx.Delete([]byte("a")); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Delete setelah rollback = %v, mau ErrTxnClosed", err)
	}
	if err := tx.Commit(); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Commit setelah rollback = %v, mau ErrTxnClosed", err)
	}
	check := m.Begin()
	mustNotFound(t, check, "a")

	// Mutasi kunci sama dalam satu transaksi: yang terakhir menang.
	tx2 := m.Begin()
	mustSet(t, tx2, "x", "1")
	mustDelete(t, tx2, "x")
	mustSet(t, tx2, "x", "3")
	mustSet(t, tx2, "y", "y1")
	mustSet(t, tx2, "y", "y2")
	mustCommit(t, tx2)
	if err := tx2.Commit(); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Commit kedua = %v, mau ErrTxnClosed", err)
	}
	check2 := m.Begin()
	mustGet(t, check2, "x", "3")
	mustGet(t, check2, "y", "y2")

	// Salinan defensif input dan output transaksi.
	key := []byte("k")
	value := []byte("v")
	tx3 := m.Begin()
	if err := tx3.Set(key, value); err != nil {
		t.Fatal(err)
	}
	key[0], value[0] = 'X', 'Y'
	mustGet(t, tx3, "k", "v")
	got, err := tx3.Get([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	got[0] = 'Z'
	mustGet(t, tx3, "k", "v")
	mustCommit(t, tx3)
	rows, err := m.Snapshot().Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows[0].Value[0] = 'Q'
	again, err := m.Snapshot().Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(again[0].Value) != "v" {
		t.Fatalf("nilai snapshot berubah: %q", again[0].Value)
	}
}

func TestTxn_konkurenIncrementTanpaLostUpdate(t *testing.T) {
	m := NewManager(mvcc.NewClock(nil))
	setup := m.Begin()
	mustSet(t, setup, "counter", "0")
	mustCommit(t, setup)

	const goroutines = 4
	const increments = 40
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)

	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < increments; i++ {
				for {
					tx := m.Begin()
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
					if !errors.Is(err, ErrWriteConflict) {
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

func TestTxn_managerNonAktifDanNol(t *testing.T) {
	var tx *Txn
	if _, err := tx.Get([]byte("a")); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Get txn nil = %v", err)
	}
	if err := tx.Set([]byte("a"), nil); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Set txn nil = %v", err)
	}
	if err := tx.Commit(); !errors.Is(err, ErrTxnClosed) {
		t.Fatalf("Commit txn nil = %v", err)
	}
	tx.Rollback()
	if tx.SnapshotTimestamp() != 0 || tx.CommitTimestamp() != 0 {
		t.Fatalf("timestamp txn nil tidak nol")
	}
	m := NewManager(nil)
	if m.LastCommit() != 0 {
		t.Fatalf("LastCommit awal = %s", m.LastCommit())
	}
	if _, err := m.Snapshot().Scan(nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestIsolationLevel_parseDanString(t *testing.T) {
	cases := []struct {
		name string
		want IsolationLevel
	}{
		{"READ COMMITTED", ReadCommitted},
		{"  read   committed ", ReadCommitted},
		{"READ UNCOMMITTED", ReadCommitted},
		{"repeatable read", RepeatableRead},
		{"snapshot isolation", RepeatableRead},
		{"SERIALIZABLE", Serializable},
	}
	for _, tc := range cases {
		got, err := ParseIsolationLevel(tc.name)
		if err != nil {
			t.Fatalf("ParseIsolationLevel(%q) error: %v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("ParseIsolationLevel(%q) = %v, mau %v", tc.name, got, tc.want)
		}
		if got.String() != tc.want.String() {
			t.Fatalf("String(%v) = %q", got, got.String())
		}
	}
	if _, err := ParseIsolationLevel("bogus"); !errors.Is(err, ErrInvalidIsolation) {
		t.Fatalf("parse bogus = %v, mau ErrInvalidIsolation", err)
	}
	if got := IsolationLevel(0).String(); got != "invalid" {
		t.Fatalf("String(0) = %q", got)
	}
}

func TestManager_beginWithIsolation_validasi(t *testing.T) {
	m := newTestManager(7)
	for _, level := range []IsolationLevel{0, 99} {
		if tx, err := m.BeginWithIsolation(level); tx != nil || !errors.Is(err, ErrInvalidIsolation) {
			t.Fatalf("BeginWithIsolation(%d) = %v, %v; mau ErrInvalidIsolation", level, tx, err)
		}
	}
	if tx, err := m.BeginWithIsolation(Serializable); tx != nil || !errors.Is(err, ErrUnsupportedIsolation) {
		t.Fatalf("BeginWithIsolation(Serializable) = %v, %v; mau ErrUnsupportedIsolation", tx, err)
	}
	for _, tc := range []struct {
		level IsolationLevel
		want  string
	}{
		{ReadCommitted, "read committed"},
		{RepeatableRead, "repeatable read"},
	} {
		tx, err := m.BeginWithIsolation(tc.level)
		if err != nil {
			t.Fatalf("BeginWithIsolation(%s) error: %v", tc.level, err)
		}
		if tx.IsolationLevel() != tc.level {
			t.Fatalf("IsolationLevel() = %v, mau %v", tx.IsolationLevel(), tc.level)
		}
		if tx.IsolationLevel().String() != tc.want {
			t.Fatalf("String = %q, mau %q", tx.IsolationLevel().String(), tc.want)
		}
	}
	if got := m.Begin().IsolationLevel(); got != RepeatableRead {
		t.Fatalf("Begin() default = %v, mau RepeatableRead", got)
	}
	var nilTx *Txn
	if nilTx.IsolationLevel() != 0 {
		t.Fatalf("IsolationLevel txn nil = %v", nilTx.IsolationLevel())
	}
}

func TestTxn_readCommitted_melihatCommitAntarOperasi(t *testing.T) {
	m := newTestManager(8)
	setup := m.Begin()
	mustSet(t, setup, "x", "1")
	mustCommit(t, setup)

	rc, err := m.BeginWithIsolation(ReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	rr := m.Begin()
	startRC := rc.SnapshotTimestamp()
	mustGet(t, rc, "x", "1")
	mustGet(t, rr, "x", "1")

	writer := m.Begin()
	mustSet(t, writer, "x", "2")
	mustSet(t, writer, "y", "10")
	mustCommit(t, writer)

	// READ COMMITTED melihat commit baru pada Get/Scan berikutnya.
	mustGet(t, rc, "x", "2")
	mustGet(t, rr, "x", "1")
	rowsRC, err := rc.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rowsRC) != 2 || string(rowsRC[0].Key) != "x" || string(rowsRC[0].Value) != "2" ||
		string(rowsRC[1].Key) != "y" || string(rowsRC[1].Value) != "10" {
		t.Fatalf("Scan RC = %#v", rowsRC)
	}
	rowsRR, err := rr.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rowsRR) != 1 || string(rowsRR[0].Key) != "x" || string(rowsRR[0].Value) != "1" {
		t.Fatalf("Scan RR = %#v", rowsRR)
	}
	// READ COMMITTED tetap memakai snapshot awal sebagai titik konflik tulis,
	// sedangkan read-your-writes menimpa snapshot baru pada kunci lokal.
	mustSet(t, rc, "z", "3")
	writer2 := m.Begin()
	mustSet(t, writer2, "x", "4")
	mustCommit(t, writer2)
	mustGet(t, rc, "x", "4")
	mustGet(t, rc, "z", "3")
	if rc.SnapshotTimestamp() != startRC {
		t.Fatalf("SnapshotTimestamp RC berubah: %s -> %s", startRC, rc.SnapshotTimestamp())
	}
	mustCommit(t, rc)

	check := m.Begin()
	mustGet(t, check, "x", "4")
	mustGet(t, check, "y", "10")
	mustGet(t, check, "z", "3")
}

func TestTxn_readCommitted_konflikTetapTerhadapSnapshotAwal(t *testing.T) {
	m := newTestManager(9)
	setup := m.Begin()
	mustSet(t, setup, "k", "0")
	mustCommit(t, setup)

	rc1, err := m.BeginWithIsolation(ReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	rc2, err := m.BeginWithIsolation(ReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	mustSet(t, rc1, "k", "1")
	mustCommit(t, rc1)

	// rc2 sudah melihat nilai baru saat membaca, tetapi tetap gagal commit
	// karena ada commit lain setelah snapshot awalnya.
	mustGet(t, rc2, "k", "1")
	mustSet(t, rc2, "k", "2")
	if err := rc2.Commit(); !errors.Is(err, ErrWriteConflict) {
		t.Fatalf("Commit rc2 = %v, mau ErrWriteConflict", err)
	}
	check := m.Begin()
	mustGet(t, check, "k", "1")

	rc3, err := m.BeginWithIsolation(ReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	mustSet(t, rc3, "k", "2")
	mustCommit(t, rc3)
	check2 := m.Begin()
	mustGet(t, check2, "k", "2")
}
