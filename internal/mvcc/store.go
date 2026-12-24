package mvcc

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"sync"
)

var (
	// ErrNotFound menandai kunci tidak ada atau terhapus pada snapshot.
	ErrNotFound = errors.New("mvcc: kunci tidak ditemukan")
	// ErrTimestampOrder menandai timestamp commit yang tidak lebih besar dari commit terakhir.
	ErrTimestampOrder = errors.New("mvcc: timestamp commit harus naik")
	// ErrSnapshotFuture menandai permintaan snapshot melewati commit terakhir.
	ErrSnapshotFuture = errors.New("mvcc: snapshot berada di masa depan")
	// ErrEmptyKey menandai mutasi atau kunci kosong.
	ErrEmptyKey = errors.New("mvcc: kunci kosong")
)

// Mutation satu perubahan kunci pada commit MVCC. Deleted true berarti
// tombstone; Value boleh kosong untuk put nilai kosong.
type Mutation struct {
	Key     []byte
	Value   []byte
	Deleted bool
}

// Put membuat mutasi penulisan nilai.
func Put(key, value []byte) Mutation {
	return Mutation{Key: key, Value: value}
}

// Delete membuat mutasi tombstone.
func Delete(key []byte) Mutation {
	return Mutation{Key: key, Deleted: true}
}

// Version satu versi nilai pada timestamp tertentu. Value adalah salinan
// milik pemanggil; Deleted true menandai tombstone.
type Version struct {
	Timestamp Timestamp
	Value     []byte
	Deleted   bool
}

// KeyValue satu entri hasil scan snapshot.
type KeyValue struct {
	Key   []byte
	Value []byte
}

// Store penyimpan versi MVCC in-memory yang thread-safe. Setiap commit
// memiliki timestamp global yang naik ketat dan atomik untuk seluruh
// mutasinya; snapshot membaca versi terbaru dengan timestamp <= snapshot.
type Store struct {
	mu         sync.RWMutex
	versions   map[string][]Version // per kunci, timestamp naik ketat
	lastCommit Timestamp

	// gcWatermark adalah ambang GC terakhir yang diterapkan; versi lebih tua
	// dari versi basis pada ambang ini boleh sudah dipadatkan. pins mencatat
	// timestamp snapshot aktif agar GC tidak melewatinya.
	gcWatermark Timestamp
	pins        map[uint64]Timestamp
	nextPin     uint64
}

// NewStore membuat Store MVCC kosong.
func NewStore() *Store {
	return &Store{
		versions: make(map[string][]Version),
		pins:     make(map[uint64]Timestamp),
	}
}

// Commit menerapkan seluruh mutasi secara atomik pada ts. ts harus lebih
// besar dari commit terakhir dan seluruh kunci tidak boleh kosong; bila
// validasi gagal, state tidak berubah. Mutasi dengan kunci sama dalam satu
// batch: yang terakhir menang. Batch kosong adalah no-op.
func (s *Store) Commit(ts Timestamp, mutations []Mutation) error {
	if len(mutations) == 0 {
		return nil
	}
	normalized, err := normalizeMutations(mutations)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if ts <= s.lastCommit {
		return fmt.Errorf("%w: commit=%s terakhir=%s", ErrTimestampOrder, ts, s.lastCommit)
	}
	for _, m := range normalized {
		key := string(m.Key)
		s.versions[key] = append(s.versions[key], Version{
			Timestamp: ts,
			Value:     m.Value,
			Deleted:   m.Deleted,
		})
	}
	s.lastCommit = ts
	return nil
}

func normalizeMutations(mutations []Mutation) ([]Mutation, error) {
	order := make([]string, 0, len(mutations))
	byKey := make(map[string]Mutation, len(mutations))
	for i, m := range mutations {
		if len(m.Key) == 0 {
			return nil, fmt.Errorf("%w: mutasi ke-%d", ErrEmptyKey, i+1)
		}
		key := string(m.Key)
		nm := Mutation{
			Key:     append([]byte(nil), m.Key...),
			Deleted: m.Deleted,
		}
		if !m.Deleted {
			nm.Value = append([]byte(nil), m.Value...)
		}
		if _, ok := byKey[key]; !ok {
			order = append(order, key)
		}
		byKey[key] = nm
	}
	out := make([]Mutation, 0, len(order))
	for _, key := range order {
		out = append(out, byKey[key])
	}
	return out, nil
}

// LastCommit mengembalikan timestamp commit terakhir (nol bila kosong).
func (s *Store) LastCommit() Timestamp {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastCommit
}

