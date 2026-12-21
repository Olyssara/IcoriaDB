package engine

import (
	"bytes"
	"sync"

	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/memtable"
	"github.com/Olyssara/IcoriaDB/internal/sstable"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

// Options parameter Engine.
type Options struct {
	// MemTableSize batas ukuran memtable sebelum flush (default 16 MB,
	// LIMITS.md). 0 = default.
	MemTableSize int64
	// SyncAlways true = fsync WAL tiap commit (default, aman crash).
	SyncAlways bool
	// DBUUID identitas database (header SST); nol = lewati pemeriksaan.
	DBUUID [16]byte
	// BitsPerKey bloom filter SST (0 = default 10; negatif = tanpa).
	BitsPerKey int
	// L0Trigger jumlah file L0 sebelum compaction tiered (0 = default 4).
	L0Trigger int
	// TargetFileSize batas ukuran file output compaction (0 = default
	// 2 MB).
	TargetFileSize int64
	// Keyring mengenkripsi SST; nil mempertahankan mode plaintext lama.
	Keyring *crypto.Keyring
	// Rnd sumber nonce/DEK, replayable di simulasi; produksi harus CSPRNG.
	Rnd env.Rand
}

// immEntry memtable beku + rentang seq-nya (untuk edit manifest).
type immEntry struct {
	mt       *memtable.Memtable
	firstSeq uint64
	lastSeq  uint64
}

// Engine LSM utuh: commit → WAL (fsync) → memtable → flush → manifest.
//
// Konkurensi (docs/CONCURRENCY_MODEL.md): mu melindungi mutasi struktur
// (commit, rotate, flush, snapshot). Get mengambil pointer memtable dan
// versi immutable di bawah mu, lalu membaca lewat RLock internal
// memtable — tidak saling memblokir dengan commit.
type Engine struct {
	fs   vfs.FS
	wal  *wal.Log
	log  *manifest.Log
	vs   *VersionSet
	opts Options

	mu     sync.Mutex
	seq    uint64 // commit ts terakhir (HLC logis Fase 1)
	active *memtable.Memtable
	imm    []immEntry // tertua di depan
	closed bool
	walErr error // durability WAL ambigu; perlu reopen sebelum menulis lagi
}

// Open membuka database: manifest → sweep yatim → recovery WAL →
// memtable aktif berisi replay.
func Open(fs vfs.FS, opts Options) (*Engine, error) {
	if opts.Keyring != nil && opts.Rnd == nil {
		rnd, err := env.NewCryptoRand()
		if err != nil {
			return nil, errs.Wrap(err, "IC7002", "buat sumber acak enkripsi")
		}
		opts.Rnd = rnd
	}
	if opts.MemTableSize <= 0 {
		opts.MemTableSize = 16 << 20
	}
	log, version, err := manifest.Open(fs, manifest.Options{
		DBUUID:     opts.DBUUID,
		Comparator: "icoria",
		SyncAlways: true,
	})
	if err != nil {
		return nil, err
	}
	vs := NewVersionSet(fs, log)
	if err := vs.CleanObsolete(); err != nil {
		_ = log.Close()
		return nil, err
	}

	// recovery WAL: replay batch dengan seq > manifest.LastSeq
	rec, err := wal.OpenReader("", fs).Recover()
	if err != nil {
		_ = log.Close()
		return nil, err
	}
	mt := memtable.New(nil)
	lastSeq := version.LastSeq
	for _, b := range rec.Batches {
		if b.Seq <= lastSeq {
			continue
		}
		applyBatch(mt, &b)
		lastSeq = b.Seq
	}

	w, err := wal.Open("", fs, wal.Options{
		SyncAlways: opts.SyncAlways,
		StartSeq:   maxSeq(rec.LastSeq, lastSeq),
	})
	if err != nil {
		_ = log.Close()
		return nil, err
	}
	return &Engine{
		fs:     fs,
		wal:    w,
		log:    log,
		vs:     vs,
		opts:   opts,
		seq:    maxSeq(rec.LastSeq, lastSeq),
		active: mt,
	}, nil
}

func maxSeq(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

// applyBatch memasukkan operasi batch ke memtable: satu kunci sekali —
// op terakhir menang (kontrak apply, tercatat di engine_test).
func applyBatch(mt *memtable.Memtable, b *wal.Batch) {
	last := map[string]wal.Op{}
	for _, o := range b.Ops {
		last[string(o.Key)] = o
	}
	for k, o := range last {
		_ = mt.Add([]byte(k), ^b.Seq, o.Value) // nil = tombstone
	}
}

// Commit batch atomik: fsync WAL dulu (durabilitas), baru terapkan ke
// memtable. Batch kosong = no-op. Batch yang lulus (nilai kembali nil)
// dijamin bertahan crash.
func (e *Engine) Commit(b *wal.Batch) error {
	if len(b.Ops) == 0 {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errs.New("IC4002", "engine sudah ditutup", nil)
	}
	if e.walErr != nil {
		return errs.Wrap(e.walErr, "IC1001", "WAL gagal; buka ulang sebelum menulis")
	}
	if err := e.wal.AppendSync(b); err != nil {
		// Sync error membuat persistensi batch tidak diketahui. Menolak penulis
		// berikutnya mencegah sequence WAL maju sementara memtable tertinggal.
		e.walErr = err
		return err
	}
	applyBatch(e.active, b)
	e.seq = b.Seq
	if e.active.Size() >= e.opts.MemTableSize {
		if err := e.rotateAndFlush(); err != nil {
			return err
		}
		// compaction menyusul flush; kegagalan tidak membatalkan
		// commit (data tetap aman di L0) — dicoba lagi commit berikut
		if cerr := e.maybeCompact(); cerr != nil {
			return cerr
		}
	}
	return nil
}

// Seq commit ts terakhir.
func (e *Engine) Seq() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.seq
}

// rotate memindahkan memtable aktif ke daftar beku (tanpa flush).
// Harus memegang mu; dipakai snapshot untuk memotong tampilan.
func (e *Engine) rotate() {
	if e.active.Empty() {
		return
	}
	e.imm = append(e.imm, immEntry{
		mt:       e.active,
		firstSeq: e.seq,
		lastSeq:  e.seq,
	})
	e.active = memtable.New(nil)
}

// rotateAndFlush rotasi + flush semua memtable beku tertua-dahulu.
// ponytail: flush sinkron di jalur commit — ceiling = stall penulis di
// ambang; pekerja latar + backpressure menyusul di Fase 2.
func (e *Engine) rotateAndFlush() error {
	e.rotate()
	for len(e.imm) > 0 {
		if err := e.flushOldest(); err != nil {
			return err
		}
	}
	return nil
}

// flushOldest menuang memtable beku tertua ke SST L0. Harus memegang mu.
func (e *Engine) flushOldest() error {
	oldest := e.imm[0]
	seg := e.wal.SegmentNum()
	meta, err := FlushSSTable(oldest.mt, e.vs, FlushOptions{
		DBUUID:     e.opts.DBUUID,
		BitsPerKey: e.opts.BitsPerKey,
		Keyring:    e.opts.Keyring,
		Rnd:        e.opts.Rnd,
		WALNumber:  seg,
		LastSeq:    oldest.lastSeq,
	})
	if err != nil {
		return err
	}
	if meta == nil {
		e.imm = e.imm[1:]
		return nil
	}
	// LOG_NUMBER: segmen WAL aktif = segmen tertua yang masih dibutuhkan
	// (data memtable tersisa hidup di sana); penghapusan segmen lama
	// menyusul bersama backpressure Fase 2.
	if err := e.vs.Append(&manifest.Edit{LogNumber: seg}); err != nil {
		return err
	}
	e.imm = e.imm[1:]
	return nil
}

// Get nilai terbaru kunci; found=false mencakup tombstone. Memtable
// (aktif lalu beku terbaru-dahulu), lalu SST L0 terbaru-dahulu (urutan
// flush = urutan usia; Fase 2 compaction memakai MergeIter).
func (e *Engine) Get(key []byte) (value []byte, found bool, err error) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, false, errs.New("IC4002", "engine sudah ditutup", nil)
	}
	mts := make([]*memtable.Memtable, 0, len(e.imm)+1)
	mts = append(mts, e.active)
	for i := len(e.imm) - 1; i >= 0; i-- {
		mts = append(mts, e.imm[i].mt)
	}
	v := e.vs.Current()
	e.mu.Unlock()

	for _, mt := range mts {
		if v2, ok := mt.Get(key); ok {
			if v2 == nil {
				return nil, false, nil // tombstone menutup yang lama
			}
			return v2, true, nil
		}
	}
	// L0: file tumpang tindih, urutan = usia (terbaru indeks besar).
	// L1+: rentang tak tumpang tindih hasil compaction — satu file
	// memuat kunci; kunjung naik level demi level.
	for lvl := 0; lvl <= maxLevel; lvl++ {
		files := v.Files[lvl]
		if lvl == 0 {
			for i := len(files) - 1; i >= 0; i-- {
				v2, tomb, found, err := getSST(e.fs, files[i], key, e.opts.Keyring)
				if err != nil {
					return nil, false, err
				}
				if tomb {
					return nil, false, nil
				}
				if found {
					return v2, true, nil
				}
			}
			continue
		}
		// L1+: rentang tak tumpang tindih — cari file yang memuat
		// kunci, sekali hit cukup (tidak ada versi kembar lintas file)
		for i := range files {
			f := &files[i]
			if bytes.Compare(key, f.Smallest) < 0 || bytes.Compare(key, f.Largest) > 0 {
				continue
			}
			v2, tomb, found, err := getSST(e.fs, *f, key, e.opts.Keyring)
			if err != nil {
				return nil, false, err
			}
			if tomb {
				return nil, false, nil
			}
			if found {
				return v2, true, nil
			}
		}
	}
	return nil, false, nil
}

