package sql

import (
	"context"
	"sync"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/txn"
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
	// exclusiveRecent mencatat commit terakhir yang eksklusif (tulis/penjaga
	// exclusive) per kunci. Kunci penjaga shared dicatat di recent tetapi
	// tidak di sini, sehingga dua pemegang shared tidak saling konflik.
	exclusiveRecent map[string]uint64
	// floor: riwayat commit sampai nomor ini sudah dibuang karena penuh, jadi
	// penulis dengan snapshot lebih tua tidak bisa divalidasi.
	floor      uint64
	active     map[uint64]int // read_seq penulis aktif -> jumlahnya
	maxRecent  int
	ssiNext    uint64
	ssiRecords []*sqlSSIRecord
}

func newCommitter() *committer {
	return &committer{
		recent:          make(map[string]uint64),
		exclusiveRecent: make(map[string]uint64),
		active:          make(map[uint64]int),
		maxRecent:       maxRecentCommits,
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
	if len(c.active) == 0 {
		// Map baru, bukan clear: clear mempertahankan memori bucket.
		c.recent = make(map[string]uint64)
		c.exclusiveRecent = make(map[string]uint64)
		c.ssiRecords = nil
		return
	}
	c.pruneSSIRecordsLocked()
	if len(c.recent) == 0 && len(c.exclusiveRecent) == 0 {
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
	for k, seq := range c.exclusiveRecent {
		if seq <= oldest {
			delete(c.exclusiveRecent, k)
		}
	}
}

// latest mengembalikan seq commit terakhir untuk kunci (0 bila tidak ada).
func (c *committer) latest(key string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.recent[key]
}

// latestExclusive mengembalikan seq commit eksklusif terakhir untuk kunci.
// Pemegang penjaga shared hanya perlu memeriksa ini agar commit shared lain
// tidak dianggap konflik.
func (c *committer) latestExclusive(key string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.exclusiveRecent[key]
}

// commit memvalidasi lalu menulis write set penulis yang membaca pada
// readSeq. Kunci yang di-commit penulis lain setelah readSeq menghasilkan
// konflik IC2001 tanpa menulis apa pun.
func (c *committer) commit(ctx context.Context, store Store, readSeq uint64, puts []KeyValue, deletes [][]byte) error {
	return c.commitWithLocks(ctx, store, readSeq, puts, deletes, nil, nil)
}

// commitWithLocks seperti commit, sekaligus mencatat kunci baris/penjaga
// yang diperoleh pemilik (recordKeys) dan memvalidasi ulang kunci exclusive
// (conflictKeys) sebagai lapisan pengaman kedua. Kunci shared penjaga tetap
// dicatat agar penghapusan induk dapat mendeteksinya, tetapi tidak saling
// konflik saat divalidasi.
func (c *committer) commitWithLocks(ctx context.Context, store Store, readSeq uint64, puts []KeyValue, deletes [][]byte, recordKeys, conflictKeys []string) error {
	_, err := c.commitWithLocksExempt(ctx, store, readSeq, puts, deletes, recordKeys, conflictKeys, nil, nil, false)
	return err
}

// commitWithLocksExempt seperti commitWithLocks tetapi kunci pada exempt
// tidak divalidasi terhadap readSeq. Exempt dipakai untuk kunci katalog dan
// indeks hasil DDL transaksional yang sudah dilindungi kunci katalog/tabel
// eksklusif serta dipindai dari state terbaru.
//
// Bila ssiRead tidak nil dan serializable true, validasi graf SSI dijalankan
// sebelum batch durable. Record write-only tetap ditambahkan untuk isolasi
// lain agar pembaca Serializable dapat melihat dependensi rw terhadap penulis
// RC/RR.
func (c *committer) commitWithLocksExempt(ctx context.Context, store Store, readSeq uint64, puts []KeyValue, deletes [][]byte, recordKeys, conflictKeys []string, exempt map[string]struct{}, ssiRead *ssiReadSet, serializable bool) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if readSeq < c.floor {
		return 0, errs.New("IC2001", "snapshot terlalu lama untuk divalidasi; ulangi transaksi", nil)
	}
	conflict := false
	eachKey(puts, deletes, func(key []byte) {
		if _, ok := exempt[string(key)]; ok {
			return
		}
		conflict = conflict || c.recent[string(key)] > readSeq
	})
	for _, k := range conflictKeys {
		if _, ok := exempt[k]; ok {
			continue
		}
		conflict = conflict || c.recent[k] > readSeq
	}
	if conflict {
		return 0, errs.New("IC2001", "konflik dengan commit lain; ulangi transaksi", nil)
	}
	writes := sqlWriteKeySet(puts, deletes)
	if serializable {
		// Commit seq belum dialokasikan engine. Nilai maksimum ekuivalen
		// dengan seq baru yang pasti lebih besar dari seluruh seq lama untuk
		// pemeriksaan tepi graf sebelum apply.
		candidate := newSQLSSIRecord(ssiRead, ^uint64(0), writes)
		if sqlSSIHasCycle(append(append([]*sqlSSIRecord(nil), c.ssiRecords...), candidate)) {
			return 0, errs.New("IC2001", "kegagalan serialisasi; ulangi transaksi", txn.ErrSerializationFailure)
		}
	}
	// Penulis yang sedang commit ikut terdaftar di active; tulisannya sendiri
	// hanya perlu dicatat bila ada penulis lain.
	seq, err := c.applyLockedKeys(ctx, store, puts, deletes, recordKeys, conflictKeys, 1)
	if err != nil {
		return seq, err
	}
	var record *sqlSSIRecord
	if serializable {
		record = newSQLSSIRecord(ssiRead, seq, writes)
	} else {
		c.ssiNext++
		record = &sqlSSIRecord{id: c.ssiNext, startSeq: readSeq, commitSeq: seq, writes: writes}
	}
	c.ssiRecords = append(c.ssiRecords, record)
	c.pruneSSIRecordsLocked()
	return seq, nil
}

// commitSerializableReadOnly memvalidasi transaksi Serializable read-only
// tanpa batch KV. Commit seq 0 menandakan record read-only seperti pada
// implementasi referensi internal/txn.
func (c *committer) commitSerializableReadOnly(readSeq uint64, rs *ssiReadSet) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if readSeq < c.floor {
		return errs.New("IC2001", "snapshot terlalu lama untuk divalidasi; ulangi transaksi", nil)
	}
	candidate := newSQLSSIRecord(rs, 0, nil)
	if sqlSSIHasCycle(append(append([]*sqlSSIRecord(nil), c.ssiRecords...), candidate)) {
		return errs.New("IC2001", "kegagalan serialisasi read-only; ulangi transaksi", txn.ErrSerializationFailure)
	}
	c.ssiRecords = append(c.ssiRecords, candidate)
	c.pruneSSIRecordsLocked()
	return nil
}

