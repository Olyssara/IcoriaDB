// Package txn menyediakan transaksi di atas store versi MVCC: snapshot
// isolation dengan deteksi konflik tulis-menulis (first-committer-wins).
package txn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/mvcc"
)

var (
	// ErrWriteConflict menandai transaksi menulis kunci yang sudah diubah
	// transaksi lain setelah snapshot awal transaksi ini diambil.
	ErrWriteConflict = errors.New("txn: konflik tulis-menulis")
	// ErrTxnClosed menandai operasi pada transaksi yang sudah commit/rollback.
	ErrTxnClosed = errors.New("txn: transaksi sudah selesai")
	// ErrEmptyKey menandai kunci kosong pada baca/tulis transaksi.
	ErrEmptyKey = mvcc.ErrEmptyKey
	// ErrInvalidIsolation menandai nama/level isolasi yang tidak dikenal.
	ErrInvalidIsolation = errors.New("txn: level isolasi tidak dikenal")
	// ErrUnsupportedIsolation menandai level isolasi yang dikenali tetapi
	// implementasinya belum tersedia. Seluruh level yang dikenal saat ini
	// sudah dapat dimulai; error dipertahankan untuk kompatibilitas API.
	ErrUnsupportedIsolation = errors.New("txn: level isolasi belum didukung")
	// ErrSerializationFailure menandai transaksi SERIALIZABLE yang dibatalkan
	// karena akan membentuk siklus ketergantungan serialisasi (SSI).
	ErrSerializationFailure = errors.New("txn: kegagalan serialisasi")
)

// IsolationLevel level isolasi transaksi yang dipetakan dari nama SQL dan
// protokol. RepeatableRead berperilaku snapshot isolation; ReadCommitted
// mengambil snapshot baru pada setiap Get/Scan.
type IsolationLevel uint8

const (
	// ReadCommitted membaca snapshot terbaru pada setiap operasi baca dan
	// tetap memeriksa konflik tulis terhadap snapshot awal transaksi.
	ReadCommitted IsolationLevel = iota + 1
	// RepeatableRead memakai satu snapshot untuk seluruh transaksi
	// (snapshot isolation / first-committer-wins).
	RepeatableRead
	// Serializable memakai snapshot isolation dengan pelacakan read set
	// (key dan rentang Scan) serta validasi graf ketergantungan serialisasi
	// saat commit (SSI); transaksi yang membentuk siklus dibatalkan.
	Serializable
)

// String mengembalikan nama SQL level isolasi.
func (l IsolationLevel) String() string {
	switch l {
	case ReadCommitted:
		return "read committed"
	case RepeatableRead:
		return "repeatable read"
	case Serializable:
		return "serializable"
	default:
		return "invalid"
	}
}

// ParseIsolationLevel memetakan nama level SQL/protokol (case-insensitive)
// ke IsolationLevel. READ UNCOMMITTED dipetakan ke ReadCommitted mengikuti
// perilaku umum PostgreSQL; nama tidak dikenal menghasilkan
// ErrInvalidIsolation.
func ParseIsolationLevel(name string) (IsolationLevel, error) {
	normalized := strings.Join(strings.Fields(strings.ToLower(name)), " ")
	switch normalized {
	case "read committed", "read uncommitted":
		return ReadCommitted, nil
	case "repeatable read", "snapshot isolation":
		return RepeatableRead, nil
	case "serializable":
		return Serializable, nil
	default:
		return 0, fmt.Errorf("%w: %q", ErrInvalidIsolation, name)
	}
}

// Manager pemilik store MVCC dan clock HLC. Semua commit transaksi
// diserialisasi agar urutan timestamp sama dengan urutan commit dan
// pemeriksaan konflik atomik terhadap commit lain.
type Manager struct {
	clock    *mvcc.Clock
	txClock  env.Clock
	limits   TransactionLimits
	store    *mvcc.Store
	locks    *LockManager
	commitMu sync.Mutex
	nextTxn  atomic.Uint64

	ssiMu        sync.Mutex
	ssiActive    map[uint64]mvcc.Timestamp
	ssiCommitted []*ssiRecord
}

// NewManager membuat Manager dengan store kosong dan batas transaksi
// default (DefaultTransactionLimits). clock nil memakai jam nyata lewat
// mvcc.NewClock(nil); umur transaksi diukur dengan env.RealClock.
func NewManager(clock *mvcc.Clock) *Manager {
	m, _ := NewManagerWithOptions(clock, ManagerOptions{Limits: DefaultTransactionLimits()})
	return m
}

