package sql

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/mvcc"
	"github.com/Olyssara/IcoriaDB/internal/txn"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/kv"
)

// hookKVStore membungkus KVStore dan memblokir scan pertama pada view
// snapshot. Uji memakainya untuk menyisipkan commit lain tepat setelah
// snapshot dibuka dan sebelum pernyataan mengambil kunci baris.
type hookKVStore struct {
	*KVStore
	once   sync.Once
	onScan func()
}

func (s *hookKVStore) OpenView() (ReadView, error) {
	view, err := s.KVStore.OpenView()
	if err != nil {
		return nil, err
	}
	return &hookView{ReadView: view, store: s}, nil
}

type hookView struct {
	ReadView
	store *hookKVStore
}

func (v *hookView) ScanPrefix(ctx context.Context, prefix []byte, fn func(key, value []byte) (bool, error)) error {
	v.store.once.Do(v.store.onScan)
	return v.ReadView.ScanPrefix(ctx, prefix, fn)
}

func (v *hookView) ScanRange(ctx context.Context, lower, upper []byte, fn func(key, value []byte) (bool, error)) error {
	v.store.once.Do(v.store.onScan)
	return v.ReadView.ScanRange(ctx, lower, upper, fn)
}

func TestWriteLocks_readCommitted_mengulangDenganSnapshotBaru(t *testing.T) {
	base, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, base, "INSERT INTO indexed VALUES (1, 'a', 0)")

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	hook := &hookKVStore{
		KVStore: base.Store().(*KVStore),
		onScan: func() {
			close(entered)
			<-release
		},
	}
	s1, err := NewSession(base.Catalog(), hook)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s1.ExecuteSQL(context.Background(),
			"UPDATE indexed SET umur = umur + 1 WHERE id = 1", Postgres)
		done <- err
	}()
	<-entered
	if err := execErr(base, "UPDATE indexed SET umur = umur + 1 WHERE id = 1"); err != nil {
		unblock()
		t.Fatalf("commit kedua: %v", err)
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatalf("UPDATE READ COMMITTED = %v, mau mengulang lalu sukses", err)
	}
	assertSingleInt(t, base, "SELECT umur FROM indexed WHERE id = 1", 2)
}

func TestWriteLocks_repeatableRead_konflikMenolakIC2001(t *testing.T) {
	base, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, base, "INSERT INTO indexed VALUES (1, 'a', 0)")

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	hook := &hookKVStore{
		KVStore: base.Store().(*KVStore),
		onScan: func() {
			close(entered)
			<-release
		},
	}
	m := txn.NewManager(nil)
	tx, err := m.BeginWithIsolation(txn.RepeatableRead)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	s1, err := NewSessionWithTransaction(base.Catalog(), hook, tx)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s1.ExecuteSQL(context.Background(),
			"UPDATE indexed SET umur = umur + 1 WHERE id = 1", Postgres)
		done <- err
	}()
	<-entered
	if err := execErr(base, "UPDATE indexed SET umur = umur + 1 WHERE id = 1"); err != nil {
		unblock()
		t.Fatalf("commit kedua: %v", err)
	}
	unblock()
	if err := <-done; !errs.Is(err, "IC2001") {
		t.Fatalf("UPDATE REPEATABLE READ = %v, mau IC2001", err)
	}
	// Kunci pemilik tidak bocor setelah penolakan.
	assertSingleInt(t, base, "SELECT umur FROM indexed WHERE id = 1", 1)
	mustExecSQL(t, base, "UPDATE indexed SET umur = 2 WHERE id = 1")
}

