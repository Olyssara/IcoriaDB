package sstable

import (
	"bytes"
	"encoding/binary"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// TableIter iterasi seluruh entri file SST (urut internal key). Satu
// pemilik, tidak thread-safe. Value mengarah ke buffer blok — salin
// bila disimpan lintas Next.
type TableIter struct {
	r   *Reader
	idx *blockIter // iterator index block
	blk *blockIter // iterator blok data aktif
	err error
}

// Iter iterator dari awal file.
func (r *Reader) Iter() (*TableIter, error) {
	idxRaw, err := r.readBlock(r.index)
	if err != nil {
		return nil, err
	}
	idx, err := newBlockIter(idxRaw)
	if err != nil {
		return nil, err
	}
	it := &TableIter{r: r, idx: idx}
	if !idx.seekFirst() {
		idx.release()
		return nil, errs.New("IC1001", "index kosong", nil)
	}
	if !it.bukaBlok(true) {
		idx.release()
		if it.err == nil {
			it.err = errs.New("IC1001", "sst tanpa blok valid", nil)
		}
		return nil, it.err
	}
	return it, nil
}

// Close melepas semua iterator blok.
func (it *TableIter) Close() {
	if it.idx != nil {
		it.idx.release()
		it.idx = nil
	}
	if it.blk != nil {
		it.blk.release()
		it.blk = nil
	}
}

// Err error terakhir (CRC blok gagal, dsb).
func (it *TableIter) Err() error { return it.err }

// clearBlock melepas blok aktif tanpa menyentuh index; dipakai saat
// seek keluar jangkauan agar Valid() tidak memakai blok lama.
func (it *TableIter) clearBlock() {
	if it.blk != nil {
		it.blk.release()
		it.blk = nil
	}
}

// bukaBlok membuka blok data yang dirujuk entri index aktif dan
// memposisikan di awal; error korupsi menghentikan iterasi.
func (it *TableIter) bukaBlok(first bool) bool {
	it.clearBlock()
	if !it.idx.Valid() {
		return false
	}
	h := decodeHandle(it.idx.Value())
	raw, err := it.r.readBlock(h)
	if err != nil {
		it.err = err
		return false
	}
	blk, err := newBlockIter(raw)
	if err != nil {
		it.err = err
		return false
	}
	if first && !blk.seekFirst() {
		it.err = errs.New("IC1001", "blok data tanpa entri", nil)
		blk.release()
		return false
	}
	it.blk = blk
	return true
}

func decodeHandle(v []byte) BlockHandle {
	off, n := binary.Uvarint(v)
	sz, _ := binary.Uvarint(v[n:])
	return BlockHandle{Offset: off, Size: sz}
}

// Valid true bila berada di entri.
func (it *TableIter) Valid() bool { return it != nil && it.blk != nil && it.blk.Valid() }

// Key kunci internal entri saat ini.
func (it *TableIter) Key() []byte { return it.blk.Key() }

// Value entri saat ini.
func (it *TableIter) Value() []byte { return it.blk.Value() }

// Next maju satu entri; pindah blok bila habis.
func (it *TableIter) Next() bool {
	if !it.Valid() {
		return false
	}
	if it.blk.Next() {
		return true
	}
	if it.err != nil {
		return false
	}
	it.idx.Next()
	return it.bukaBlok(true)
}

// Seek memposisikan di entri pertama dengan key >= target.
func (it *TableIter) Seek(target []byte) bool {
	if it.idx == nil || !it.idx.seekTarget(target) {
		it.clearBlock()
		return false
	}
	if !it.bukaBlok(false) {
		return false
	}
	if it.blk.seekTarget(target) {
		return true
	}
	// target > semua key blok ini → blok berikutnya
	it.idx.Next()
	return it.bukaBlok(true)
}

// FirstKey kunci internal pertama file (untuk pemeriksaan overlap L0).
func (r *Reader) FirstKey() ([]byte, error) {
	blk, release, err := r.blokPertama()
	if err != nil {
		return nil, err
	}
	defer release()
	if !blk.seekFirst() {
		return nil, errs.New("IC1001", "blok pertama kosong", nil)
	}
	out := make([]byte, len(blk.Key()))
	copy(out, blk.Key())
	return out, nil
}

// LastKey kunci internal terakhir file.
func (r *Reader) LastKey() ([]byte, error) {
	idxRaw, err := r.readBlock(r.index)
	if err != nil {
		return nil, err
	}
	idx, err := newBlockIter(idxRaw)
	if err != nil {
		return nil, err
	}
	defer idx.release()
	if !idx.seekFirst() {
		return nil, errs.New("IC1001", "index kosong", nil)
	}
	var last BlockHandle
	have := false
	for ; idx.Valid(); idx.Next() {
		last = decodeHandle(idx.Value())
		have = true
	}
	if !have {
		return nil, errs.New("IC1001", "index kosong", nil)
	}
	raw, err := r.readBlock(last)
	if err != nil {
		return nil, err
	}
	blk, err := newBlockIter(raw)
	if err != nil {
		return nil, err
	}
	defer blk.release()
	if !blk.seekFirst() {
		return nil, errs.New("IC1001", "blok terakhir kosong", nil)
	}
	var out []byte
	for {
		out = append(out[:0], blk.Key()...)
		if !blk.Next() {
			break
		}
	}
	return out, nil
}

// Get mencari kunci internal persis (user key ‖ ts_inv ‖ kind).
// Untuk Get versi terbaru satu user key: target = user ‖ nol(8) ‖ 0
// (ts_inv terkecil) lalu ambil entri pertama dengan user key sama.
func (r *Reader) Get(key []byte) (value []byte, found bool, err error) {
	// bloom: false = key pasti tidak ada; hemat baca index+blok
	if r.filter != nil && !r.filter.MayContain(key[:len(key)-9]) {
		return nil, false, nil
	}
	idxRaw, err := r.readBlock(r.index)
	if err != nil {
		return nil, false, err
	}
	idx, err := newBlockIter(idxRaw)
	if err != nil {
		return nil, false, err
	}
	defer idx.release()
	if !idx.seekTarget(key) {
		return nil, false, nil
	}
	h := decodeHandle(idx.Value())
	raw, err := r.readBlock(h)
	if err != nil {
		return nil, false, err
	}
	blk, err := newBlockIter(raw)
	if err != nil {
		return nil, false, err
	}
	defer blk.release()
	if !blk.seekTarget(key) {
		return nil, false, nil
	}
	if bytes.Equal(blk.Key(), key) {
		return blk.Value(), true, nil
	}
	return nil, false, nil
}

// GetVisibleKind versi terbaru kunci user dengan ts <= snapTs (SnapAll =
// semua), mengembalikan nilai mentah dan kind entri (KindValue,
// KindTombstone, atau KindBlobPtr). Kunci internal target =
// user ‖ ^snapTs (BE) ‖ 0x00: entri pertama ≥ target = versi terbaru
// yang terlihat.
func (r *Reader) GetVisibleKind(user []byte, snapTs uint64) (value []byte, kind byte, found bool, err error) {
	// bloom hanya tahu user key
	if r.filter != nil && !r.filter.MayContain(user) {
		return nil, 0, false, nil
	}
	target := make([]byte, 0, len(user)+9)
	target = append(target, user...)
	var tr [8]byte
	tr[0] = byte(^snapTs >> 56)
	tr[1] = byte(^snapTs >> 48)
	tr[2] = byte(^snapTs >> 40)
	tr[3] = byte(^snapTs >> 32)
	tr[4] = byte(^snapTs >> 24)
	tr[5] = byte(^snapTs >> 16)
	tr[6] = byte(^snapTs >> 8)
	tr[7] = byte(^snapTs)
	target = append(target, tr[:]...)
	target = append(target, 0)

	idxRaw, err := r.readBlock(r.index)
	if err != nil {
		return nil, 0, false, err
	}
	idx, err := newBlockIter(idxRaw)
	if err != nil {
		return nil, 0, false, err
	}
	defer idx.release()
	if !idx.seekTarget(target) {
		return nil, 0, false, nil
	}
	h := decodeHandle(idx.Value())
	raw, err := r.readBlock(h)
	if err != nil {
		return nil, 0, false, err
	}
	blk, err := newBlockIter(raw)
	if err != nil {
		return nil, 0, false, err
	}
	defer blk.release()
	if !blk.seekTarget(target) {
		return nil, 0, false, nil
	}
	ik := blk.Key()
	if len(ik) < 9 || !bytes.Equal(ik[:len(ik)-9], user) {
		return nil, 0, false, nil
	}
	kind = ik[len(ik)-1]
	switch kind {
	case KindValue, KindTombstone, KindBlobPtr:
		return blk.Value(), kind, true, nil
	default:
		return nil, 0, false, errs.New("IC1001", "kind entri SST tidak dikenal", nil)
	}
}

// GetVisible versi terbaru kunci user dengan ts <= snapTs ( SnapAll =
// semua). found=true dengan kind tombstone ditandai lewat tombstone=true.
// Untuk nilai blob mentah gunakan GetVisibleKind.
func (r *Reader) GetVisible(user []byte, snapTs uint64) (value []byte, tombstone, found bool, err error) {
	value, kind, found, err := r.GetVisibleKind(user, snapTs)
	if err != nil || !found {
		return nil, false, false, err
	}
	if kind == KindTombstone {
		return nil, true, true, nil
	}
	return value, false, true, nil
}

// blokPertama membuka blok data pertama.
func (r *Reader) blokPertama() (*blockIter, func(), error) {
	idxRaw, err := r.readBlock(r.index)
	if err != nil {
		return nil, nil, err
	}
	idx, err := newBlockIter(idxRaw)
	if err != nil {
		return nil, nil, err
	}
	defer idx.release()
	if !idx.seekFirst() {
		return nil, nil, errs.New("IC1001", "index kosong", nil)
	}
	h := decodeHandle(idx.Value())
	raw, err := r.readBlock(h)
	if err != nil {
		return nil, nil, err
	}
	blk, err := newBlockIter(raw)
	if err != nil {
		return nil, nil, err
	}
	return blk, blk.release, nil
}