// getSST versi terbaru kunci (snap penuh) dari satu SST; bloom menyaring
// sebelum blok. Tombstone dibedakan dari ketiadaan — pemanggil wajib
// berhenti pada tombstone (menutup versi SST lebih tua).
// ponytail: reader dibuka per panggilan — ceiling = I/O open per Get;
// cache ber-refcount (terkait VersionSet) menyusul bersama compaction.
func getSST(fs vfs.FS, meta manifest.FileMeta, key []byte, keyring *crypto.Keyring) (value []byte, tombstone, found bool, err error) {
	r, err := sstable.OpenReader(fs, sstName(meta.FileID), keyring)
	if err != nil {
		return nil, false, false, err
	}
	defer func() { _ = r.Close() }()
	return r.GetVisible(key, SnapAll)
}

// Snapshot memotong tampilan konsisten: memtable aktif dibekukan,
// versi dipinjam. Release membebaskan.
func (e *Engine) Snapshot() (*Snapshot, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, errs.New("IC4002", "engine sudah ditutup", nil)
	}
	e.rotate() // aktif → beku; snapshot memandang seluruh beku + versi
	srcs := make([]*memtable.Memtable, 0, len(e.imm))
	for i := len(e.imm) - 1; i >= 0; i-- {
		srcs = append(srcs, e.imm[i].mt)
	}
	return &Snapshot{
		e:       e,
		version: e.vs.Acquire(),
		mems:    srcs,
		snapTs:  e.seq,
	}, nil
}

// Snapshot tampilan konsisten pada satu titik commit.
type Snapshot struct {
	e       *Engine
	version *manifest.Version
	mems    []*memtable.Memtable // terbaru dahulu
	snapTs  uint64
}

// Release mengembalikan pinjaman versi (file lama boleh terhapus).
func (s *Snapshot) Release() {
	s.e.vs.Release(s.version)
}

// NewIterator iterator gabungan snapshot. lower/upper opsional
// (setengah-terbuka: lower ≤ kunci < upper). Iterator belum terposisi —
// panggil First() (kontrak EMBEDDED_API.md).
func (s *Snapshot) NewIterator(lower, upper []byte) (*MergeIter, error) {
	m, err := Merge(s.e.fs, s.version, s.mems, s.snapTs, true, s.e.opts.Keyring)
	if err != nil {
		return nil, err
	}
	m.bounds.lower = append([]byte(nil), lower...)
	m.bounds.upper = append([]byte(nil), upper...)
	return m, nil
}

// Close flush memtable tersisa, tutup WAL + manifest.
func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	e.closed = true
	err := e.rotateAndFlush()
	if werr := e.wal.Close(); err == nil {
		err = werr
	}
	if lerr := e.log.Close(); err == nil {
		err = lerr
	}
	return err
}
