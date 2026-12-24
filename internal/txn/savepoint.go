package txn

import (
	"errors"
)

var (
	// ErrSavepointNotFound menandai nama savepoint yang tidak ada pada
	// transaksi aktif.
	ErrSavepointNotFound = errors.New("txn: savepoint tidak ditemukan")
	// ErrEmptySavepointName menandai nama savepoint kosong.
	ErrEmptySavepointName = errors.New("txn: nama savepoint kosong")
)

// savepoint menyimpan state transaksi pada titik Savepoint: buffer tulisan
// serta read set SSI. Nilai writeOp dan batas rentang tidak pernah diubah di
// tempat setelah disimpan, sehingga salinan peta/slice sudah cukup.
type savepoint struct {
	name       string
	writes     map[string]writeOp
	order      []string
	writeBytes int
	readKeys   map[string]struct{}
	readRanges []ssiRange
}

func cloneWriteBuffer(writes map[string]writeOp, order []string) (map[string]writeOp, []string) {
	out := make(map[string]writeOp, len(writes))
	for k, op := range writes {
		out[k] = op
	}
	var orderCopy []string
	if len(order) > 0 {
		orderCopy = append([]string(nil), order...)
	}
	return out, orderCopy
}

func cloneReadSet(keys map[string]struct{}, ranges []ssiRange) (map[string]struct{}, []ssiRange) {
	var keysCopy map[string]struct{}
	if len(keys) > 0 {
		keysCopy = make(map[string]struct{}, len(keys))
		for k := range keys {
			keysCopy[k] = struct{}{}
		}
	}
	var rangesCopy []ssiRange
	if len(ranges) > 0 {
		rangesCopy = append([]ssiRange(nil), ranges...)
	}
	return keysCopy, rangesCopy
}

func (t *Txn) savepointIndex(name string) int {
	for i := len(t.savepoints) - 1; i >= 0; i-- {
		if t.savepoints[i].name == name {
			return i
		}
	}
	return -1
}

// Savepoint menandai titik pemulihan bernama di dalam transaksi aktif.
// Nama kosong ditolak ErrEmptySavepointName; nama yang sama boleh dipakai
// berulang dan nama terbaru yang dirujuk oleh RollbackToSavepoint/
// ReleaseSavepoint. Savepoint tidak diturunkan menjadi kunci terpisah:
// kunci yang sudah diperoleh tetap dipegang sampai transaksi selesai.
func (t *Txn) Savepoint(name string) error {
	if t == nil || t.manager == nil || t.state != stateActive {
		return ErrTxnClosed
	}
	if err := t.checkLimits(); err != nil {
		return err
	}
	if name == "" {
		return ErrEmptySavepointName
	}
	writes, order := cloneWriteBuffer(t.writes, t.order)
	readKeys, readRanges := cloneReadSet(t.readKeys, t.readRanges)
	t.savepoints = append(t.savepoints, savepoint{
		name:       name,
		writes:     writes,
		order:      order,
		writeBytes: t.writeBytes,
		readKeys:   readKeys,
		readRanges: readRanges,
	})
	return nil
}

// RollbackToSavepoint membatalkan seluruh tulisan dan pembacaan SSI setelah
// savepoint bernama, lalu mempertahankan savepoint tersebut aktif. Savepoint
// yang dibuat setelahnya dihapus. Nama yang tidak ditemukan menghasilkan
// ErrSavepointNotFound tanpa mengubah transaksi. Kunci yang sudah diperoleh
// tidak dilepas sampai transaksi commit/rollback.
func (t *Txn) RollbackToSavepoint(name string) error {
	if t == nil || t.manager == nil || t.state != stateActive {
		return ErrTxnClosed
	}
	if err := t.checkLimits(); err != nil {
		return err
	}
	idx := t.savepointIndex(name)
	if idx < 0 {
		return ErrSavepointNotFound
	}
	sp := t.savepoints[idx]
	t.writes, t.order = cloneWriteBuffer(sp.writes, sp.order)
	t.writeBytes = sp.writeBytes
	t.readKeys, t.readRanges = cloneReadSet(sp.readKeys, sp.readRanges)
	for i := idx + 1; i < len(t.savepoints); i++ {
		t.savepoints[i] = savepoint{}
	}
	t.savepoints = t.savepoints[:idx+1]
	return nil
}

// ReleaseSavepoint menghapus savepoint bernama beserta seluruh savepoint
// yang dibuat setelahnya tanpa mengubah tulisan atau read set transaksi.
// Perubahan yang dilakukan setelah savepoint tetap dipertahankan. Nama yang
// tidak ditemukan menghasilkan ErrSavepointNotFound.
func (t *Txn) ReleaseSavepoint(name string) error {
	if t == nil || t.manager == nil || t.state != stateActive {
		return ErrTxnClosed
	}
	if err := t.checkLimits(); err != nil {
		return err
	}
	idx := t.savepointIndex(name)
	if idx < 0 {
		return ErrSavepointNotFound
	}
	for i := idx; i < len(t.savepoints); i++ {
		t.savepoints[i] = savepoint{}
	}
	t.savepoints = t.savepoints[:idx]
	return nil
}
