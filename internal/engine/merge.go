package engine

import (
	"bytes"
	"container/heap"

	blockcache "github.com/Olyssara/IcoriaDB/internal/cache"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/memtable"
	"github.com/Olyssara/IcoriaDB/internal/sstable"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// Kunci internal ternormalisasi untuk iterasi gabungan: user key +
// trailer (^ts) + kind. Urutan comparator: user key naik (memcmp), lalu
// trailer naik (= ts menurun, versi terbaru dulu), lalu kind naik.
type InternalKey struct {
	User    []byte
	Trailer uint64 // ^commit_ts (DATA_ENCODING §1)
	Kind    byte   // 1=value 2=tombstone 3=blob pointer
}

// SnapAll snapshot "semua versi": setiap entri terlihat.
const SnapAll = ^uint64(0)

// compareInternal urutan kunci internal lintas sumber.
func compareInternal(a, b InternalKey) int {
	if c := bytes.Compare(a.User, b.User); c != 0 {
		return c
	}
	switch {
	case a.Trailer < b.Trailer:
		return -1
	case a.Trailer > b.Trailer:
		return 1
	}
	switch {
	case a.Kind < b.Kind:
		return -1
	case a.Kind > b.Kind:
		return 1
	}
	return 0
}

// mergeSource satu sumber terurut kunci internal. Implementasi:
// memSource (memtable) dan sstSource (SST). Nilai kembali hanya sah
// sampai Next berikutnya.
type mergeSource interface {
	Valid() bool
	Entry() (InternalKey, []byte)
	Next()
	// SeekGE memposisikan ke entri pertama dengan user key >= key.
	// Mengembalikan false bila sumber habis; sumber dapat di-seek ulang.
	SeekGE(key []byte) bool
	// Close melepas sumber daya (blok, reader).
	Close()
	Err() error
}

// observedSource membungkus sumber dan mengamati setiap entri mentah yang
// dimuat (termasuk versi yang nanti dilewati MergeIter). Dipakai compaction
// untuk mengumpulkan blob yang dirujuk input.
type observedSource struct {
	mergeSource
	onEntry func(InternalKey, []byte)
}

func (s *observedSource) Entry() (InternalKey, []byte) {
	ik, val := s.mergeSource.Entry()
	s.onEntry(ik, val)
	return ik, val
}

// memSource adapter memtable.
type memSource struct {
	it *memtable.Iterator
}

func (s *memSource) Valid() bool { return s.it.Valid() }

func (s *memSource) Entry() (InternalKey, []byte) {
	v := s.it.Value()
	kind := byte(1)
	if v == nil {
		kind = 2
	}
	return InternalKey{User: s.it.Key(), Trailer: s.it.Trailer(), Kind: kind}, v
}

func (s *memSource) Next()                { s.it.Next() }
func (s *memSource) SeekGE(k []byte) bool { return s.it.SeekGE(k) }
func (s *memSource) Close()               {}
func (s *memSource) Err() error {
	return nil // memtable tidak punya jalur error
}

// sstSource adapter SST; memegang reader agar blok tetap hidup.
type sstSource struct {
	r             *sstable.Reader
	it            *sstable.TableIter
	releaseReader func()
	seekBuf       []byte
}

func openSSTSource(fs vfs.FS, meta manifest.FileMeta, keyring *crypto.Keyring, caches ...*blockcache.Cache) (*sstSource, error) {
	r, err := sstable.OpenReader(fs, sstName(meta.FileID), keyring)
	if err != nil {
		return nil, err
	}
	if len(caches) > 1 {
		_ = r.Close()
		return nil, errs.New("IC1001", "maksimal satu block cache", nil)
	}
	if len(caches) == 1 {
		r.SetBlockCache(caches[0], meta.FileID)
	}
	it, err := r.Iter()
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	return &sstSource{r: r, it: it}, nil
}

func (s *sstSource) Valid() bool { return s.it.Valid() }

func (s *sstSource) Entry() (InternalKey, []byte) {
	ik := s.it.Key()
	if len(ik) < 9 {
		// tidak sah — dilaporkan lewat Err agar Next berhenti; kind 0
		// memaksa entri ini tersortir dan ditolak pemakai
		return InternalKey{Kind: 0}, nil
	}
	// trailer ditulis big-endian oleh flush (lihat writeSST)
	return InternalKey{
		User: ik[:len(ik)-9],
		Trailer: uint64(ik[len(ik)-9])<<56 | uint64(ik[len(ik)-8])<<48 |
			uint64(ik[len(ik)-7])<<40 | uint64(ik[len(ik)-6])<<32 |
			uint64(ik[len(ik)-5])<<24 | uint64(ik[len(ik)-4])<<16 |
			uint64(ik[len(ik)-3])<<8 | uint64(ik[len(ik)-2]),
		Kind: ik[len(ik)-1],
	}, s.it.Value()
}

func (s *sstSource) Next() { s.it.Next() }

// SeekGE memakai target internal minimal user‖0…0 agar semua versi user
// kunci yang sama ikut terambil dari versi terbaru.
func (s *sstSource) SeekGE(user []byte) bool {
	s.seekBuf = append(s.seekBuf[:0], user...)
	var zero [9]byte
	s.seekBuf = append(s.seekBuf, zero[:]...)
	return s.it.Seek(s.seekBuf)
}

// openCachedSSTSource membuka adapter SST dengan reader pinjaman cache
// engine; Close melepas pin tanpa menutup reader yang masih dipakai.
func openCachedSSTSource(readers *readerCache, meta manifest.FileMeta) (*sstSource, error) {
	r, release, err := readers.acquire(meta.FileID)
	if err != nil {
		return nil, err
	}
	it, err := r.Iter()
	if err != nil {
		release()
		return nil, err
	}
	return &sstSource{r: r, it: it, releaseReader: release}, nil
}

func (s *sstSource) Close() {
	if s.it != nil {
		s.it.Close()
		s.it = nil
	}
	if s.releaseReader != nil {
		s.releaseReader()
		s.releaseReader = nil
		return
	}
	if s.r != nil {
		_ = s.r.Close()
		s.r = nil
	}
}

func (s *sstSource) Err() error { return s.it.Err() }

// mergeCursor item heap.
type mergeCursor struct {
	src  mergeSource
	ikey InternalKey
	val  []byte
}

type cursorHeap []*mergeCursor

func (h cursorHeap) Len() int           { return len(h) }
func (h cursorHeap) Less(i, j int) bool { return compareInternal(h[i].ikey, h[j].ikey) < 0 }
func (h cursorHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *cursorHeap) Push(x any)        { *h = append(*h, x.(*mergeCursor)) }
func (h *cursorHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	*h = old[:n-1]
	return it
}

// MergeIter iterasi gabungan seluruh sumber (memtable + SST versi)
// urut kunci internal: untuk satu user key, versi terbaru ≤ snapshot
// mendahului; setelah satu entri terlihat dipancarkan, sisa versi lebih
// tua kunci itu dilewati. First dan SeekGE dapat dipanggil ulang; sumber
// tetap terbuka sampai Close. Satu pemilik, bukan thread-safe.
type MergeIter struct {
	h       cursorHeap
	sources []mergeSource // semua sumber hidup hingga Close (bisa di-seek ulang)
	snapTr  uint64        // ^snapTs; entri trailer < snapTr = tersembunyi
	hideDel bool
	bounds  struct {
		lower []byte // nil = tanpa batas bawah
		upper []byte // nil = tanpa batas atas
	}
	cur     *mergeCursor // entri saat ini (dipancarkan)
	last    []byte       // user key terakhir yang dipancarkan/ditolak
	haveCur bool
	err     error
	blobs   *blobResolver
}

// Merge membuka iterator gabungan di atas memtable-memtable (boleh
// kosong) dan seluruh file SST versi. snapTs = HLC snapshot (SnapAll =
// semua). Reader SST ditahan sampai Close.
func Merge(fs vfs.FS, v *manifest.Version, mts []*memtable.Memtable, snapTs uint64, hideTombstones bool, keyrings ...*crypto.Keyring) (*MergeIter, error) {
	if len(keyrings) > 1 {
		return nil, errs.New("IC1001", "maksimal satu keyring", nil)
	}
	var keyring *crypto.Keyring
	if len(keyrings) == 1 {
		keyring = keyrings[0]
	}
	return mergeWithCache(fs, v, mts, snapTs, hideTombstones, keyring, nil, nil)
}

func mergeWithCache(fs vfs.FS, v *manifest.Version, mts []*memtable.Memtable, snapTs uint64, hideTombstones bool, keyring *crypto.Keyring, cache *blockcache.Cache, readers *readerCache) (*MergeIter, error) {
	var srcs []mergeSource
	for _, mt := range mts {
		if mt != nil && !mt.Empty() {
			srcs = append(srcs, &memSource{it: mt.Iter()})
		}
	}
	for lvl := range v.Files {
		for i := range v.Files[lvl] {
			meta := v.Files[lvl][i]
			var (
				s   *sstSource
				err error
			)
			if readers != nil {
				s, err = openCachedSSTSource(readers, meta)
			} else {
				s, err = openSSTSource(fs, meta, keyring, cache)
			}
			if err != nil {
				for _, x := range srcs {
					x.Close()
				}
				return nil, errs.Wrap(err, "IC1001", "buka sst untuk merge")
			}
			srcs = append(srcs, s)
		}
	}
	return mergeFromSourcesWithBlobs(srcs, snapTs, hideTombstones, newBlobResolver(fs, v.Blobs, keyring))
}

// mergeFromSources menggabungkan sumber-sumber terbuka tanpa resolusi blob
// (dipakai pengujian unit yang tidak memakai value separation).
func mergeFromSources(srcs []mergeSource, snapTs uint64, hideTombstones bool) (*MergeIter, error) {
	return mergeFromSourcesWithBlobs(srcs, snapTs, hideTombstones, nil)
}

// mergeFromSourcesWithBlobs menggabungkan sumber-sumber terbuka; kepemilikan
// berpindah — Close iterator menutup seluruh sumber dan resolver blob
// (termasuk saat gagal pembangunan heap).
func mergeFromSourcesWithBlobs(srcs []mergeSource, snapTs uint64, hideTombstones bool, resolver *blobResolver) (*MergeIter, error) {
	m := &MergeIter{
		snapTr:  ^snapTs,
		hideDel: hideTombstones,
		blobs:   resolver,
	}
	m.h = make(cursorHeap, 0, len(srcs))
	m.sources = make([]mergeSource, 0, len(srcs))
	for _, s := range srcs {
		if !s.Valid() {
			s.Close()
			continue
		}
		m.sources = append(m.sources, s)
		c := &mergeCursor{src: s}
		c.ikey, c.val = s.Entry()
		m.h = append(m.h, c)
	}
	heap.Init(&m.h)
	return m, nil
}

// Valid true bila ada entri terlihat.
func (m *MergeIter) Valid() bool { return m != nil && m.haveCur }

// dalam rentang bounds; dipanggil pada kandidat sebelum dipancarkan.
func (m *MergeIter) inBounds(user []byte) bool {
	if m.bounds.lower != nil && bytes.Compare(user, m.bounds.lower) < 0 {
		return false
	}
	if m.bounds.upper != nil && bytes.Compare(user, m.bounds.upper) >= 0 {
		return false
	}
	return true
}

// Key kunci internal entri saat ini; Value nil = tombstone.
func (m *MergeIter) Key() InternalKey { return m.cur.ikey }
func (m *MergeIter) Value() []byte    { return m.cur.val }

// Err error sumber (SST korup); dipanggil setelah Valid() false.
func (m *MergeIter) Err() error { return m.err }

// Next maju ke entri terlihat berikutnya.
//
// Urutan kerja per pop: inspeksi entri yang baru di-pop (bytanya masih
// sah), baru majukan sumbernya — entri yang dipancarkan disalin karena
// buffer blok sumber bisa ditimpa oleh kemajuan berikutnya.
func (m *MergeIter) Next() {
	m.haveCur = false
	for len(m.h) > 0 {
		c := heap.Pop(&m.h).(*mergeCursor)
		ik, val := c.ikey, c.val

		switch ik.Kind {
		case sstable.KindValue, sstable.KindTombstone, sstable.KindBlobPtr:
		default:
			m.err = errs.New("IC1001", "kunci internal SST tidak sah", nil)
			return
		}
		// snapshot: ts > snap (trailer < ^snap) tersembunyi; versi lebih
		// tua kunci yang sama bisa saja masih terlihat — jangan tandai
		if ik.Trailer < m.snapTr {
			m.advance(c)
			continue
		}
		// versi lebih tua dari kunci yang sudah dipancarkan: lewati
		if m.haveLast(ik.User) {
			m.advance(c)
			continue
		}
		// di luar bounds: perlakukan sebagai terkonsumsi agar sisa
		// versinya juga terlewati (lower < semua versi kunci itu di
		// bawahnya — cukup cek sekali per kunci)
		if m.bounds.upper != nil && bytes.Compare(ik.User, m.bounds.upper) >= 0 {
			// kunci minimum heap sudah melewati batas atas; seluruh sisa
			// sumber juga di luar rentang, jadi berhenti tanpa memindai.
			m.h = m.h[:0]
			return
		}
		if !m.inBounds(ik.User) {
			m.setLast(ik.User)
			m.advance(c)
			continue
		}
		if ik.Kind == 2 && m.hideDel {
			// tombstone disembunyikan: tetap tandai kunci terkonsumsi
			// agar versi lebih tua dari level bawah tidak bocor
			m.setLast(ik.User)
			m.advance(c)
			continue
		}
		// Resolve nilai blob sebelum dipancarkan; nilai yang terlihat oleh
		// pemanggil selalu berupa nilai penuh dengan kind VALUE.
		kind := ik.Kind
		if kind == sstable.KindBlobPtr {
			if m.blobs == nil {
				m.err = errs.New("IC1001", "pointer blob tanpa resolver", nil)
				return
			}
			resolved, rerr := m.blobs.Resolve(ik.User, val)
			if rerr != nil {
				m.err = rerr
				return
			}
			val = resolved
			kind = sstable.KindValue
		}
		// pancarkan: salin user+value sebelum sumber maju
		user := append([]byte(nil), ik.User...)
		m.cur = &mergeCursor{
			ikey: InternalKey{User: user, Trailer: ik.Trailer, Kind: kind},
			val:  append([]byte(nil), val...),
		}
		m.setLast(ik.User)
		m.advance(c)
		m.haveCur = true
		return
	}
}

// advance memajukan satu kursor: Next sumber, muat ulang entri, dan
// kembalikan ke heap bila masih hidup. Sumber yang habis tidak ditutup
// karena SeekGE/First dapat memposisikannya kembali; Close menutup semua.
func (m *MergeIter) advance(c *mergeCursor) {
	if !c.src.Valid() {
		if e := c.src.Err(); e != nil && m.err == nil {
			m.err = e
		}
		return
	}
	c.src.Next()
	if c.src.Valid() {
		c.ikey, c.val = c.src.Entry()
		heap.Push(&m.h, c)
		return
	}
	if e := c.src.Err(); e != nil && m.err == nil {
		m.err = e
	}
}

func (m *MergeIter) haveLast(user []byte) bool {
	return m.last != nil && bytes.Equal(m.last, user)
}

func (m *MergeIter) setLast(user []byte) {
	if cap(m.last) < len(user) {
		m.last = make([]byte, len(user))
	} else {
		m.last = m.last[:len(user)]
	}
	copy(m.last, user)
}

// First memposisikan ke entri pertama (dapat dipanggil ulang).
func (m *MergeIter) First() { m.SeekGE(nil) }

// SeekGE memposisikan ke entri pertama dengan user key >= key. Batas
// bawah iterator tetap dihormati; key nil berarti awal. Mengembalikan
// true bila ada entri terlihat.
func (m *MergeIter) SeekGE(key []byte) bool {
	m.haveCur = false
	m.cur = nil
	m.err = nil
	m.last = m.last[:0]
	m.h = m.h[:0]
	for _, s := range m.sources {
		if s.SeekGE(key) {
			c := &mergeCursor{src: s}
			c.ikey, c.val = s.Entry()
			m.h = append(m.h, c)
			continue
		}
		if e := s.Err(); e != nil && m.err == nil {
			m.err = e
		}
	}
	heap.Init(&m.h)
	m.Next()
	return m.Valid()
}

// Close menutup semua sumber dan resolver blob.
func (m *MergeIter) Close() {
	for _, s := range m.sources {
		s.Close()
	}
	if m.blobs != nil {
		m.blobs.Close()
		m.blobs = nil
	}
	m.sources = nil
	m.h = nil
	m.cur = nil
}
