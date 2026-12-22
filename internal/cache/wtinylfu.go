// Package cache mengimplementasikan block cache W-TinyLFU ter-shard
// dengan anggaran byte keras (docs/STORAGE_ENGINE.md §7).
//
// Seluruh operasi aman lintas goroutine; urutan kunci mengikuti
// Cache.shard[i].mu (rank 8, docs/CONCURRENCY_MODEL.md §4).
// Tidak ada goroutine latar, jam, atau RNG sehingga aman untuk DST.
package cache

import (
	"math/bits"
	"sync"
	"sync/atomic"
)

const (
	defaultShards = 16
	minSketchW    = 64
	maxSketchW    = 1 << 16
	estBlockBytes = 4096
)

const (
	segWindow uint8 = iota
	segProbation
	segProtected
)

// Key identitas satu blok SSTable tanpa alokasi string pada jalur baca.
type Key struct {
	FileID uint64
	Offset uint64
}

// Cache block cache W-TinyLFU berbatas byte.
type Cache struct {
	shards   []shard
	mask     uint64
	maxBytes int64
	used     atomic.Int64
	count    atomic.Int64
	hits     atomic.Int64
	misses   atomic.Int64
}

// New membuat cache dengan 16 shard default. maxBytes <= 0 membuat cache no-op.
func New(maxBytes int64) *Cache {
	return NewWithShards(maxBytes, defaultShards)
}

// NewWithShards membuat cache dengan jumlah shard yang dibulatkan ke bawah
// ke pangkat 2 (minimal 1).
func NewWithShards(maxBytes int64, numShards int) *Cache {
	if maxBytes <= 0 {
		return &Cache{}
	}
	if numShards <= 0 {
		numShards = 1
	}
	n := 1 << (bits.Len(uint(numShards)) - 1)
	if int64(n) > maxBytes {
		n = 1
	}
	perShard := maxBytes / int64(n)
	rem := maxBytes % int64(n)

	shards := make([]shard, n)
	for i := range shards {
		capBytes := perShard
		if int64(i) < rem {
			capBytes++
		}
		shards[i] = newShard(capBytes)
	}
	return &Cache{
		shards:   shards,
		mask:     uint64(n - 1),
		maxBytes: maxBytes,
	}
}

// Get mengembalikan blok tersimpan bila ada. Pemanggil tidak boleh
// memodifikasi slice hasil (shared immutable buffer).
func (c *Cache) Get(key Key) ([]byte, bool) {
	if c.maxBytes <= 0 || len(c.shards) == 0 {
		c.misses.Add(1)
		return nil, false
	}
	h := hashKey(key)
	s := &c.shards[h&c.mask]
	val, ok := s.get(key, h)
	if ok {
		c.hits.Add(1)
	} else {
		c.misses.Add(1)
	}
	return val, ok
}

// Set menyimpan salinan val ke cache. Entri lebih besar dari kapasitas
// satu shard dilewati agar tidak menggusur seluruh isi shard.
func (c *Cache) Set(key Key, val []byte) {
	if c.maxBytes <= 0 || len(c.shards) == 0 {
		return
	}
	h := hashKey(key)
	s := &c.shards[h&c.mask]
	dBytes, dCount := s.set(key, h, val)
	if dBytes != 0 {
		c.used.Add(dBytes)
	}
	if dCount != 0 {
		c.count.Add(dCount)
	}
}

// Hits jumlah pembacaan yang mengenai cache.
func (c *Cache) Hits() int64 { return c.hits.Load() }

// Misses jumlah pembacaan yang tidak ditemukan di cache.
func (c *Cache) Misses() int64 { return c.misses.Load() }

// Bytes total byte value yang sedang tersimpan.
func (c *Cache) Bytes() int64 { return c.used.Load() }

// Len jumlah entri yang sedang tersimpan.
func (c *Cache) Len() int64 { return c.count.Load() }

// MaxBytes anggaran byte maksimum yang dikonfigurasi.
func (c *Cache) MaxBytes() int64 { return c.maxBytes }

type entry struct {
	key  Key
	val  []byte
	seg  uint8
	prev *entry
	next *entry
}

type lruList struct {
	head  *entry
	tail  *entry
	bytes int64
}

func (l *lruList) pushFront(e *entry) {
	e.prev = nil
	e.next = l.head
	if l.head != nil {
		l.head.prev = e
	} else {
		l.tail = e
	}
	l.head = e
	l.bytes += int64(len(e.val))
}

func (l *lruList) remove(e *entry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		l.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		l.tail = e.prev
	}
	e.prev = nil
	e.next = nil
	l.bytes -= int64(len(e.val))
}

func (l *lruList) moveToFront(e *entry) {
	if l.head == e {
		return
	}
	l.remove(e)
	l.pushFront(e)
}

func (l *lruList) popBack() *entry {
	if l.tail == nil {
		return nil
	}
	e := l.tail
	l.remove(e)
	return e
}

type shard struct {
	mu           sync.Mutex
	maxBytes     int64
	windowCap    int64
	mainCap      int64
	protectedCap int64
	items        map[Key]*entry
	window       lruList
	probation    lruList
	protected    lruList
	sketch       cmSketch
}

func newShard(maxBytes int64) shard {
	winCap := maxBytes / 100
	mainCap := maxBytes - winCap
	protCap := (mainCap * 4) / 5
	est := maxBytes / estBlockBytes
	if est < minSketchW {
		est = minSketchW
	}
	if est > maxSketchW {
		est = maxSketchW
	}
	return shard{
		maxBytes:     maxBytes,
		windowCap:    winCap,
		mainCap:      mainCap,
		protectedCap: protCap,
		items:        make(map[Key]*entry),
		sketch:       newCMSketch(int(est)),
	}
}