// LockManager mengembalikan lock manager yang dipakai transaksi manager.
func (m *Manager) LockManager() *LockManager {
	if m == nil {
		return nil
	}
	return m.locks
}

// Snapshot mengembalikan snapshot state terbaru untuk pembacaan di luar
// transaksi. Snapshot tidak berubah oleh commit berikutnya, tetapi pemanggil
// yang ingin membacanya melewati GC harus meminnya lewat Store.Pin atau
// memakai mvcc.Store.SnapshotPinned.
func (m *Manager) Snapshot() *mvcc.Snapshot {
	return m.store.Snapshot()
}

// LastCommit mengembalikan timestamp commit terakhir (nol bila kosong).
func (m *Manager) LastCommit() mvcc.Timestamp {
	return m.store.LastCommit()
}

// GC menjalankan garbage collection versi MVCC. Transaksi aktif memin
// snapshot awal mereka sehingga versi yang masih dibutuhkan tidak dibuang;
// watermark berhenti pada snapshot aktif tertua dan maju setelah transaksi
// selesai.
func (m *Manager) GC() (mvcc.GCStats, error) {
	if m == nil || m.store == nil {
		return mvcc.GCStats{}, nil
	}
	return m.store.GC()
}

// GCWatermark mengembalikan watermark GC terakhir yang diterapkan.
func (m *Manager) GCWatermark() mvcc.Timestamp {
	if m == nil || m.store == nil {
		return 0
	}
	return m.store.GCWatermark()
}

// Begin memulai transaksi snapshot isolation (RepeatableRead), perilaku
// default yang sama dengan versi sebelumnya.
func (m *Manager) Begin() *Txn {
	tx, _ := m.BeginWithIsolation(RepeatableRead)
	return tx
}

// BeginWithIsolation memulai transaksi dengan level isolasi tertentu.
// Serializable memakai snapshot RepeatableRead ditambah pelacakan read set
// dan validasi SSI saat commit. Nilai tak dikenal ditolak ErrInvalidIsolation.
func (m *Manager) BeginWithIsolation(level IsolationLevel) (*Txn, error) {
	switch level {
	case ReadCommitted, RepeatableRead:
	case Serializable:
		// Snapshot, pin GC, dan registrasi aktif harus atomik terhadap
		// commit Serializable agar record yang dipangkas prune tidak
		// dibutuhkan oleh transaksi yang baru mendaftar.
		m.ssiMu.Lock()
		snap, unpin, err := m.store.SnapshotPinned()
		if err != nil {
			m.ssiMu.Unlock()
			return nil, fmt.Errorf("txn: pin snapshot: %w", err)
		}
		tx := &Txn{
			manager:   m,
			id:        m.nextTxn.Add(1),
			isolation: level,
			startTS:   snap.Timestamp(),
			started:   m.txClock.Now(),
			snapshot:  snap,
			writes:    make(map[string]writeOp),
			unpin:     unpin,
		}
		m.ssiActive[tx.id] = tx.startTS
		m.ssiMu.Unlock()
		return tx, nil
	default:
		return nil, fmt.Errorf("%w: %d", ErrInvalidIsolation, level)
	}
	snap, unpin, err := m.store.SnapshotPinned()
	if err != nil {
		return nil, fmt.Errorf("txn: pin snapshot: %w", err)
	}
	return &Txn{
		manager:   m,
		id:        m.nextTxn.Add(1),
		isolation: level,
		startTS:   snap.Timestamp(),
		started:   m.txClock.Now(),
		snapshot:  snap,
		writes:    make(map[string]writeOp),
		unpin:     unpin,
	}, nil
}

type txnState uint8

const (
	stateActive txnState = iota
	stateCommitted
	stateAborted
)

type writeOp struct {
	key     []byte
	value   []byte
	deleted bool
}

// Txn transaksi snapshot isolation atau read committed. Txn bukan untuk
// dipakai beberapa goroutine sekaligus (satu pemilik); snapshot di
// dalamnya aman dibaca bersamaan dengan commit transaksi lain.
type Txn struct {
	manager    *Manager
	id         uint64
	isolation  IsolationLevel
	startTS    mvcc.Timestamp
	started    time.Time
	snapshot   *mvcc.Snapshot // dipakai RepeatableRead/Serializable; ReadCommitted membaca snapshot baru
	writes     map[string]writeOp
	order      []string
	writeBytes int
	state      txnState
	commitTS   mvcc.Timestamp

	// readKeys/readRanges hanya diisi dan diakses oleh goroutine pemilik
	// transaksi; setelah commit record-nya menjadi immutable di Manager.
	readKeys   map[string]struct{}
	readRanges []ssiRange

	// savepoints adalah stack savepoint aktif (nama terbaru di akhir).
	savepoints []savepoint

	// unpin melepas pin snapshot awal di mvcc.Store saat transaksi selesai.
	unpin func()
}

