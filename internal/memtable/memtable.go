// Package memtable mengimplementasikan skiplist berbasis arena
// (docs/STORAGE_ENGINE.md §2): tanpa pointer Go per entri (indeks int32),
// ringan bagi GC. Pembaca memakai RLock sehingga tidak saling memblokir;
// penulis tunggal (jalur commit) memegang Lock.
//
// Entri memakai kunci internal: user key + trailer uint64. Urutan
// comparator: user key naik (memcmp), lalu trailer naik. Dengan trailer =
// ^commit_ts (docs/DATA_ENCODING.md §1), versi terbaru satu user key
// mendahului versi lama.
//
// ponytail: RWMutex, bukan skiplist lockfree ala LevelDB. Ceiling:
// kontensi tulis pada banyak core; upgrade saat benchmark menuntut.
// Semantik tidak berubah.
package memtable

import (
	"bytes"
	"sync"
	"sync/atomic"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

const (
	maxLevel = 12 // median 2^12 entri: cukup untuk memtable 16 MB
	// arenaChunk ukuran blok alokasi key/value.
	arenaChunk = 64 << 10
)

// node header skiplist: fixed-size, tanpa pointer ke heap lain.
type node struct {
	keyOff   int32 // offset key di chunk keyChunk
	keyLen   int32
	valOff   int32 // offset value di chunk valChunk (tak berarti bila tombstone)
	valLen   int32 // 0 = tombstone
	trailer  uint64
	next     [maxLevel]int32 // indeks node berikut per level (nilIdx = habis)
	keyChunk int32
	valChunk int32
}

// nilIdx indeks sentinel "tidak ada node".
const nilIdx = int32(-1)

// Memtable skiplist arena. Konkurensi: banyak pembaca + penulis tunggal.
type Memtable struct {
	mu sync.RWMutex

	// data arena: dua array chunk append-only (indeks stabil setelah
	// append, tidak pernah disusun ulang).
	keyChunks [][]byte
	valChunks [][]byte
	keyCurOff int
	valCurOff int

	nodes []node // slab node; node 0 = head sentinel

	// headNext[l] = node pertama di level l; tinggi efektif dibatasi height.
	headNext [maxLevel]int32
	height   int32

	rnd env.Rand

	// size total byte data+overhead; atomic agar scheduler flush bisa
	// memantau tanpa lock (docs/CONCURRENCY_MODEL.md §5).
	size atomic.Int64
}

// New memtable kosong. rnd untuk tinggi node (deterministik pada
// simulasi); nil = env.NewRand(1).
func New(rnd env.Rand) *Memtable {
	if rnd == nil {
		rnd = env.NewRand(1)
	}
	m := &Memtable{rnd: rnd, height: 1}
	m.nodes = append(m.nodes, node{keyOff: -1}) // head
	for l := range m.headNext {
		m.headNext[l] = nilIdx
	}
	return m
}

// allocData mengalokasikan n byte di arena, mengembalikan (chunk, off).
func (m *Memtable) allocData(chunks *[][]byte, curOff *int, n int) (int32, int32, error) {
	if n < 0 {
		return 0, 0, errs.New("IC1002", "alokasi negatif", nil)
	}
	if n > arenaChunk {
		*chunks = append(*chunks, make([]byte, n))
		*curOff = n // chunk big dianggap penuh: alokasi berikutnya chunk baru
		return int32(len(*chunks) - 1), 0, nil
	}
	if len(*chunks) == 0 || *curOff+n > arenaChunk {
		*chunks = append(*chunks, make([]byte, arenaChunk))
		*curOff = 0
	}
	c := int32(len(*chunks) - 1)
	o := int32(*curOff)
	*curOff += n
	return c, o, nil
}

// writeData menyalin p ke posisi (chunk, off) di chunks.
func writeData(chunks [][]byte, chunk, off int32, p []byte) {
	copy(chunks[chunk][off:], p)
}

// loadData mengembalikan view byte dari (chunk, off, len).
func loadData(chunks [][]byte, chunk, off, l int32) []byte {
	return chunks[chunk][off : off+l]
}

// sizeOf menambahkan hitungan ukuran.
func (m *Memtable) addSize(n int64) { m.size.Add(n) }

// Add menyimpan entri (key, trailer) → value. value nil/kosong = tombstone.
// key tidak boleh berisi kunci internal yang memuat trailer — pemanggil
// di engine menyusun user key lewat codec; memtable hanya menyimpan apa
// yang diberikan.
func (m *Memtable) Add(key []byte, trailer uint64, value []byte) error {
	if len(key) == 0 {
		return errs.New("IC1002", "key kosong", nil)
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	kc, ko, err := m.allocData(&m.keyChunks, &m.keyCurOff, len(key))
	if err != nil {
		return err
	}
	writeData(m.keyChunks, kc, ko, key)
	var vc, vo int32
	if len(value) > 0 {
		vc, vo, err = m.allocData(&m.valChunks, &m.valCurOff, len(value))
		if err != nil {
			return err
		}
		writeData(m.valChunks, vc, vo, value)
	}

	// pilih tinggi: 1/2 per level tambahan, batas maxLevel
	h := int32(1)
	for h < maxLevel && m.rnd.Intn(2) == 0 {
		h++
	}
	if h > m.height {
		m.height = h
	}

	idx := int32(len(m.nodes))
	m.nodes = append(m.nodes, node{
		keyOff: ko, keyLen: int32(len(key)),
		valOff: vo, valLen: int32(len(value)),
		trailer:  trailer,
		keyChunk: kc, valChunk: vc,
	})
	// zero-value next = 0 (head); semua level harus nilIdx dulu
	nn := &m.nodes[idx]
	for l := range nn.next {
		nn.next[l] = nilIdx
	}

	// link: cari posisi per level dari atas; prev dibawa turun ke semua
	// level (agar O(log n)), link hanya pada level < h.
	prev := int32(0)
	for l := int(m.height) - 1; l >= 0; l-- {
		for {
			nx := m.nextOf(prev, l)
			if nx == nilIdx {
				break
			}
			if m.cmpIdx(nx, key, trailer) >= 0 {
				break
			}
			prev = nx
		}
		if l < int(h) {
			m.setNext(idx, l, m.nextOf(prev, l))
			m.setNext(prev, l, idx)
		}
	}
	m.addSize(int64(len(key) + len(value) + 8 /*trailer*/ + 32 /*header*/))
	return nil
}

// nextOf membaca pointer next level l node i (head termasuk).
func (m *Memtable) nextOf(i int32, l int) int32 {
	if i == 0 {
		return m.headNext[l]
	}
	return m.nodes[i].next[l]
}

// setNext menulis pointer next level l node i.
func (m *Memtable) setNext(i int32, l int, v int32) {
	if i == 0 {
		m.headNext[l] = v
		return
	}
	m.nodes[i].next[l] = v
}

// cmpIdx membandingkan node idx dengan (key, trailer) kandidat.
// hasil <0 / =0 / >0.
func (m *Memtable) cmpIdx(idx int32, key []byte, trailer uint64) int {
	n := &m.nodes[idx]
	k := loadData(m.keyChunks, n.keyChunk, n.keyOff, n.keyLen)
	if c := bytes.Compare(k, key); c != 0 {
		return c
	}
	switch {
	case n.trailer < trailer:
		return -1
	case n.trailer > trailer:
		return 1
	}
	return 0
}

// Get mengembalikan value versi terbaru dari key (trailer terkecil =
// ^ts terbesar). Tombstone dikembalikan sebagai found=true, value=nil.
func (m *Memtable) Get(key []byte) (value []byte, found bool) {
	return m.GetFrom(key, 0)
}

// GetFrom seperti Get, tetapi hanya mempertimbangkan versi dengan trailer
// >= minTrailer. Pembacaan snapshot memakai ^snapTs agar commit setelah
// titik potong tidak terlihat.
func (m *Memtable) GetFrom(key []byte, minTrailer uint64) (value []byte, found bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	// cari node pertama >= (key, minTrailer)
	prev := int32(0)
	for l := int(m.height) - 1; l >= 0; l-- {
		for {
			nx := m.nextOf(prev, l)
			if nx == nilIdx {
				break
			}
			if m.cmpIdx(nx, key, minTrailer) >= 0 {
				break
			}
			prev = nx
		}
	}
	nx := m.nextOf(prev, 0)
	if nx == nilIdx || m.cmpUser(nx, key) != 0 {
		return nil, false
	}
	n := &m.nodes[nx]
	if n.valLen == 0 {
		return nil, true // tombstone
	}
	v := loadData(m.valChunks, n.valChunk, n.valOff, n.valLen)
	out := make([]byte, len(v))
	copy(out, v) // salin: arena bisa tumbuh (slice besar direferensi balik)
	return out, true
}

// cmpUser membandingkan hanya user key node idx dengan key.
func (m *Memtable) cmpUser(idx int32, key []byte) int {
	n := &m.nodes[idx]
	k := loadData(m.keyChunks, n.keyChunk, n.keyOff, n.keyLen)
	return bytes.Compare(k, key)
}

// Size memperkirakan ukuran data yang dipegang.
func (m *Memtable) Size() int64 { return m.size.Load() }

// Empty melapor tanpa entri.
func (m *Memtable) Empty() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.headNext[0] == nilIdx
}

// ============================ ITERATOR ==================================

// Iterator maju di atas semua entri urut kunci internal. Satu pemilik;
// tidak aman lintas goroutine (docs/EMBEDDED_API.md).
type Iterator struct {
	m    *Memtable
	cur  int32
	last bool
}

// Iter iterator dari awal.
func (m *Memtable) Iter() *Iterator {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return &Iterator{m: m, cur: m.headNext[0]}
}

// IterFrom iterator yang diposisikan pada user key pertama >= key.
func (m *Memtable) IterFrom(key []byte) *Iterator {
	it := &Iterator{m: m}
	it.SeekGE(key)
	return it
}

// Valid true bila masih ada entri.
func (it *Iterator) Valid() bool { return it != nil && it.cur != nilIdx && !it.last }

// SeekGE memposisikan ke entri pertama dengan user key >= key (versi
// terbaru kunci itu lebih dulu karena trailer menaik). Key nil = awal.
func (it *Iterator) SeekGE(key []byte) bool {
	if it == nil || it.m == nil {
		return false
	}
	it.m.mu.RLock()
	defer it.m.mu.RUnlock()
	// Cari batas bawah user key di semua level; berhenti pada node
	// pertama dengan user >= key agar semua versi kunci itu tercakup.
	prev := int32(0)
	for l := int(it.m.height) - 1; l >= 0; l-- {
		for {
			nx := it.m.nextOf(prev, l)
			if nx == nilIdx || it.m.cmpUser(nx, key) >= 0 {
				break
			}
			prev = nx
		}
	}
	it.cur = it.m.nextOf(prev, 0)
	if it.cur == nilIdx {
		it.last = true
		return false
	}
	it.last = false
	return true
}

// Next maju satu.
func (it *Iterator) Next() {
	if !it.Valid() {
		return
	}
	it.m.mu.RLock()
	it.cur = it.m.nextOf(it.cur, 0)
	it.m.mu.RUnlock()
	if it.cur == nilIdx {
		it.last = true
	}
}

// Key user key entri saat ini.
func (it *Iterator) Key() []byte {
	if !it.Valid() {
		return nil
	}
	it.m.mu.RLock()
	defer it.m.mu.RUnlock()
	n := &it.m.nodes[it.cur]
	k := loadData(it.m.keyChunks, n.keyChunk, n.keyOff, n.keyLen)
	out := make([]byte, len(k))
	copy(out, k)
	return out
}

// Trailer entri saat ini.
func (it *Iterator) Trailer() uint64 {
	if !it.Valid() {
		return 0
	}
	it.m.mu.RLock()
	defer it.m.mu.RUnlock()
	return it.m.nodes[it.cur].trailer
}

// Value entri saat ini; nil = tombstone.
func (it *Iterator) Value() []byte {
	if !it.Valid() {
		return nil
	}
	it.m.mu.RLock()
	defer it.m.mu.RUnlock()
	n := &it.m.nodes[it.cur]
	if n.valLen == 0 {
		return nil
	}
	v := loadData(it.m.valChunks, n.valChunk, n.valOff, n.valLen)
	out := make([]byte, len(v))
	copy(out, v)
	return out
}
