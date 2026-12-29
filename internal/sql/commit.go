package sql

import (
	"context"
	"sync"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// maxRecentCommits batas jumlah kunci pada tabel commit terbaru.
const maxRecentCommits = 100_000

// SeqApplier antarmuka opsional Store yang melaporkan nomor commit. seq 0
// berarti batch tidak terlihat pembaca; seq dapat bukan nol bersama error
// bila batch sudah ter-commit. Pembungkus yang menimpa Apply wajib menimpa
// ApplySeq juga, karena committer lebih memilih ApplySeq.
type SeqApplier interface {
	ApplySeq(ctx context.Context, puts []KeyValue, deletes [][]byte) (uint64, error)
}

// committer menjadikan validasi konflik dan pemberian nomor commit satu
// langkah atomik untuk seluruh penulis SQL pada satu database (RFC 0005
// bagian 4.5).
//
// recent memetakan kunci ke commit terakhirnya, hanya untuk commit yang
// masih mungkin lebih baru daripada snapshot penulis aktif. Dengan begitu
// validasi tidak membaca disk dan penghapusan tetap tercatat walaupun
// tombstone-nya sudah dibuang compaction.
type committer struct {
	mu     sync.Mutex
	recent map[string]uint64
	// floor: riwayat commit sampai nomor ini sudah dibuang karena penuh, jadi
	// penulis dengan snapshot lebih tua tidak bisa divalidasi.
	floor     uint64
	active    map[uint64]int // read_seq penulis aktif -> jumlahnya
	maxRecent int
}

func newCommitter() *committer {
	return &committer{
		recent:    make(map[string]uint64),
		active:    make(map[uint64]int),
		maxRecent: maxRecentCommits,
	}
}

// begin menjalankan open lalu mendaftarkan penulis pada read_seq hasilnya.
// Keduanya satu langkah agar tidak ada commit yang lolos dari pencatatan di
// antara pembuatan snapshot dan pendaftaran.
func (c *committer) begin(open func() (uint64, error)) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	readSeq, err := open()
	if err != nil {
		return err
	}
	c.active[readSeq]++
	return nil
}

// end mengakhiri penulis yang didaftarkan begin dan memangkas entri yang
// tidak lagi dibutuhkan penulis mana pun.
func (c *committer) end(readSeq uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active[readSeq]--; c.active[readSeq] > 0 {
		return
	}
	delete(c.active, readSeq)
	if len(c.recent) == 0 {
		return
	}
	if len(c.active) == 0 {
		// Map baru, bukan clear: clear mempertahankan memori bucket.
		c.recent = make(map[string]uint64)
		return
	}
	oldest := readSeq
	first := true
	for seq := range c.active {
		if first || seq < oldest {
			oldest, first = seq, false
		}
	}
	if oldest < readSeq {
		return
	}
	for k, seq := range c.recent {
		if seq <= oldest {
			delete(c.recent, k)
		}
	}
}

// commit memvalidasi lalu menulis write set penulis yang membaca pada
// readSeq. Kunci yang di-commit penulis lain setelah readSeq menghasilkan
// konflik IC2001 tanpa menulis apa pun.
func (c *committer) commit(ctx context.Context, store Store, readSeq uint64, puts []KeyValue, deletes [][]byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if readSeq < c.floor {
		return errs.New("IC2001", "snapshot terlalu lama untuk divalidasi; ulangi transaksi", nil)
	}
	conflict := false
	eachKey(puts, deletes, func(key []byte) {
		conflict = conflict || c.recent[string(key)] > readSeq
	})
	if conflict {
		return errs.New("IC2001", "konflik dengan commit lain; ulangi transaksi", nil)
	}
	// Penulis yang sedang commit ikut terdaftar di active; tulisannya sendiri
	// hanya perlu dicatat bila ada penulis lain.
	return c.applyLocked(ctx, store, puts, deletes, 1)
}

// applyBlind menulis tanpa validasi, tetapi tetap mencatat commit agar
// penulis aktif mendeteksinya.
func (c *committer) applyBlind(ctx context.Context, store Store, puts []KeyValue, deletes [][]byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.applyLocked(ctx, store, puts, deletes, 0)
}

// applyLocked menulis batch dan mencatat kuncinya bila jumlah penulis aktif
// melebihi own. Harus memegang mu.
func (c *committer) applyLocked(ctx context.Context, store Store, puts []KeyValue, deletes [][]byte, own int) error {
	sa, ok := store.(SeqApplier)
	if !ok {
		return store.Apply(ctx, puts, deletes)
	}
	seq, err := sa.ApplySeq(ctx, puts, deletes)
	if seq == 0 {
		return err
	}
	writers := 0
	for _, n := range c.active {
		writers += n
	}
	if writers <= own {
		return err
	}
	if len(c.recent)+len(puts)+len(deletes) > c.maxRecent {
		c.recent = make(map[string]uint64)
		c.floor = seq
		return err
	}
	eachKey(puts, deletes, func(key []byte) { c.recent[string(key)] = seq })
	return err
}

func eachKey(puts []KeyValue, deletes [][]byte, fn func(key []byte)) {
	for _, p := range puts {
		fn(p.Key)
	}
	for _, k := range deletes {
		fn(k)
	}
}

// committedStore Store yang seluruh tulisannya melewati committer. Dipakai
// KVMap sesi agar tidak ada penulis data SQL yang melewati pencatatan.
type committedStore struct {
	Store
	commits *committer
}

func (s committedStore) Apply(ctx context.Context, puts []KeyValue, deletes [][]byte) error {
	return s.commits.applyBlind(ctx, s.Store, puts, deletes)
}