// IsolationLevel mengembalikan level isolasi transaksi.
func (t *Txn) IsolationLevel() IsolationLevel {
	if t == nil {
		return 0
	}
	return t.isolation
}

// SnapshotTimestamp mengembalikan titik baca awal transaksi. Untuk
// ReadCommitted, Get/Scan berikutnya dapat memakai snapshot yang lebih baru.
func (t *Txn) SnapshotTimestamp() mvcc.Timestamp {
	if t == nil {
		return 0
	}
	return t.startTS
}

func (t *Txn) readSnapshot() *mvcc.Snapshot {
	if t.isolation == ReadCommitted {
		return t.manager.store.Snapshot()
	}
	return t.snapshot
}

// CommitTimestamp mengembalikan timestamp commit transaksi (nol bila belum
// commit atau transaksi hanya-baca).
func (t *Txn) CommitTimestamp() mvcc.Timestamp {
	if t == nil {
		return 0
	}
	return t.commitTS
}

// Get membaca kunci dengan read-your-writes: tulisan/penghapusan lokal
// transaksi mendahului snapshot. Tombstone lokal menghasilkan
// mvcc.ErrNotFound.
func (t *Txn) Get(key []byte) ([]byte, error) {
	if t == nil || t.manager == nil || t.state != stateActive {
		return nil, ErrTxnClosed
	}
	if err := t.checkLimits(); err != nil {
		return nil, err
	}
	if len(key) == 0 {
		return nil, ErrEmptyKey
	}
	if op, ok := t.writes[string(key)]; ok {
		if op.deleted {
			return nil, mvcc.ErrNotFound
		}
		return append([]byte(nil), op.value...), nil
	}
	val, err := t.readSnapshot().Get(key)
	if err == nil || errors.Is(err, mvcc.ErrNotFound) {
		t.recordReadKey(key)
	}
	return val, err
}

// Set menyangga penulisan nilai pada transaksi. Nilai kosong sah dan
// dibedakan dari tombstone. Kunci kosong ditolak tanpa mengubah buffer.
func (t *Txn) Set(key, value []byte) error {
	if t == nil || t.manager == nil || t.state != stateActive {
		return ErrTxnClosed
	}
	if err := t.checkLimits(); err != nil {
		return err
	}
	if len(key) == 0 {
		return ErrEmptyKey
	}
	op := writeOp{
		key:   append([]byte(nil), key...),
		value: append([]byte(nil), value...),
	}
	k := string(key)
	totalWrites, err := t.checkWriteSize(k, op)
	if err != nil {
		return err
	}
	if _, ok := t.writes[k]; !ok {
		t.order = append(t.order, k)
	}
	t.writes[k] = op
	t.writeBytes = totalWrites
	return nil
}

// Delete menyangga tombstone pada transaksi. Kunci kosong ditolak tanpa
// mengubah buffer.
func (t *Txn) Delete(key []byte) error {
	if t == nil || t.manager == nil || t.state != stateActive {
		return ErrTxnClosed
	}
	if err := t.checkLimits(); err != nil {
		return err
	}
	if len(key) == 0 {
		return ErrEmptyKey
	}
	op := writeOp{
		key:     append([]byte(nil), key...),
		deleted: true,
	}
	k := string(key)
	totalWrites, err := t.checkWriteSize(k, op)
	if err != nil {
		return err
	}
	if _, ok := t.writes[k]; !ok {
		t.order = append(t.order, k)
	}
	t.writes[k] = op
	t.writeBytes = totalWrites
	return nil
}