func sqlWriteKeySet(puts []KeyValue, deletes [][]byte) map[string]struct{} {
	out := make(map[string]struct{}, len(puts)+len(deletes))
	for _, p := range puts {
		out[string(p.Key)] = struct{}{}
	}
	for _, k := range deletes {
		out[string(k)] = struct{}{}
	}
	return out
}

// applyBlind menulis tanpa validasi, tetapi tetap mencatat commit agar
// penulis aktif mendeteksinya.
func (c *committer) applyBlind(ctx context.Context, store Store, puts []KeyValue, deletes [][]byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.applyLockedKeys(ctx, store, puts, deletes, nil, nil, 0)
	return err
}

// applyLocked menulis batch dan mencatat kuncinya bila jumlah penulis aktif
// melebihi own. Harus memegang mu.
func (c *committer) applyLocked(ctx context.Context, store Store, puts []KeyValue, deletes [][]byte, own int) error {
	_, err := c.applyLockedKeys(ctx, store, puts, deletes, nil, nil, own)
	return err
}

func (c *committer) applyLockedKeys(ctx context.Context, store Store, puts []KeyValue, deletes [][]byte, extraKeys, exclusiveKeys []string, own int) (uint64, error) {
	sa, ok := store.(SeqApplier)
	if !ok {
		return 0, store.Apply(ctx, puts, deletes)
	}
	seq, err := sa.ApplySeq(ctx, puts, deletes)
	if seq == 0 {
		return seq, err
	}
	writers := 0
	for _, n := range c.active {
		writers += n
	}
	if writers <= own {
		return seq, err
	}
	if len(c.recent)+len(puts)+len(deletes)+len(extraKeys) > c.maxRecent {
		c.recent = make(map[string]uint64)
		c.exclusiveRecent = make(map[string]uint64)
		c.floor = seq
		return seq, err
	}
	eachKey(puts, deletes, func(key []byte) {
		k := string(key)
		c.recent[k] = seq
		c.exclusiveRecent[k] = seq
	})
	for _, k := range extraKeys {
		c.recent[k] = seq
	}
	for _, k := range exclusiveKeys {
		c.exclusiveRecent[k] = seq
	}
	return seq, err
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