func TestWriteLocks_deadlock_errorIC2002(t *testing.T) {
	base, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	cat := base.Catalog()
	wl1 := newWriteLocks(cat, cat.newLockOwner())
	wl2 := newWriteLocks(cat, cat.newLockOwner())
	defer cat.locks.Release(wl1.owner)
	defer cat.locks.Release(wl2.owner)
	k1 := []byte{keyPrefixLock, 'x', '1'}
	k2 := []byte{keyPrefixLock, 'x', '2'}
	ctx := context.Background()
	if err := wl1.acquire(ctx, k1, txn.LockExclusive, false); err != nil {
		t.Fatal(err)
	}
	if err := wl2.acquire(ctx, k2, txn.LockExclusive, false); err != nil {
		t.Fatal(err)
	}
	errsCh := make(chan error, 2)
	go func() { errsCh <- wl1.acquire(ctx, k2, txn.LockExclusive, false) }()
	go func() { errsCh <- wl2.acquire(ctx, k1, txn.LockExclusive, false) }()
	var deadlocks, successes int
	for range 2 {
		switch err := <-errsCh; {
		case err == nil:
			successes++
		case errs.Is(err, "IC2002"):
			deadlocks++
		default:
			t.Fatalf("error tak terduga: %v", err)
		}
	}
	if deadlocks != 1 || successes != 1 {
		t.Fatalf("deadlock=%d sukses=%d, mau 1 dan 1", deadlocks, successes)
	}
}

func TestWriteLocks_ddlMenungguKunciTabelSharedDanKatalog(t *testing.T) {
	base, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	cat := base.Catalog()
	ctx := context.Background()

	// DDL pada emp harus menunggu pemegang kunci shared emp.
	owner := cat.newLockOwner()
	if err := cat.locks.Acquire(ctx, owner, tableLockKey(QualifiedName{"emp"}), txn.LockShared, txn.WaitBlock); err != nil {
		t.Fatal(err)
	}
	stmts, err := Parse("CREATE INDEX idx_emp_nama ON emp (nama)", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	lockCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	_, err = cat.ApplyDDL(lockCtx, stmts...)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DDL saat tabel shared = %v, mau deadline", err)
	}
	// DML pada tabel lain tetap berjalan selama shared lock dipegang.
	mustExecSQL(t, base, "INSERT INTO indexed VALUES (1, 'a', 1)")
	cat.locks.Release(owner)
	if _, err := cat.ApplyDDL(ctx, stmts...); err != nil {
		t.Fatalf("DDL setelah kunci dilepas: %v", err)
	}

	// CREATE TABLE yang merujuk dept ikut mengunci tabel dept.
	owner = cat.newLockOwner()
	if err := cat.locks.Acquire(ctx, owner, tableLockKey(QualifiedName{"dept"}), txn.LockShared, txn.WaitBlock); err != nil {
		t.Fatal(err)
	}
	fkStmts, err := Parse("CREATE TABLE anak2 (id INT PRIMARY KEY, dept_id INT REFERENCES dept(id))", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	lockCtx, cancel = context.WithTimeout(ctx, 20*time.Millisecond)
	_, err = cat.ApplyDDL(lockCtx, fkStmts...)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DDL dengan FK saat induk shared = %v, mau deadline", err)
	}
	cat.locks.Release(owner)
	if _, err := cat.ApplyDDL(ctx, fkStmts...); err != nil {
		t.Fatalf("DDL FK setelah kunci dilepas: %v", err)
	}

	// Kunci katalog exclusive menahan seluruh DDL.
	owner = cat.newLockOwner()
	if err := cat.locks.Acquire(ctx, owner, catalogLockKey(), txn.LockExclusive, txn.WaitBlock); err != nil {
		t.Fatal(err)
	}
	idxStmts, err := Parse("CREATE INDEX idx_indexed_umur ON indexed (umur)", Postgres)
	if err != nil {
		t.Fatal(err)
	}
	lockCtx, cancel = context.WithTimeout(ctx, 20*time.Millisecond)
	_, err = cat.ApplyDDL(lockCtx, idxStmts...)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DDL saat katalog exclusive = %v, mau deadline", err)
	}
	cat.locks.Release(owner)
	if _, err := cat.ApplyDDL(ctx, idxStmts...); err != nil {
		t.Fatalf("DDL setelah katalog dilepas: %v", err)
	}
}

