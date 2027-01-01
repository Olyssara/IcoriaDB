package sql

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/txn"
)

// writeSetEntryOverhead menyamakan akuntansi batas byte write set dengan
// estimatedBatchBytes engine (8 byte seq + 32 byte overhead per operasi).
const writeSetEntryOverhead = 40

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
	base       Store
	view       ReadView // nil bila base bukan ViewOpener
	writes     map[string]localWrite
	maxWrites  int
	maxBytes   int64
	writeBytes int64
	reads      *ssiReadSet
}

// setLimits memasang batas write set transaksi. Nol berarti tanpa batas.
func (t *TxnStore) setLimits(maxWrites int, maxBytes int64) {
	if t == nil {
		return
	}
	t.maxWrites = maxWrites
	t.maxBytes = maxBytes
	t.recount()
}

func writeSetEntrySize(key, value []byte, deleted bool) int64 {
	n := int64(len(key)) + writeSetEntryOverhead
	if !deleted {
		n += int64(len(value))
	}
	return n
}

// recount menghitung ulang ukuran write set setelah transfer/rollback map.
func (t *TxnStore) recount() {
	var total int64
	for _, w := range t.writes {
		total += writeSetEntrySize(w.key, w.value, w.deleted)
	}
	t.writeBytes = total
}

// discardPutsByPrefixes membuang tulisan lokal baru (bukan tombstone) yang
// berada di bawah salah satu prefix. Dipakai DDL DROP untuk data/indeks
// yang dibuat dalam transaksi sama; tombstone dipertahankan agar penghapusan
// data ter-commit tetap ikut batch.
func (t *TxnStore) discardPutsByPrefixes(prefixes [][]byte) {
	if t == nil || len(t.writes) == 0 || len(prefixes) == 0 {
		return
	}
	for key, w := range t.writes {
		if w.deleted {
			continue
		}
		for _, prefix := range prefixes {
			if bytes.HasPrefix(w.key, prefix) {
				t.writeBytes -= writeSetEntrySize(w.key, w.value, w.deleted)
				delete(t.writes, key)
				break
			}
		}
	}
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
	var (
		value []byte
		found bool
		err   error
	)
	if t.view != nil {
		value, found, err = t.view.Get(key)
	} else {
		value, found, err = t.base.Get(key)
	}
	if err == nil && t.reads != nil {
		t.reads.recordKey(key)
	}
	return value, found, err
}

