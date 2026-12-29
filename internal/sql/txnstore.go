package sql

import (
	"context"
	"sort"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// ReadView tampilan baca konsisten pada satu titik commit.
type ReadView interface {
	Get(key []byte) (value []byte, found bool, err error)
	PrefixScanner
	RangeScanner
	// Seq commit terakhir yang terlihat.
	Seq() uint64
	Release()
}

// ViewOpener antarmuka opsional Store yang mendukung ReadView. Pembungkus
// yang menimpa metode baca wajib menimpa OpenView juga.
type ViewOpener interface {
	OpenView() (ReadView, error)
}

type scanFunc = func(key, value []byte) (bool, error)

// TxnStore menggabungkan ReadView dengan tulisan lokal yang belum
// di-commit; tulisan lokal menang. Apply hanya mengisi write set. Satu
// pemilik: tidak aman dipakai bersamaan.
//
// Store tanpa ViewOpener dibaca langsung, jadi tanpa isolasi snapshot.
type TxnStore struct {
	base   Store
	view   ReadView // nil bila base bukan ViewOpener
	writes map[string]localWrite
}

type localWrite struct {
	key     []byte // sama dengan kunci map; disimpan agar tidak disalin ulang
	value   []byte
	deleted bool
}

func openTxnStore(base Store) (*TxnStore, error) {
	t := &TxnStore{base: base}
	if vo, ok := base.(ViewOpener); ok {
		view, err := vo.OpenView()
		if err != nil {
			return nil, err
		}
		t.view = view
	}
	return t, nil
}

// readSeq titik baca; 0 bila Store tidak mendukung snapshot.
func (t *TxnStore) readSeq() uint64 {
	if t.view == nil {
		return 0
	}
	return t.view.Seq()
}

func (t *TxnStore) release() {
	if t.view != nil {
		t.view.Release()
	}
}

// Get membaca tulisan lokal lebih dulu, lalu view.
func (t *TxnStore) Get(key []byte) ([]byte, bool, error) {
	if w, ok := t.writes[string(key)]; ok {
		if w.deleted {
			return nil, false, nil
		}
		return append([]byte(nil), w.value...), true, nil
	}
	if t.view != nil {
		return t.view.Get(key)
	}
	return t.base.Get(key)
}

// Apply menambahkan puts lalu deletes ke write set. Kunci dan nilai
// tidak disalin, jadi pemanggil tidak boleh mengubahnya lagi.
func (t *TxnStore) Apply(ctx context.Context, puts []KeyValue, deletes [][]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.writes == nil {
		t.writes = make(map[string]localWrite, len(puts)+len(deletes))
	}
	for _, p := range puts {
		t.writes[string(p.Key)] = localWrite{key: p.Key, value: p.Value}
	}
	for _, k := range deletes {
		t.writes[string(k)] = localWrite{key: k, deleted: true}
	}
	return nil
}

// writeSet mengembalikan write set terurut kunci agar isi WAL deterministik.
func (t *TxnStore) writeSet() (puts []KeyValue, deletes [][]byte) {
	for _, k := range t.localKeys(nil, nil) {
		if w := t.writes[k]; w.deleted {
			deletes = append(deletes, w.key)
		} else {
			puts = append(puts, KeyValue{Key: w.key, Value: w.value})
		}
	}
	return puts, deletes
}

func (t *TxnStore) localKeys(lower, upper []byte) []string {
	if len(t.writes) == 0 {
		return nil
	}
	lo, hi := string(lower), string(upper)
	keys := make([]string, 0, len(t.writes))
	for k := range t.writes {
		if k >= lo && (upper == nil || k < hi) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// ScanPrefix memindai seluruh kunci berawalan prefix.
func (t *TxnStore) ScanPrefix(ctx context.Context, prefix []byte, fn func(key, value []byte) (bool, error)) error {
	var scanner PrefixScanner = t.view
	if t.view == nil {
		var ok bool
		if scanner, ok = t.base.(PrefixScanner); !ok {
			return errs.New("IC3012", "store tidak mendukung scan rentang", nil)
		}
	}
	return t.merge(ctx, t.localKeys(prefix, PrefixEnd(prefix)), fn, func(fn scanFunc) error {
		return scanner.ScanPrefix(ctx, prefix, fn)
	})
}

// ScanRange memindai lower <= kunci < upper; upper nil berarti tanpa batas.
func (t *TxnStore) ScanRange(ctx context.Context, lower, upper []byte, fn func(key, value []byte) (bool, error)) error {
	var scanner RangeScanner = t.view
	if t.view == nil {
		var ok bool
		if scanner, ok = t.base.(RangeScanner); !ok {
			return errs.New("IC3012", "store tidak mendukung range scan", nil)
		}
	}
	return t.merge(ctx, t.localKeys(lower, upper), fn, func(fn scanFunc) error {
		return scanner.ScanRange(ctx, lower, upper, fn)
	})
}

// supportsRangeScan melaporkan dukungan ScanRange yang sebenarnya: TxnStore
// selalu memiliki metodenya, tetapi Store di bawahnya belum tentu.
func supportsRangeScan(store Store) bool {
	if t, ok := store.(*TxnStore); ok && t.view == nil {
		store = t.base
	}
	_, ok := store.(RangeScanner)
	return ok
}

// merge menyisipkan kunci lokal terurut ke dalam scan dasar yang juga
// terurut.
func (t *TxnStore) merge(ctx context.Context, local []string, fn scanFunc, scan func(scanFunc) error) error {
	if len(local) == 0 {
		return scan(fn)
	}
	stopped := false
	emit := func(key, value []byte) (bool, error) {
		cont, err := fn(key, value)
		stopped = !cont || err != nil
		return cont, err
	}
	next := 0
	// emitLocal memancarkan kunci lokal sebelum before (nil = semua sisanya).
	emitLocal := func(before []byte) (bool, error) {
		for ; next < len(local) && (before == nil || local[next] < string(before)); next++ {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			w := t.writes[local[next]]
			if w.deleted {
				continue
			}
			if cont, err := emit(w.key, w.value); !cont || err != nil {
				return false, err
			}
		}
		return true, nil
	}
	err := scan(func(key, value []byte) (bool, error) {
		if cont, err := emitLocal(key); !cont || err != nil {
			return false, err
		}
		if next < len(local) && local[next] == string(key) {
			w := t.writes[local[next]]
			next++
			if w.deleted {
				return true, nil
			}
			value = w.value
		}
		return emit(key, value)
	})
	if err != nil || stopped {
		return err
	}
	_, err = emitLocal(nil)
	return err
}

// readSnapshot menjalankan fn pada Session sementara yang katalog dan
// datanya berasal dari titik commit yang sama.
func readSnapshot[T any](s *Session, fn func(run *Session) (T, error)) (T, error) {
	var zero T
	cat, tx, err := s.catalog.openView(s.store)
	if err != nil {
		return zero, err
	}
	defer tx.release()
	run, err := s.withStore(cat, tx)
	if err != nil {
		return zero, err
	}
	return fn(run)
}

// writeStatement seperti readSnapshot, tetapi tulisan fn di-commit sebagai
// satu batch bila fn berhasil. Hak tulis (ADR-0047) diambil sebelum snapshot
// supaya penulis berikutnya selalu melihat commit penulis sebelumnya.
func writeStatement[T any](ctx context.Context, s *Session, fn func(run *Session) (T, error)) (T, error) {
	var zero T
	unlock, err := s.catalog.lockWrites(ctx)
	if err != nil {
		return zero, err
	}
	defer unlock()
	var (
		cat *Catalog
		tx  *TxnStore
	)
	commits := s.catalog.commits
	err = commits.begin(func() (uint64, error) {
		var err error
		if cat, tx, err = s.catalog.openView(s.store); err != nil {
			return 0, err
		}
		return tx.readSeq(), nil
	})
	if err != nil {
		return zero, err
	}
	defer commits.end(tx.readSeq())
	defer tx.release()
	run, err := s.withStore(cat, tx)
	if err != nil {
		return zero, err
	}
	res, err := fn(run)
	if err != nil {
		return zero, err
	}
	puts, deletes := tx.writeSet()
	if len(puts) == 0 && len(deletes) == 0 {
		return res, nil
	}
	if err := commits.commit(ctx, s.store, tx.readSeq(), puts, deletes); err != nil {
		return zero, err
	}
	return res, nil
}

// withStore membuat Session sementara untuk satu pernyataan. Prepared
// statement sengaja tidak dibawa: PREPARE/EXECUTE berjalan di Session asal.
func (s *Session) withStore(cat *Catalog, store Store) (*Session, error) {
	mapper, err := NewKVMap(store)
	if err != nil {
		return nil, err
	}
	return &Session{
		catalog:      cat,
		store:        store,
		mapper:       mapper,
		rowIDs:       s.rowIDs,
		tx:           s.tx,
		systemTables: s.systemTables,
		runtime:      s.runtime,
	}, nil
}
