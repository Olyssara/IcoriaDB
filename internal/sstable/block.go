package sstable

import (
	"bytes"
	"encoding/binary"
	"sync"

	"github.com/Olyssara/IcoriaDB/internal/crc32c"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// Data block (ON_DISK_FORMAT §5):
//
//	entry*  restart_offsets(u32 * N)  N(u32)
//	entry: shared(varint) | non_shared(varint) | value_len(varint) |
//	       key_delta | value
//
// restart setiap restartInterval entry dengan shared=0; pencarian biner
// melompat ke restart point tanpa mem-prefiks ulang seluruh blok.
const restartInterval = 16

// blockTrailerSize = compression(1) + crc32c(4).
const blockTrailerSize = 5

// internalTrailerSize panjang akhiran kunci internal: ts_inv(8) + kind(1).
const internalTrailerSize = 9

// compareInternal membandingkan kunci internal menurut user key, lalu
// ts_inv‖kind. Perbandingan byte atas kunci utuh tidak setara: bila satu
// user key adalah awalan user key lain, ts_inv kunci pendek ikut
// dibandingkan dengan isi kunci panjang (ADR-0048). Urutan ini harus sama
// dengan urutan memtable dan merge engine.
func compareInternal(a, b []byte) int {
	if len(a) < internalTrailerSize || len(b) < internalTrailerSize {
		// Bukan kunci internal sah (blok rusak): cukup deterministik.
		return bytes.Compare(a, b)
	}
	ua, ub := len(a)-internalTrailerSize, len(b)-internalTrailerSize
	if c := bytes.Compare(a[:ua], b[:ub]); c != 0 {
		return c
	}
	return bytes.Compare(a[ua:], b[ub:])
}

// blockBuilder membangun satu blok. Tidak thread-safe.
type blockBuilder struct {
	buf        []byte
	restarts   []uint32 // offset restart point dalam payload
	counter    int      // entry sejak restart terakhir
	lastKey    []byte
	entryCount int
	// internalKeys true untuk blok data dan index; blok properti dan
	// metaindex memakai nama biasa yang diurutkan per byte.
	internalKeys bool
}

func (b *blockBuilder) compare(x, y []byte) int {
	if b.internalKeys {
		return compareInternal(x, y)
	}
	return bytes.Compare(x, y)
}

func (b *blockBuilder) reset() {
	b.buf = b.buf[:0]
	b.restarts = b.restarts[:0]
	b.counter = 0
	b.lastKey = b.lastKey[:0]
	b.entryCount = 0
}

// add menambahkan entri; key harus > lastKey. Pemanggil menjamin urutan
// naik lintas blok (builder di-reset antar blok).
func (b *blockBuilder) add(key, value []byte) error {
	if b.entryCount > 0 && b.compare(key, b.lastKey) <= 0 {
		return errs.New("IC1001", "kunci tidak naik", nil)
	}
	shared := 0
	if b.entryCount == 0 {
		// restart[0] selalu 0 (invarian LevelDB): binary search butuh
		// titik awal mencakup entri pertama.
		b.restarts = append(b.restarts, 0)
	} else if b.counter == restartInterval {
		b.restarts = append(b.restarts, uint32(len(b.buf)))
		b.counter = 0
	} else if b.counter > 0 {
		n := len(b.lastKey)
		if len(key) < n {
			n = len(key)
		}
		for shared < n && b.lastKey[shared] == key[shared] {
			shared++
		}
	}
	nonShared := len(key) - shared
	b.buf = binary.AppendUvarint(b.buf, uint64(shared))
	b.buf = binary.AppendUvarint(b.buf, uint64(nonShared))
	b.buf = binary.AppendUvarint(b.buf, uint64(len(value)))
	b.buf = append(b.buf, key[shared:]...)
	b.buf = append(b.buf, value...)
	b.lastKey = append(b.lastKey[:0], key...)
	b.counter++
	b.entryCount++
	return nil
}

// finish menyelesaikan payload block: restart offsets + N. Hasil adalah
// salinan; builder bisa di-reset aman.
func (b *blockBuilder) finish() []byte {
	if len(b.restarts) == 0 {
		b.restarts = append(b.restarts, 0)
	}
	out := make([]byte, len(b.buf), len(b.buf)+4*len(b.restarts)+4)
	copy(out, b.buf)
	for _, r := range b.restarts {
		out = leU32(out, r)
	}
	out = leU32(out, uint32(len(b.restarts)))
	b.reset()
	return out
}

// appendBlock menambahkan trailer (compression none + crc) dan mengembalikan
// blok lengkap siap tulis.
func appendBlock(payload []byte) []byte {
	out := make([]byte, 0, len(payload)+blockTrailerSize)
	out = append(out, payload...)
	out = append(out, compressionNone)
	crc := crc32c.Sum(crc32c.Checksum(payload), []byte{compressionNone})
	out = leU32(out, crc)
	return out
}

// appendBlockWith mengompresi payload (bila efektif) lalu menambahkan trailer.
func appendBlockWith(payload []byte, comp byte) ([]byte, error) {
	body, used, err := compressBlock(payload, comp)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(body)+blockTrailerSize)
	out = append(out, body...)
	out = append(out, used)
	crc := crc32c.Sum(crc32c.Checksum(body), []byte{used})
	out = leU32(out, crc)
	return out, nil
}