// Lock meminta kunci pada key untuk transaksi ini. Mode LockShared
// kompatibel dengan pembaca lain, sedangkan LockExclusive memerlukan akses
// tunggal. Bila kunci tidak tersedia, policy menentukan apakah menunggu
// (WaitBlock), gagal ErrLockNotAvailable (WaitNoWait), atau gagal
// ErrLockSkipped (WaitSkipLocked). Deadlock yang melibatkan transaksi ini
// membatalkan transaksi, melepas seluruh kuncinya, dan mengembalikan
// ErrDeadlock. Seluruh kunci dilepas otomatis saat commit, rollback, atau
// abort.
func (t *Txn) Lock(ctx context.Context, key []byte, mode LockMode, policy WaitPolicy) error {
	if t == nil || t.manager == nil || t.state != stateActive {
		return ErrTxnClosed
	}
	if err := t.checkLimits(); err != nil {
		return err
	}
	if len(key) == 0 {
		return ErrEmptyKey
	}
	err := t.manager.locks.Acquire(ctx, t.id, key, mode, policy)
	if errors.Is(err, ErrDeadlock) {
		t.abort()
		return err
	}
	if err != nil {
		return err
	}
	// Tunggu kunci dapat melampaui batas umur; periksa lagi sebelum sukses
	// agar transaksi kedaluwarsa tidak memegang kunci baru.
	if err := t.checkLimits(); err != nil {
		return err
	}
	return nil
}

// Scan mengembalikan pasangan kunci/nilai yang terlihat transaksi dalam
// rentang setengah-terbuka [lower, upper) terurut kunci menaik, termasuk
// tulisan lokal yang menimpa atau menghapus baris snapshot.
func (t *Txn) Scan(lower, upper []byte) ([]mvcc.KeyValue, error) {
	if t == nil || t.manager == nil || t.state != stateActive {
		return nil, ErrTxnClosed
	}
	if err := t.checkLimits(); err != nil {
		return nil, err
	}
	if lower != nil && upper != nil && bytes.Compare(lower, upper) >= 0 {
		return nil, nil
	}
	base, err := t.readSnapshot().Scan(lower, upper)
	if err != nil {
		return nil, err
	}
	t.recordReadRange(lower, upper)
	if len(t.order) == 0 {
		return base, nil
	}
	byKey := make(map[string][]byte, len(base)+len(t.order))
	for _, kv := range base {
		byKey[string(kv.Key)] = kv.Value
	}
	for _, k := range t.order {
		op := t.writes[k]
		kb := []byte(k)
		if lower != nil && bytes.Compare(kb, lower) < 0 {
			continue
		}
		if upper != nil && bytes.Compare(kb, upper) >= 0 {
			continue
		}
		if op.deleted {
			delete(byKey, k)
			continue
		}
		byKey[k] = op.value
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]mvcc.KeyValue, 0, len(keys))
	for _, k := range keys {
		out = append(out, mvcc.KeyValue{
			Key:   []byte(k),
			Value: append([]byte(nil), byKey[k]...),
		})
	}
	return out, nil
}

// Rollback membatalkan transaksi tanpa menulis ke store. Aman dipanggil
// berulang dan pada transaksi yang sudah selesai.
func (t *Txn) Rollback() {
	if t == nil {
		return
	}
	if t.state == stateActive {
		t.abort()
	}
}

// Commit menerapkan seluruh tulisan transaksi secara atomik. Sebelum
// menulis, setiap kunci yang ditulis diperiksa terhadap versi terbaru:
// versi dengan timestamp lebih besar dari snapshot berarti transaksi lain
// sudah commit lebih dulu, sehingga commit gagal ErrWriteConflict tanpa
// menulis apa pun dan transaksi menjadi aborted. Transaksi Serializable
// juga memvalidasi graf ketergantungan serialisasi dan gagal
// ErrSerializationFailure bila akan membentuk siklus. Transaksi tanpa
// tulisan selesai tanpa mengalokasikan timestamp.
func (t *Txn) Commit() error {
	if t == nil || t.manager == nil || t.state != stateActive {
		return ErrTxnClosed
	}
	if err := t.checkLimits(); err != nil {
		return err
	}
	if t.isolation == Serializable {
		return t.commitSerializable()
	}
	if len(t.order) == 0 {
		t.state = stateCommitted
		t.writes = nil
		t.order = nil
		t.writeBytes = 0
		t.savepoints = nil
		t.releaseResources()
		return nil
	}

	m := t.manager
	m.commitMu.Lock()
	defer m.commitMu.Unlock()

	if t.state != stateActive {
		return ErrTxnClosed
	}
	if err := t.checkLimits(); err != nil {
		return err
	}
	snapTS := t.startTS
	for _, k := range t.order {
		latest, ok := m.store.LatestTimestamp([]byte(k))
		if ok && latest > snapTS {
			t.abort()
			return fmt.Errorf("%w: snapshot=%s versi terbaru=%s",
				ErrWriteConflict, snapTS, latest)
		}
	}

	ts, err := m.clock.Now()
	if err != nil {
		t.abort()
		return fmt.Errorf("txn: ambil timestamp commit: %w", err)
	}
	mutations := make([]mvcc.Mutation, 0, len(t.order))
	for _, k := range t.order {
		op := t.writes[k]
		if op.deleted {
			mutations = append(mutations, mvcc.Delete(op.key))
			continue
		}
		mutations = append(mutations, mvcc.Put(op.key, op.value))
	}
	if err := m.store.Commit(ts, mutations); err != nil {
		t.abort()
		return fmt.Errorf("txn: commit: %w", err)
	}
	t.commitTS = ts
	t.state = stateCommitted
	t.writes = nil
	t.order = nil
	t.writeBytes = 0
	t.savepoints = nil
	t.releaseResources()
	return nil
}