func (s *shard) totalBytes() int64 {
	return s.window.bytes + s.probation.bytes + s.protected.bytes
}

func (s *shard) mainBytes() int64 {
	return s.probation.bytes + s.protected.bytes
}

func (s *shard) listFor(seg uint8) *lruList {
	switch seg {
	case segWindow:
		return &s.window
	case segProbation:
		return &s.probation
	default:
		return &s.protected
	}
}

func (s *shard) get(key Key, h uint64) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sketch.add(h)
	e, ok := s.items[key]
	if !ok {
		return nil, false
	}
	switch e.seg {
	case segWindow:
		s.window.moveToFront(e)
	case segProtected:
		s.protected.moveToFront(e)
	case segProbation:
		s.probation.remove(e)
		e.seg = segProtected
		s.protected.pushFront(e)
		s.rebalanceProtected()
	}
	return e.val, true
}

func (s *shard) set(key Key, h uint64, val []byte) (dBytes, dCount int64) {
	size := int64(len(val))
	if s.maxBytes <= 0 || size > s.maxBytes {
		return 0, 0
	}
	cp := make([]byte, len(val))
	copy(cp, val)

	s.mu.Lock()
	defer s.mu.Unlock()
	beforeBytes := s.totalBytes()
	beforeCount := int64(len(s.items))
	s.sketch.add(h)

	if e, ok := s.items[key]; ok {
		l := s.listFor(e.seg)
		l.remove(e)
		e.val = cp
		l.pushFront(e)
		if e.seg == segProtected {
			s.rebalanceProtected()
		}
		s.evict()
		return s.totalBytes() - beforeBytes, int64(len(s.items)) - beforeCount
	}

	e := &entry{key: key, val: cp, seg: segWindow}
	s.items[key] = e
	s.window.pushFront(e)
	s.evict()
	return s.totalBytes() - beforeBytes, int64(len(s.items)) - beforeCount
}

func (s *shard) rebalanceProtected() {
	for s.protected.bytes > s.protectedCap && s.protected.tail != nil {
		demoted := s.protected.popBack()
		demoted.seg = segProbation
		s.probation.pushFront(demoted)
	}
}

func (s *shard) evict() {
	for s.window.bytes > s.windowCap && s.window.tail != nil {
		cand := s.window.popBack()
		candSize := int64(len(cand.val))
		if s.mainBytes()+candSize <= s.mainCap {
			cand.seg = segProbation
			s.probation.pushFront(cand)
			continue
		}
		victim := s.probation.tail
		if victim == nil {
			delete(s.items, cand.key)
			continue
		}
		// Admission TinyLFU: kandidat masuk hanya bila frekuensinya melampaui
		// korban tertua di probation agar flood baca-sekali tidak menggusur hot key.
		if s.sketch.estimate(hashKey(cand.key)) > s.sketch.estimate(hashKey(victim.key)) {
			s.probation.remove(victim)
			delete(s.items, victim.key)
			cand.seg = segProbation
			s.probation.pushFront(cand)
		} else {
			delete(s.items, cand.key)
		}
	}
	// Batas keras bila kandidat lebih besar dari korban yang baru digusur.
	for s.totalBytes() > s.maxBytes {
		switch {
		case s.probation.tail != nil:
			delete(s.items, s.probation.popBack().key)
		case s.protected.tail != nil:
			delete(s.items, s.protected.popBack().key)
		case s.window.tail != nil:
			delete(s.items, s.window.popBack().key)
		default:
			return
		}
	}
}

// cmSketch Count-Min Sketch 4 baris x 4 bit (2 counter per byte) dengan
// reset pembagian-2 berkala untuk menjaga adaptivitas terhadap perubahan beban.
type cmSketch struct {
	rows    [4][]byte
	mask    uint64
	ops     int
	resetAt int
}

func newCMSketch(width int) cmSketch {
	w := 1 << (bits.Len(uint(width)) - 1)
	if w < minSketchW {
		w = minSketchW
	}
	half := w / 2
	var s cmSketch
	for i := range s.rows {
		s.rows[i] = make([]byte, half)
	}
	s.mask = uint64(w - 1)
	s.resetAt = w * 10
	return s
}

func (s *cmSketch) add(h uint64) {
	for i := range s.rows {
		idx := mixRow(h, i) & s.mask
		b := &s.rows[i][idx>>1]
		shift := (idx & 1) * 4
		v := (*b >> shift) & 0x0f
		if v < 15 {
			*b = (*b & ^(0x0f << shift)) | ((v + 1) << shift)
		}
	}
	s.ops++
	if s.ops >= s.resetAt {
		for i := range s.rows {
			row := s.rows[i]
			for j := range row {
				row[j] = (row[j] >> 1) & 0x77
			}
		}
		s.ops >>= 1
	}
}

func (s *cmSketch) estimate(h uint64) byte {
	min := byte(15)
	for i := range s.rows {
		idx := mixRow(h, i) & s.mask
		v := (s.rows[i][idx>>1] >> ((idx & 1) * 4)) & 0x0f
		if v < min {
			min = v
		}
	}
	return min
}

func hashKey(k Key) uint64 {
	return mix64(k.FileID ^ (k.Offset*0x9e3779b97f4a7c15 + 0xbf58476d1ce4e5b9))
}

func mixRow(h uint64, row int) uint64 {
	return mix64(h + uint64(row+1)*0x9e3779b97f4a7c15)
}

func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}