// decodeBlock memisahkan payload dari trailer; memvalidasi CRC sebelum
// dekompresi agar input korup tidak diproses decoder.
func decodeBlock(raw []byte) (payload []byte, err error) {
	if len(raw) < blockTrailerSize {
		return nil, errs.New("IC1001", "blok terpendek 5 byte", nil)
	}
	body := raw[:len(raw)-blockTrailerSize]
	comp := raw[len(raw)-blockTrailerSize]
	crc := binary.LittleEndian.Uint32(raw[len(raw)-4:])
	if !validCompression(comp) {
		return nil, errs.New("IC1001", "kompresi tidak dikenal", nil)
	}
	want := crc32c.Sum(crc32c.Checksum(body), raw[len(raw)-blockTrailerSize:len(raw)-4])
	if crc != want {
		return nil, errs.New("IC1001", "CRC blok gagal", nil)
	}
	return decompressBlock(body, comp)
}

// ============================ ITERATOR ==================================

// blockIter membaca satu data block. Satu pemilik, tidak thread-safe.
// Key direkonstruksi dengan double-buffer (key/prevKey) — tanpa alokasi
// per entri setelah warm-up. Value adalah view ke payload.
type blockIter struct {
	payload []byte // tanpa trailer, termasuk tail restart
	restart []byte // mulai array restart
	numRest int

	offset int // offset entry berikutnya setelah posisi saat ini
	key    []byte
	prev   []byte // buffer rekonstruksi key sebelumnya
	val    []byte
	valid  bool
}

// pool iterator: pembuatan per blok cukup sering untuk di-pool.
var iterPool = sync.Pool{New: func() any { return new(blockIter) }}

func newBlockIter(payload []byte) (*blockIter, error) {
	if len(payload) < 8 {
		return nil, errs.New("IC1001", "blok terpendek 8 byte", nil)
	}
	n32 := binary.LittleEndian.Uint32(payload[len(payload)-4:])
	if n32 < 1 || uint64(n32) > uint64((len(payload)-4)/4) {
		return nil, errs.New("IC1001", "jumlah restart tidak valid", nil)
	}
	n := int(n32)
	restartStart := len(payload) - 4 - 4*n
	entryEnd := restartStart
	if entryEnd <= 0 || binary.LittleEndian.Uint32(payload[restartStart:]) != 0 {
		return nil, errs.New("IC1001", "offset restart pertama tidak valid", nil)
	}
	last := uint32(0)
	for i := 0; i < n; i++ {
		off := binary.LittleEndian.Uint32(payload[restartStart+4*i:])
		if uint64(off) >= uint64(entryEnd) || i > 0 && off <= last {
			return nil, errs.New("IC1001", "offset restart tidak naik atau di luar blok", nil)
		}
		last = off
	}
	it := iterPool.Get().(*blockIter)
	it.payload = payload
	it.restart = payload[len(payload)-4-4*n:]
	it.numRest = n
	it.offset = 0
	it.valid = false
	return it, nil
}

func (it *blockIter) release() {
	it.payload = nil
	it.restart = nil
	it.key = it.key[:0]
	it.prev = it.prev[:0]
	it.val = nil
	it.valid = false
	it.offset = 0
	iterPool.Put(it)
}

