// Package txn menyediakan transaksi di atas store versi MVCC: snapshot
// isolation dengan deteksi konflik tulis-menulis (first-committer-wins).
package txn

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/Olyssara/IcoriaDB/internal/mvcc"
)

var (
	// ErrWriteConflict menandai transaksi menulis kunci yang sudah diubah
	// transaksi lain setelah snapshot transaksi ini diambil.
	ErrWriteConflict = errors.New("txn: konflik tulis-menulis")
	// ErrTxnClosed menandai operasi pada transaksi yang sudah commit/rollback.
	ErrTxnClosed = errors.New("txn: transaksi sudah selesai")
	// ErrEmptyKey menandai kunci kosong pada baca/tulis transaksi.
	ErrEmptyKey = mvcc.ErrEmptyKey
)

// Manager pemilik store MVCC dan clock HLC. Semua commit transaksi
// diserialisasi agar urutan timestamp sama dengan urutan commit dan
// pemeriksaan konflik atomik terhadap commit lain.
type Manager struct {
	clock    *mvcc.Clock
	store    *mvcc.Store
	commitMu sync.Mutex
}

// NewManager membuat Manager dengan store kosong. clock nil memakai jam
// nyata lewat mvcc.NewClock(nil).
func NewManager(clock *mvcc.Clock) *Manager {
	if clock == nil {
		clock = mvcc.NewClock(nil)
	}
	return &Manager{
		clock: clock,
		store: mvcc.NewStore(),
	}
}

// Snapshot mengembalikan snapshot state terbaru untuk pembacaan di luar
// transaksi. Snapshot tidak berubah oleh commit berikutnya.
func (m *Manager) Snapshot() *mvcc.Snapshot {
	return m.store.Snapshot()
}

// LastCommit mengembalikan timestamp commit terakhir (nol bila kosong).
func (m *Manager) LastCommit() mvcc.Timestamp {
	return m.store.LastCommit()
}

// Begin memulai transaksi snapshot isolation. Snapshot dibaca pada commit
// terakhir; transaksi melihat state itu ditambah tulisannya sendiri.
func (m *Manager) Begin() *Txn {
	return &Txn{
		manager:  m,
		snapshot: m.store.Snapshot(),
		writes:   make(map[string]writeOp),
	}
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

// Txn transaksi snapshot isolation. Txn bukan untuk dipakai beberapa
// goroutine sekaligus (satu pemilik); snapshot di dalamnya aman dibaca
// bersamaan dengan commit transaksi lain.
type Txn struct {
	manager  *Manager
	snapshot *mvcc.Snapshot
	writes   map[string]writeOp
	order    []string
	state    txnState
	commitTS mvcc.Timestamp
}

// SnapshotTimestamp mengembalikan titik baca transaksi.
func (t *Txn) SnapshotTimestamp() mvcc.Timestamp {
	if t == nil || t.snapshot == nil {
		return 0
	}
	return t.snapshot.Timestamp()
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
	if len(key) == 0 {
		return nil, ErrEmptyKey
	}
	if op, ok := t.writes[string(key)]; ok {
		if op.deleted {
			return nil, mvcc.ErrNotFound
		}
		return append([]byte(nil), op.value...), nil
	}
	return t.snapshot.Get(key)
}

// Set menyangga penulisan nilai pada transaksi. Nilai kosong sah dan
// dibedakan dari tombstone. Kunci kosong ditolak tanpa mengubah buffer.
func (t *Txn) Set(key, value []byte) error {
	if t == nil || t.manager == nil || t.state != stateActive {
		return ErrTxnClosed
	}
	if len(key) == 0 {
		return ErrEmptyKey
	}
	k := string(key)
	if _, ok := t.writes[k]; !ok {
		t.order = append(t.order, k)
	}
	t.writes[k] = writeOp{
		key:   append([]byte(nil), key...),
		value: append([]byte(nil), value...),
	}
	return nil
}

// Delete menyangga tombstone pada transaksi. Kunci kosong ditolak tanpa
// mengubah buffer.
func (t *Txn) Delete(key []byte) error {
	if t == nil || t.manager == nil || t.state != stateActive {
		return ErrTxnClosed
	}
	if len(key) == 0 {
		return ErrEmptyKey
	}
	k := string(key)
	if _, ok := t.writes[k]; !ok {
		t.order = append(t.order, k)
	}
	t.writes[k] = writeOp{
		key:     append([]byte(nil), key...),
		deleted: true,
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
	if lower != nil && upper != nil && bytes.Compare(lower, upper) >= 0 {
		return nil, nil
	}
	base, err := t.snapshot.Scan(lower, upper)
	if err != nil {
		return nil, err
	}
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
		t.state = stateAborted
		t.writes = nil
		t.order = nil
	}
}

// Commit menerapkan seluruh tulisan transaksi secara atomik. Sebelum
// menulis, setiap kunci yang ditulis diperiksa terhadap versi terbaru:
// versi dengan timestamp lebih besar dari snapshot berarti transaksi lain
// sudah commit lebih dulu, sehingga commit gagal ErrWriteConflict tanpa
// menulis apa pun dan transaksi menjadi aborted. Transaksi tanpa tulisan
// selesai tanpa mengalokasikan timestamp.
func (t *Txn) Commit() error {
	if t == nil || t.manager == nil || t.state != stateActive {
		return ErrTxnClosed
	}
	if len(t.order) == 0 {
		t.state = stateCommitted
		t.writes = nil
		return nil
	}

	m := t.manager
	m.commitMu.Lock()
	defer m.commitMu.Unlock()

	if t.state != stateActive {
		return ErrTxnClosed
	}
	snapTS := t.snapshot.Timestamp()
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
	return nil
}

func (t *Txn) abort() {
	t.state = stateAborted
	t.writes = nil
	t.order = nil
}