// Apply menambahkan puts lalu deletes ke write set. Kunci dan nilai
// tidak disalin, jadi pemanggil tidak boleh mengubahnya lagi. Batas jumlah
// kunci dan byte diperiksa sebelum mutasi sehingga pelanggaran tidak
// mengubah write set.
func (t *TxnStore) Apply(ctx context.Context, puts []KeyValue, deletes [][]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.maxWrites == 0 && t.maxBytes == 0 {
		if t.writes == nil {
			t.writes = make(map[string]localWrite, len(puts)+len(deletes))
		}
		for _, p := range puts {
			k := string(p.Key)
			if old, exists := t.writes[k]; exists {
				t.writeBytes -= writeSetEntrySize(old.key, old.value, old.deleted)
			}
			w := localWrite{key: p.Key, value: p.Value}
			t.writeBytes += writeSetEntrySize(w.key, w.value, false)
			t.writes[k] = w
		}
		for _, key := range deletes {
			k := string(key)
			if old, exists := t.writes[k]; exists {
				t.writeBytes -= writeSetEntrySize(old.key, old.value, old.deleted)
			}
			w := localWrite{key: key, deleted: true}
			t.writeBytes += writeSetEntrySize(w.key, nil, true)
			t.writes[k] = w
		}
		return nil
	}

	type pendingWrite struct {
		write localWrite
	}
	pending := make(map[string]pendingWrite, len(puts)+len(deletes))
	for _, p := range puts {
		pending[string(p.Key)] = pendingWrite{write: localWrite{key: p.Key, value: p.Value}}
	}
	for _, key := range deletes {
		pending[string(key)] = pendingWrite{write: localWrite{key: key, deleted: true}}
	}
	total := t.writeBytes
	count := len(t.writes)
	for k, pw := range pending {
		old, exists := t.writes[k]
		if exists {
			total -= writeSetEntrySize(old.key, old.value, old.deleted)
		} else {
			count++
		}
		w := pw.write
		total += writeSetEntrySize(w.key, w.value, w.deleted)
	}
	if t.maxWrites > 0 && count > t.maxWrites {
		return fmt.Errorf("%w: jumlah kunci=%d batas=%d", txn.ErrTxnTooLarge, count, t.maxWrites)
	}
	if t.maxBytes > 0 && total > t.maxBytes {
		return fmt.Errorf("%w: ukuran=%d batas=%d", txn.ErrTxnTooLarge, total, t.maxBytes)
	}
	if t.writes == nil {
		t.writes = make(map[string]localWrite, len(pending))
	}
	for k, pw := range pending {
		t.writes[k] = pw.write
	}
	t.writeBytes = total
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
	if t.reads != nil {
		t.reads.recordRange(prefix, PrefixEnd(prefix))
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
	if t.reads != nil {
		t.reads.recordRange(lower, upper)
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
	s.configureTxnStore(tx)
	defer tx.release()
	run, err := s.withStore(cat, tx)
	if err != nil {
		return zero, err
	}
	return fn(run)
}

// writeStatement menjalankan fn sebagai satu pernyataan tulis autocommit
// tanpa target tabel eksplisit. Pemanggil DML/COPY sebaiknya memakai
// writeStatementTargets agar kunci tabel shared diambil sebelum snapshot.
func writeStatement[T any](ctx context.Context, s *Session, fn func(run *Session) (T, error)) (T, error) {
	return writeStatementTargets(ctx, s, nil, fn)
}

// writeStatementTargets menjalankan fn sebagai satu pernyataan tulis
// (RFC 0005 tahap 2). Kunci tabel shared diambil sebelum snapshot; kunci
// baris/penjaga diambil selama fn berjalan dengan owner yang sama. Bila
// kunci bertabrakan dengan commit setelah snapshot, READ COMMITTED
// mengulang fn dengan snapshot baru sambil tetap memegang kunci, sedangkan
// REPEATABLE READ gagal 40001.
func writeStatementTargets[T any](ctx context.Context, s *Session, targets []QualifiedName, fn func(run *Session) (T, error)) (T, error) {
	var zero T
	if s == nil || s.catalog == nil || s.catalog.locks == nil {
		return zero, errs.New("IC2004", "katalog Session belum siap untuk kunci tulis", nil)
	}
	wl := newWriteLocks(s.catalog, s.catalog.newLockOwner())
	if s.tx != nil {
		wl.isolation = s.tx.IsolationLevel()
	}
	defer s.catalog.locks.Release(wl.owner)
	for range maxStatementRetries {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if err := s.lockStatementTables(ctx, targets, wl); err != nil {
			return zero, err
		}
		res, err := writeStatementOnce(ctx, s, wl, fn)
		if errors.Is(err, errRetryStatement) {
			continue
		}
		if err != nil {
			return zero, err
		}
		return res, nil
	}
	return zero, errs.New("IC2001", "konflik berulang saat menulis; ulangi transaksi", nil)
}

func writeStatementOnce[T any](ctx context.Context, s *Session, wl *writeLocks, fn func(run *Session) (T, error)) (T, error) {
	var zero T
	var (
		cat *Catalog
		tx  *TxnStore
	)
	commits := s.catalog.commits
	err := commits.begin(func() (uint64, error) {
		var err error
		if cat, tx, err = s.catalog.openView(s.store); err != nil {
			return 0, err
		}
		s.configureTxnStore(tx)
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
	run.wlocks = wl
	wl.readSeq = tx.readSeq()
	res, err := fn(run)
	if err != nil {
		return zero, err
	}
	puts, deletes := tx.writeSet()
	if len(puts) == 0 && len(deletes) == 0 {
		return res, nil
	}
	if err := commits.commitWithLocks(ctx, s.store, tx.readSeq(), puts, deletes, wl.recordKeys(), wl.conflictKeys()); err != nil {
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
		wlocks:       s.wlocks,
		systemTables: s.systemTables,
		runtime:      s.runtime,
		txnConfig:    s.txnConfig,
		batchCap:     s.batchCap,
	}, nil
}