// decodeEntryAt membaca entry pada off, memakai it.prev sebagai dasar
// rekonstruksi. Hasil di it.key/it.val; mengembalikan offset entry
// berikutnya.
func (it *blockIter) decodeEntryAt(off int) (int, bool) {
	entryEnd := len(it.payload) - 4 - 4*it.numRest // sebelum array restart
	if off < 0 || off >= entryEnd {
		return 0, false
	}
	shared, n1 := binary.Uvarint(it.payload[off:])
	if n1 <= 0 || int(shared) > len(it.prev) {
		return 0, false
	}
	nonShared, n2 := binary.Uvarint(it.payload[off+n1:])
	if n2 <= 0 {
		return 0, false
	}
	vlen, n3 := binary.Uvarint(it.payload[off+n1+n2:])
	if n3 <= 0 {
		return 0, false
	}
	kpos := off + n1 + n2 + n3
	kend := kpos + int(nonShared)
	if kend > entryEnd {
		return 0, false
	}
	vend := kend + int(vlen)
	if vend > entryEnd {
		return 0, false
	}
	need := int(shared) + int(nonShared)
	if cap(it.key) < need {
		it.key = make([]byte, need)
	}
	it.key = it.key[:need]
	copy(it.key, it.prev[:shared]) // prev = key entri sebelumnya
	copy(it.key[shared:], it.payload[kpos:kend])
	it.val = it.payload[kend:vend]
	// simpan key saat ini untuk rekonstruksi entri berikutnya
	if cap(it.prev) < need {
		it.prev = make([]byte, need)
	} else {
		it.prev = it.prev[:need]
	}
	copy(it.prev, it.key)
	return vend, true
}

// seekFirst memposisikan di entri pertama.
func (it *blockIter) seekFirst() bool {
	it.key = it.key[:0]
	it.prev = it.prev[:0]
	next, ok := it.decodeEntryAt(0)
	if !ok {
		return false
	}
	it.offset = next
	it.valid = true
	return true
}

// seekTarget memposisikan di entri pertama dengan key >= target menurut
// compareInternal, jadi hanya untuk blok data dan index; false
// bila semua key < target.
func (it *blockIter) seekTarget(target []byte) bool {
	// restart point terakhir dengan key pertamanya <= target (binary)
	lo, hi := 0, it.numRest-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		roff := int(binary.LittleEndian.Uint32(it.restart[mid*4:]))
		shared, n1 := binary.Uvarint(it.payload[roff:])
		if n1 <= 0 || shared != 0 {
			return false // restart point wajib shared=0
		}
		nonShared, n2 := binary.Uvarint(it.payload[roff+n1:])
		if n2 <= 0 {
			return false
		}
		vlen, n3 := binary.Uvarint(it.payload[roff+n1+n2:])
		if n3 <= 0 {
			return false
		}
		entryEnd := len(it.payload) - 4 - 4*it.numRest
		kpos := roff + n1 + n2 + n3
		vend := kpos + int(nonShared) + int(vlen)
		if vend > entryEnd {
			return false
		}
		k := it.payload[kpos : kpos+int(nonShared)]
		if compareInternal(k, target) <= 0 {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	// linear scan dari restart point lo, rekonstruksi bertahap
	roff := int(binary.LittleEndian.Uint32(it.restart[lo*4:]))
	it.key = it.key[:0]
	it.prev = it.prev[:0]
	for {
		next, ok := it.decodeEntryAt(roff)
		if !ok {
			return false
		}
		if compareInternal(it.key, target) >= 0 {
			it.offset = next
			it.valid = true
			return true
		}
		roff = next
	}
}

// Valid true bila berada di entri.
func (it *blockIter) Valid() bool { return it != nil && it.valid }

// Key kunci internal entri saat ini (view ke buffer iterator; salin bila
// disimpan lintas Next).
func (it *blockIter) Key() []byte { return it.key }

// Value entri saat ini (view ke payload).
func (it *blockIter) Value() []byte { return it.val }

// Next maju satu entri; rekonstruksi memakai key sebelumnya.
func (it *blockIter) Next() bool {
	if !it.valid {
		return false
	}
	next, ok := it.decodeEntryAt(it.offset)
	if !ok {
		it.valid = false
		return false
	}
	it.offset = next
	return true
}
