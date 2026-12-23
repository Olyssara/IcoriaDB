package engine

import (
	"sync"

	blockcache "github.com/Olyssara/IcoriaDB/internal/cache"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/sstable"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// defaultCachedReaders membatasi jumlah reader SST idle yang ditahan.
// Reader aktif (sedang dipakai Get/iterator) tidak dihitung terhadap batas
// ini sampai dilepas; berkas yang sudah tidak dirujuk versi akan keluar
// lewat eviksi LRU atau Close engine.
const defaultCachedReaders = 64

// cachedReader satu entri reader SST yang dipakai bersama.
type cachedReader struct {
	id   uint64
	r    *sstable.Reader
	refs int
	used uint64
	dead bool
}

// readerCache menyimpan sstable.Reader per FileID agar Get dan iterator
// tidak membuka file + memvalidasi CRC seluruh isi pada setiap operasi.
// Reader sstable.Reader thread-safe setelah konstruksi; refcount menunda
// penutupan handle selama masih ada pemakai.
type readerCache struct {
	fs         vfs.FS
	keyring    *crypto.Keyring
	blockCache *blockcache.Cache
	maxEntries int

	mu      sync.Mutex
	entries map[uint64]*cachedReader
	seq     uint64
	opens   int
	closed  bool
}

func newReaderCache(fs vfs.FS, keyring *crypto.Keyring, cache *blockcache.Cache, maxEntries int) *readerCache {
	if maxEntries <= 0 {
		maxEntries = defaultCachedReaders
	}
	return &readerCache{
		fs:         fs,
		keyring:    keyring,
		blockCache: cache,
		maxEntries: maxEntries,
		entries:    make(map[uint64]*cachedReader),
	}
}

// acquire meminjam reader untuk FileID; release wajib dipanggil setelah
// selesai. Bila cache sudah ditutup (mis. iterator snapshot dibuka setelah
// Engine.Close), reader dibuka tanpa cache dan ditutup saat release.
func (c *readerCache) acquire(id uint64) (*sstable.Reader, func(), error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return c.openUncached(id)
	}
	if e := c.entries[id]; e != nil && !e.dead {
		e.refs++
		c.seq++
		e.used = c.seq
		r := e.r
		c.mu.Unlock()
		return r, func() { c.release(e) }, nil
	}
	c.mu.Unlock()

	r, err := c.open(id)
	if err != nil {
		return nil, nil, err
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		// Kembalikan reader yang sudah terbuka tanpa menyimpannya; tetap
		// bisa dipakai pemanggil yang sudah memegang pin versi.
		return r, func() { _ = r.Close() }, nil
	}
	if e := c.entries[id]; e != nil && !e.dead {
		e.refs++
		c.seq++
		e.used = c.seq
		existing := e.r
		c.mu.Unlock()
		_ = r.Close()
		return existing, func() { c.release(e) }, nil
	}
	e := &cachedReader{id: id, r: r, refs: 1}
	c.seq++
	e.used = c.seq
	c.entries[id] = e
	c.mu.Unlock()
	return r, func() { c.release(e) }, nil
}

func (c *readerCache) open(id uint64) (*sstable.Reader, error) {
	c.mu.Lock()
	c.opens++
	c.mu.Unlock()
	r, err := sstable.OpenReader(c.fs, sstName(id), c.keyring)
	if err != nil {
		return nil, err
	}
	if c.blockCache != nil {
		r.SetBlockCache(c.blockCache, id)
	}
	return r, nil
}

func (c *readerCache) openUncached(id uint64) (*sstable.Reader, func(), error) {
	r, err := c.open(id)
	if err != nil {
		return nil, nil, err
	}
	return r, func() { _ = r.Close() }, nil
}

func (c *readerCache) release(e *cachedReader) {
	var toClose []*sstable.Reader
	c.mu.Lock()
	e.refs--
	if e.refs > 0 {
		c.mu.Unlock()
		return
	}
	if e.dead || c.closed {
		if c.entries[e.id] == e {
			delete(c.entries, e.id)
		}
		e.dead = true
		toClose = append(toClose, e.r)
	} else {
		c.seq++
		e.used = c.seq
		toClose = c.evictLocked()
	}
	c.mu.Unlock()
	for _, r := range toClose {
		_ = r.Close()
	}
}

// evictLocked membuang reader idle paling lama sampai batas tercapai.
// Reader yang masih dipinjam tidak pernah dipilih. Harus memegang c.mu.
func (c *readerCache) evictLocked() []*sstable.Reader {
	var toClose []*sstable.Reader
	for len(c.entries) > c.maxEntries {
		var victim *cachedReader
		for _, e := range c.entries {
			if e.refs != 0 || e.dead {
				continue
			}
			if victim == nil || e.used < victim.used {
				victim = e
			}
		}
		if victim == nil {
			break
		}
		delete(c.entries, victim.id)
		victim.dead = true
		toClose = append(toClose, victim.r)
	}
	return toClose
}

// Close menutup reader idle dan menandai reader aktif agar ditutup saat
// release terakhir. Tidak menunggu pemakai aktif (snapshot/iterator yang
// masih terbuka) agar Close engine tidak deadlock.
func (c *readerCache) Close() error {
	var toClose []*sstable.Reader
	c.mu.Lock()
	c.closed = true
	for id, e := range c.entries {
		e.dead = true
		if e.refs == 0 {
			delete(c.entries, id)
			toClose = append(toClose, e.r)
		}
	}
	c.mu.Unlock()
	var firstErr error
	for _, r := range toClose {
		if err := r.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// stats mengembalikan jumlah OpenReader yang pernah dilakukan dan jumlah
// entri reader yang masih ditahan; dipakai pengujian.
func (c *readerCache) stats() (opens, entries int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.opens, len(c.entries)
}