// Snapshot memotong tampilan konsisten pada commit terakhir.
func (s *Store) Snapshot() *Snapshot {
	s.mu.RLock()
	ts := s.lastCommit
	s.mu.RUnlock()
	return &Snapshot{store: s, ts: ts}
}

// SnapshotAt memotong tampilan pada timestamp historis ts (inklusif).
// ts tidak boleh melewati commit terakhir.
func (s *Store) SnapshotAt(ts Timestamp) (*Snapshot, error) {
	s.mu.RLock()
	last, wm := s.lastCommit, s.gcWatermark
	s.mu.RUnlock()
	if ts > last {
		return nil, fmt.Errorf("%w: snapshot=%s terakhir=%s", ErrSnapshotFuture, ts, last)
	}
	if ts < wm {
		return nil, fmt.Errorf("%w: snapshot=%s watermark=%s", ErrSnapshotTooOld, ts, wm)
	}
	return &Snapshot{store: s, ts: ts}, nil
}

// LatestTimestamp mengembalikan timestamp versi terbaru suatu kunci
// (termasuk tombstone) dan apakah kunci pernah ditulis.
func (s *Store) LatestTimestamp(key []byte) (Timestamp, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	vs := s.versions[string(key)]
	if len(vs) == 0 {
		return 0, false
	}
	return vs[len(vs)-1].Timestamp, true
}

// History mengembalikan seluruh versi suatu kunci urut timestamp naik.
// Nilai yang dikembalikan adalah salinan.
func (s *Store) History(key []byte) []Version {
	s.mu.RLock()
	defer s.mu.RUnlock()
	vs := s.versions[string(key)]
	out := make([]Version, len(vs))
	for i, v := range vs {
		out[i] = Version{
			Timestamp: v.Timestamp,
			Value:     append([]byte(nil), v.Value...),
			Deleted:   v.Deleted,
		}
	}
	return out
}

// Snapshot tampilan konsisten pada satu timestamp. Snapshot tidak berubah
// oleh commit setelahnya dan aman dibaca bersamaan.
type Snapshot struct {
	store *Store
	ts    Timestamp
}

// Timestamp mengembalikan titik potong snapshot.
func (s *Snapshot) Timestamp() Timestamp {
	if s == nil {
		return 0
	}
	return s.ts
}

// Get nilai kunci yang terlihat pada snapshot. ErrNotFound bila kunci
// belum ada atau versi terbaru yang terlihat adalah tombstone.
func (s *Snapshot) Get(key []byte) ([]byte, error) {
	if len(key) == 0 {
		return nil, ErrEmptyKey
	}
	if s == nil || s.store == nil {
		return nil, ErrNotFound
	}
	return s.store.getAt(key, s.ts)
}

// Scan mengembalikan pasangan kunci/nilai yang terlihat pada snapshot
// dalam rentang setengah-terbuka [lower, upper) terurut kunci menaik.
// lower/upper nil berarti tanpa batas.
func (s *Snapshot) Scan(lower, upper []byte) ([]KeyValue, error) {
	if s == nil || s.store == nil {
		return nil, nil
	}
	return s.store.scanAt(s.ts, lower, upper)
}

func (s *Store) getAt(key []byte, ts Timestamp) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	vs := s.versions[string(key)]
	idx := latestVisible(vs, ts)
	if idx < 0 || vs[idx].Deleted {
		return nil, ErrNotFound
	}
	return append([]byte(nil), vs[idx].Value...), nil
}

func (s *Store) scanAt(ts Timestamp, lower, upper []byte) ([]KeyValue, error) {
	if lower != nil && upper != nil && bytes.Compare(lower, upper) > 0 {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	keys := make([]string, 0, len(s.versions))
	for key := range s.versions {
		kb := []byte(key)
		if lower != nil && bytes.Compare(kb, lower) < 0 {
			continue
		}
		if upper != nil && bytes.Compare(kb, upper) >= 0 {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]KeyValue, 0, len(keys))
	for _, key := range keys {
		vs := s.versions[key]
		idx := latestVisible(vs, ts)
		if idx < 0 || vs[idx].Deleted {
			continue
		}
		out = append(out, KeyValue{
			Key:   []byte(key),
			Value: append([]byte(nil), vs[idx].Value...),
		})
	}
	return out, nil
}

// latestVisible mengembalikan indeks versi terbaru dengan timestamp <= ts,
// atau -1 bila tidak ada.
func latestVisible(vs []Version, ts Timestamp) int {
	idx := sort.Search(len(vs), func(i int) bool { return vs[i].Timestamp > ts })
	return idx - 1
}