// commitSerializable menjalankan commit transaksi SERIALIZABLE di bawah
// commitMu lalu ssiMu. Validasi graf dilakukan sebelum store.Commit sehingga
// kegagalan SSI tidak meninggalkan tulisan sebagian.
func (t *Txn) commitSerializable() error {
	m := t.manager
	m.commitMu.Lock()
	defer m.commitMu.Unlock()
	if err := t.checkLimits(); err != nil {
		return err
	}

	m.ssiMu.Lock()
	if t.state != stateActive {
		m.ssiMu.Unlock()
		return ErrTxnClosed
	}
	fail := func(err error) error {
		t.ssiAbortLocked(m)
		m.ssiMu.Unlock()
		t.releaseResources()
		return err
	}

	snapTS := t.startTS
	for _, k := range t.order {
		latest, ok := m.store.LatestTimestamp([]byte(k))
		if ok && latest > snapTS {
			return fail(fmt.Errorf("%w: snapshot=%s versi terbaru=%s",
				ErrWriteConflict, snapTS, latest))
		}
	}

	hasWrites := len(t.order) > 0
	var ts mvcc.Timestamp
	if hasWrites {
		var err error
		ts, err = m.clock.Now()
		if err != nil {
			return fail(fmt.Errorf("txn: ambil timestamp commit: %w", err))
		}
	}
	record := t.newSSIRecord(ts)
	records := make([]*ssiRecord, len(m.ssiCommitted)+1)
	copy(records, m.ssiCommitted)
	records[len(m.ssiCommitted)] = record
	if hasSSICycle(records) {
		return fail(fmt.Errorf("%w: transaksi=%d", ErrSerializationFailure, t.id))
	}

	if hasWrites {
		mutations := make([]mvcc.Mutation, 0, len(t.order))
		for _, k := range t.order {
			op := t.writes[k]
			if op.deleted {
				mutations = append(mutations, mvcc.Delete(op.key))
				continue
			}
			mutations = append(mutations, mvcc.Put(op.key, op.value))
		}
		if err := m.store.Commit(ts, mutations); err != nil {
			return fail(fmt.Errorf("txn: commit: %w", err))
		}
	}

	m.ssiCommitted = append(m.ssiCommitted, record)
	t.commitTS = ts
	t.state = stateCommitted
	t.writes = nil
	t.order = nil
	t.writeBytes = 0
	t.readKeys = nil
	t.readRanges = nil
	t.savepoints = nil
	delete(m.ssiActive, t.id)
	m.pruneSSILocked()
	m.ssiMu.Unlock()
	t.releaseResources()
	return nil
}

func (t *Txn) abort() {
	if t != nil && t.manager != nil && t.isolation == Serializable && t.id != 0 {
		m := t.manager
		m.ssiMu.Lock()
		t.ssiAbortLocked(m)
		m.ssiMu.Unlock()
		t.releaseResources()
		return
	}
	t.state = stateAborted
	t.writes = nil
	t.order = nil
	t.writeBytes = 0
	t.savepoints = nil
	t.releaseResources()
}

func (t *Txn) releaseResources() {
	t.releaseLocks()
	t.releasePin()
}

func (t *Txn) releaseLocks() {
	if t != nil && t.manager != nil && t.manager.locks != nil && t.id != 0 {
		t.manager.locks.Release(t.id)
	}
}

func (t *Txn) releasePin() {
	if t != nil && t.unpin != nil {
		t.unpin()
		t.unpin = nil
	}
}