func TestStage2_guardIndeksUnik_insertBersamaan(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "CREATE UNIQUE INDEX uq_indexed_nama ON indexed (nama)")
	ok := 0
	for _, err := range runConcurrentSessions(t, s, 24, func(s *Session, i int) error {
		return execErr(s, fmt.Sprintf("INSERT INTO indexed VALUES (%d, 'sama', %d)", i+1, i))
	}) {
		if err == nil {
			ok++
			continue
		}
		if !errs.Is(err, "IC3005") {
			t.Fatalf("error = %v, mau IC3005", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d penulis sukses, mau 1", ok)
	}
	assertSingleInt(t, s, "SELECT count(*) FROM indexed WHERE nama = 'sama'", 1)
}

func TestStage2_guardUnik_updateVsInsert(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	for round := range 10 {
		oldNomor := round*2 + 1
		newNomor := round*2 + 2
		rowID := round + 1
		mustExecSQL(t, s, fmt.Sprintf("INSERT INTO swap VALUES (%d, 'a', %d)", rowID, oldNomor))
		results := runConcurrentSessions(t, s, 2, func(s *Session, i int) error {
			if i == 0 {
				return execErr(s, fmt.Sprintf("UPDATE swap SET nomor = %d WHERE id = %d", newNomor, rowID))
			}
			return execErr(s, fmt.Sprintf("INSERT INTO swap VALUES (%d, 'b', %d)", round+100, newNomor))
		})
		successes := 0
		for _, err := range results {
			if err == nil {
				successes++
				continue
			}
			if !errs.Is(err, "IC3005") {
				t.Fatalf("ronde %d: error = %v, mau IC3005", round, err)
			}
		}
		if successes != 1 {
			t.Fatalf("ronde %d: %d sukses, mau 1", round, successes)
		}
	}
}

func TestStage2_guardForeign_key_updateIndukVsInsertAnak(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	for round := range 20 {
		oldKode := fmt.Sprintf("k%d", round)
		newKode := fmt.Sprintf("n%d", round)
		mustExecSQL(t, s, fmt.Sprintf("INSERT INTO kode_induk VALUES (%d, '%s')", round, oldKode))
		results := runConcurrentSessions(t, s, 2, func(s *Session, i int) error {
			if i == 0 {
				return execErr(s, fmt.Sprintf("UPDATE kode_induk SET kode = '%s' WHERE id = %d", newKode, round))
			}
			return execErr(s, fmt.Sprintf("INSERT INTO kode_anak VALUES (%d, '%s')", round, oldKode))
		})
		successes := 0
		for _, err := range results {
			if err == nil {
				successes++
				continue
			}
			if !errs.Is(err, "IC3006") {
				t.Fatalf("ronde %d: error = %v, mau IC3006", round, err)
			}
		}
		if successes != 1 {
			t.Fatalf("ronde %d: %d sukses, mau 1", round, successes)
		}
		if results[0] == nil {
			assertSingleInt(t, s, fmt.Sprintf("SELECT count(*) FROM kode_anak WHERE kode = '%s'", oldKode), 0)
		} else {
			assertSingleInt(t, s, fmt.Sprintf("SELECT count(*) FROM kode_induk WHERE id = %d AND kode = '%s'", round, oldKode), 1)
		}
	}
}

func TestStage2_guardForeign_keyShared_anakBersamaanSemuaSukses(t *testing.T) {
	s, db := newDMLTestSession(t)
	defer func() { _ = db.Close() }()
	mustExecSQL(t, s, "INSERT INTO kode_induk VALUES (1, 'k')")
	for _, err := range runConcurrentSessions(t, s, 24, func(s *Session, i int) error {
		return execErr(s, fmt.Sprintf("INSERT INTO kode_anak VALUES (%d, 'k')", i+1))
	}) {
		if err != nil {
			t.Fatalf("insert anak bersamaan: %v", err)
		}
	}
	assertSingleInt(t, s, "SELECT count(*) FROM kode_anak WHERE kode = 'k'", 24)
}

func TestRowIDAllocator_blokDurabelCelahDanRestart(t *testing.T) {
	store := newMemStore()
	ctx := context.Background()
	a := newRowIDAllocator(store)
	for want := uint64(1); want <= 3; want++ {
		id, err := a.AllocateRowID(ctx, 7)
		if err != nil || id != want {
			t.Fatalf("alokasi = %d, %v; mau %d", id, err, want)
		}
	}
	if store.applies != 1 {
		t.Fatalf("tulis penghitung = %d, mau 1 (satu blok)", store.applies)
	}
	restarted := newRowIDAllocator(store)
	id, err := restarted.AllocateRowID(ctx, 7)
	if err != nil || id != rowIDBlockSize+1 {
		t.Fatalf("setelah restart = %d, %v; mau %d", id, err, rowIDBlockSize+1)
	}
	if store.applies != 2 {
		t.Fatalf("tulis penghitung setelah restart = %d, mau 2", store.applies)
	}
	for want := rowIDBlockSize + 2; want <= 2*rowIDBlockSize; want++ {
		id, err := restarted.AllocateRowID(ctx, 7)
		if err != nil || id != want {
			t.Fatalf("alokasi blok kedua = %d, %v; mau %d", id, err, want)
		}
	}
	if store.applies != 2 {
		t.Fatalf("tulis penghitung di dalam blok = %d, mau tetap 2", store.applies)
	}
	id, err = restarted.AllocateRowID(ctx, 7)
	if err != nil || id != 2*rowIDBlockSize+1 {
		t.Fatalf("alokasi blok ketiga = %d, %v; mau %d", id, err, 2*rowIDBlockSize+1)
	}
}

func TestRowIDAllocator_konkurenIDUnik(t *testing.T) {
	store := newMemStore()
	a := newRowIDAllocator(store)
	const workers, per = 8, 50
	results := make([][]uint64, workers)
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids := make([]uint64, 0, per)
			for range per {
				id, err := a.AllocateRowID(context.Background(), 9)
				if err != nil {
					errCh <- err
					return
				}
				ids = append(ids, id)
			}
			results[w] = ids
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	seen := make(map[uint64]bool, workers*per)
	for _, ids := range results {
		for _, id := range ids {
			if seen[id] {
				t.Fatalf("ID ganda %d", id)
			}
			seen[id] = true
		}
	}
	if len(seen) != workers*per {
		t.Fatalf("%d ID unik, mau %d", len(seen), workers*per)
	}
}

func TestRowIDAllocator_error(t *testing.T) {
	ctx := context.Background()
	store := newMemStore()
	a := newRowIDAllocator(store)
	if _, err := a.AllocateRowID(ctx, 0); !errs.Is(err, "IC3001") {
		t.Fatalf("tableID nol = %v, mau IC3001", err)
	}
	store.mu.Lock()
	store.data[string(RowIDKey(5))] = []byte{1, 2}
	maxRaw := make([]byte, 8)
	binary.BigEndian.PutUint64(maxRaw, math.MaxUint64)
	store.data[string(RowIDKey(6))] = maxRaw
	store.mu.Unlock()
	if _, err := a.AllocateRowID(ctx, 5); !errs.Is(err, "IC1003") {
		t.Fatalf("penghitung korup = %v, mau IC1003", err)
	}
	if _, err := a.AllocateRowID(ctx, 6); !errs.Is(err, "IC3011") {
		t.Fatalf("penghitung habis = %v, mau IC3011", err)
	}
	failErr := errors.New("gagal tulis")
	store.mu.Lock()
	store.failApply = failErr
	store.mu.Unlock()
	if _, err := a.AllocateRowID(ctx, 7); !errors.Is(err, failErr) {
		t.Fatalf("gagal simpan = %v, mau %v", err, failErr)
	}
	store.mu.Lock()
	store.failApply = nil
	store.mu.Unlock()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := a.AllocateRowID(canceled, 8); !errors.Is(err, context.Canceled) {
		t.Fatalf("context batal = %v, mau context.Canceled", err)
	}
}

func TestSelectLock_tableSharedMenghalangiExclusive(t *testing.T) {
	base, db := newExecutorTestSession(t)
	defer func() { _ = db.Close() }()
	seedExecutorData(t, base)

	m := txn.NewManager(nil)
	tx1 := m.Begin()
	tx2 := m.Begin()
	s1 := newLockedSQLSession(t, base, tx1)
	assertQueryRows(t, s1,
		`SELECT id FROM users WHERE id = 1 FOR UPDATE`,
		[]string{"id"}, [][]string{{"1"}})
	ctx := context.Background()
	err := tx2.Lock(ctx, tableLockKey(QualifiedName{"users"}), txn.LockExclusive, txn.WaitNoWait)
	if !errors.Is(err, txn.ErrLockNotAvailable) {
		t.Fatalf("kunci tabel exclusive saat SELECT FOR UPDATE = %v, mau ErrLockNotAvailable", err)
	}
	tx1.Rollback()
	if err := tx2.Lock(ctx, tableLockKey(QualifiedName{"users"}), txn.LockExclusive, txn.WaitNoWait); err != nil {
		t.Fatalf("kunci tabel exclusive setelah rollback: %v", err)
	}
	tx2.Rollback()
}

type diffStepKind uint8

const (
	diffBegin diffStepKind = iota + 1
	diffGet
	diffSet
	diffDelete
	diffCommit
	diffRollback
)

type diffStep struct {
	kind diffStepKind
	txn  uint64
	key  string
	val  string
}

func generateDiffSchedule(seed uint64, steps int) []diffStep {
	rnd := env.NewRand(seed)
	keys := []string{"a", "b", "c", "d"}
	out := make([]diffStep, 0, steps+4)
	var active []uint64
	var nextID uint64
	for range steps {
		if len(active) == 0 || (len(active) < 4 && rnd.Intn(3) == 0) {
			nextID++
			active = append(active, nextID)
			out = append(out, diffStep{kind: diffBegin, txn: nextID})
			continue
		}
		idx := rnd.Intn(len(active))
		id := active[idx]
		switch op := rnd.Intn(10); {
		case op < 3:
			out = append(out, diffStep{kind: diffGet, txn: id, key: keys[rnd.Intn(len(keys))]})
		case op < 6:
			out = append(out, diffStep{
				kind: diffSet, txn: id,
				key: keys[rnd.Intn(len(keys))],
				val: fmt.Sprintf("v-%d", rnd.Intn(1000)),
			})
		case op < 7:
			out = append(out, diffStep{kind: diffDelete, txn: id, key: keys[rnd.Intn(len(keys))]})
		case op < 9:
			out = append(out, diffStep{kind: diffCommit, txn: id})
			active = append(active[:idx], active[idx+1:]...)
		default:
			out = append(out, diffStep{kind: diffRollback, txn: id})
			active = append(active[:idx], active[idx+1:]...)
		}
	}
	for _, id := range active {
		out = append(out, diffStep{kind: diffCommit, txn: id})
	}
	return out
}

func diffReadEvent(id uint64, key string, value []byte, found bool) txn.HistoryEvent {
	if !found {
		value = nil
	}
	return txn.HistoryEvent{
		Kind: txn.EventRead, Txn: id, Key: []byte(key), Value: value, Found: found,
	}
}

func runReferenceDiff(t *testing.T, level txn.IsolationLevel, steps []diffStep, seed uint64) []txn.HistoryEvent {
	t.Helper()
	sim := env.NewSim(seed)
	sim.Advance(1)
	m := txn.NewManager(mvcc.NewClock(sim.Clock()))
	txns := make(map[uint64]*txn.Txn)
	events := make([]txn.HistoryEvent, 0, len(steps)+8)
	for _, st := range steps {
		switch st.kind {
		case diffBegin:
			tx, err := m.BeginWithIsolation(level)
			if err != nil {
				t.Fatalf("BeginWithIsolation(%s): %v", level, err)
			}
			txns[st.txn] = tx
			events = append(events, txn.HistoryEvent{Kind: txn.EventBegin, Txn: st.txn})
		case diffGet:
			val, err := txns[st.txn].Get([]byte(st.key))
			found := true
			if errors.Is(err, mvcc.ErrNotFound) {
				found = false
			} else if err != nil {
				t.Fatalf("Get(%q): %v", st.key, err)
			}
			events = append(events, diffReadEvent(st.txn, st.key, val, found))
		case diffSet:
			if err := txns[st.txn].Set([]byte(st.key), []byte(st.val)); err != nil {
				t.Fatalf("Set(%q): %v", st.key, err)
			}
			events = append(events, txn.HistoryEvent{
				Kind: txn.EventWrite, Txn: st.txn, Key: []byte(st.key), Value: []byte(st.val),
			})
		case diffDelete:
			if err := txns[st.txn].Delete([]byte(st.key)); err != nil {
				t.Fatalf("Delete(%q): %v", st.key, err)
			}
			events = append(events, txn.HistoryEvent{
				Kind: txn.EventWrite, Txn: st.txn, Key: []byte(st.key), Deleted: true,
			})
		case diffCommit:
			tx := txns[st.txn]
			if err := tx.Commit(); err == nil {
				events = append(events, txn.HistoryEvent{Kind: txn.EventCommit, Txn: st.txn})
			} else if errors.Is(err, txn.ErrWriteConflict) || errors.Is(err, txn.ErrSerializationFailure) {
				events = append(events, txn.HistoryEvent{Kind: txn.EventAbort, Txn: st.txn})
			} else {
				t.Fatalf("Commit: %v", err)
			}
			delete(txns, st.txn)
		case diffRollback:
			txns[st.txn].Rollback()
			events = append(events, txn.HistoryEvent{Kind: txn.EventAbort, Txn: st.txn})
			delete(txns, st.txn)
		default:
			t.Fatalf("langkah tidak dikenal: %d", st.kind)
		}
	}
	return events
}

type diffWrite struct {
	value   []byte
	deleted bool
}

type diffSQLTxn struct {
	view    ReadView
	readSeq uint64
	writes  map[string]diffWrite
	order   []string
}

func runSQLCommitDiff(t *testing.T, level txn.IsolationLevel, steps []diffStep) []txn.HistoryEvent {
	t.Helper()
	db, err := kv.Open("data", &kv.Options{InsecureNoEncryption: true, FS: vfs.NewMem(), SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	store := &KVStore{DB: db}
	cat, err := OpenCatalog(store)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	txns := make(map[uint64]*diffSQLTxn)
	events := make([]txn.HistoryEvent, 0, len(steps)+8)
	for _, st := range steps {
		switch st.kind {
		case diffBegin:
			var (
				view    ReadView
				readSeq uint64
			)
			if level == txn.RepeatableRead {
				view, err = store.OpenView()
				if err != nil {
					t.Fatal(err)
				}
				readSeq = view.Seq()
			} else {
				tmp, err := store.OpenView()
				if err != nil {
					t.Fatal(err)
				}
				readSeq = tmp.Seq()
				tmp.Release()
			}
			if err := cat.commits.begin(func() (uint64, error) { return readSeq, nil }); err != nil {
				t.Fatal(err)
			}
			txns[st.txn] = &diffSQLTxn{view: view, readSeq: readSeq, writes: make(map[string]diffWrite)}
			events = append(events, txn.HistoryEvent{Kind: txn.EventBegin, Txn: st.txn})
		case diffGet:
			tx := txns[st.txn]
			var (
				val   []byte
				found bool
			)
			if w, ok := tx.writes[st.key]; ok {
				if !w.deleted {
					val, found = w.value, true
				}
			} else if tx.view != nil {
				val, found, err = tx.view.Get([]byte(st.key))
				if err != nil {
					t.Fatal(err)
				}
			} else {
				view, err := store.OpenView()
				if err != nil {
					t.Fatal(err)
				}
				val, found, err = view.Get([]byte(st.key))
				view.Release()
				if err != nil {
					t.Fatal(err)
				}
			}
			events = append(events, diffReadEvent(st.txn, st.key, val, found))
		case diffSet:
			tx := txns[st.txn]
			if _, ok := tx.writes[st.key]; !ok {
				tx.order = append(tx.order, st.key)
			}
			tx.writes[st.key] = diffWrite{value: []byte(st.val)}
			events = append(events, txn.HistoryEvent{
				Kind: txn.EventWrite, Txn: st.txn, Key: []byte(st.key), Value: []byte(st.val),
			})
		case diffDelete:
			tx := txns[st.txn]
			if _, ok := tx.writes[st.key]; !ok {
				tx.order = append(tx.order, st.key)
			}
			tx.writes[st.key] = diffWrite{deleted: true}
			events = append(events, txn.HistoryEvent{
				Kind: txn.EventWrite, Txn: st.txn, Key: []byte(st.key), Deleted: true,
			})
		case diffCommit:
			tx := txns[st.txn]
			var puts []KeyValue
			var deletes [][]byte
			for _, k := range tx.order {
				w := tx.writes[k]
				if w.deleted {
					deletes = append(deletes, []byte(k))
				} else {
					puts = append(puts, KeyValue{Key: []byte(k), Value: w.value})
				}
			}
			commitErr := cat.commits.commit(ctx, store, tx.readSeq, puts, deletes)
			if commitErr == nil {
				events = append(events, txn.HistoryEvent{Kind: txn.EventCommit, Txn: st.txn})
			} else if errs.Is(commitErr, "IC2001") {
				events = append(events, txn.HistoryEvent{Kind: txn.EventAbort, Txn: st.txn})
			} else {
				t.Fatalf("commit SQL: %v", commitErr)
			}
			cat.commits.end(tx.readSeq)
			if tx.view != nil {
				tx.view.Release()
			}
			delete(txns, st.txn)
		case diffRollback:
			tx := txns[st.txn]
			cat.commits.end(tx.readSeq)
			if tx.view != nil {
				tx.view.Release()
			}
			events = append(events, txn.HistoryEvent{Kind: txn.EventAbort, Txn: st.txn})
			delete(txns, st.txn)
		default:
			t.Fatalf("langkah tidak dikenal: %d", st.kind)
		}
	}
	return events
}

func TestStage2_diferensialHistoryDenganTxnManager(t *testing.T) {
	for _, level := range []txn.IsolationLevel{txn.ReadCommitted, txn.RepeatableRead} {
		for _, seed := range []uint64{11, 29} {
			t.Run(fmt.Sprintf("%s_seed_%d", level, seed), func(t *testing.T) {
				steps := generateDiffSchedule(seed, 160)
				refEvents := runReferenceDiff(t, level, steps, seed)
				if anomalies := txn.CheckHistory(refEvents, level); len(anomalies) != 0 {
					t.Fatalf("history referensi beranomali: %v", anomalies)
				}
				sqlEvents := runSQLCommitDiff(t, level, steps)
				if anomalies := txn.CheckHistory(sqlEvents, level); len(anomalies) != 0 {
					t.Fatalf("history SQL beranomali: %v", anomalies)
				}
				if !reflect.DeepEqual(refEvents, sqlEvents) {
					t.Fatalf("history berbeda dari referensi\nref=%+v\nsql=%+v", refEvents, sqlEvents)
				}
			})
		}
	}
}
