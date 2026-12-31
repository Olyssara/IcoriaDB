package engine

import (
	"bytes"
	"context"
	"math"
	"sync"
	"time"

	blockcache "github.com/Olyssara/IcoriaDB/internal/cache"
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
	// MaxFlushBytes batas total ukuran logis active + immutable selama
	// flush latar. 0 = dua kali MemTableSize.
	MaxFlushBytes int64
	// WriteStallTimeout batas tunggu commit saat antrean flush latar penuh.
	// 0 = tunggu tanpa batas (perilaku lama). Negatif ditolak; nilai positif
	// memerlukan Env/worker latar dan mengembalikan IC6003 saat terlampaui.
	WriteStallTimeout time.Duration
	// FlushRateBytesPerSecond membatasi byte write SST flush latar; 0 = nonaktif.
	// Wajib dipasangkan dengan FlushBurstBytes dan Env.
	FlushRateBytesPerSecond int64
	// FlushBurstBytes kapasitas awal/refill limiter flush; 0 = tidak dikonfigurasi.
	FlushBurstBytes int64
	// Env pemilik goroutine flush/compaction latar; nil = flush sinkron.
	// Bila non-nil, worker flush dan compaction latar aktif secara default.
	Env env.Env
	// BackgroundCompaction dipertahankan untuk kompatibilitas: dengan Env
	// non-nil compaction latar sudah aktif default. Gunakan
	// DisableBackgroundCompaction untuk memaksa compaction sinkron.
	// Nilai true tanpa Env tetap ditolak IC2004.
	BackgroundCompaction bool
	// DisableBackgroundCompaction memaksa compaction sinkron meski Env
	// tersedia (flush latar tetap berjalan). Berguna untuk uji/diagnostik.
	DisableBackgroundCompaction bool
	// SyncAlways true = fsync WAL tiap commit (default, aman crash).
	SyncAlways bool
	// DBUUID identitas database (header SST); nol = lewati pemeriksaan.
	DBUUID [16]byte
	// BitsPerKey bloom filter SST (0 = default 10; negatif = tanpa).
	BitsPerKey int
	// BlockCacheBytes anggaran payload blok SST; metadata cache menambah overhead.
	// Nilai 0 menonaktifkan.
	BlockCacheBytes int64
	// CompressionByLevel memilih kompresi data block per level (0 = none).
	// Indeks array = level SST; konfigurasi default mempertahankan format lama.
	CompressionByLevel [NumLevels]byte
	// L0Trigger jumlah file L0 sebelum compaction tiered (0 = default 4).
	L0Trigger int
	// TargetFileSize batas ukuran file output compaction (0 = default
	// 2 MB).
	TargetFileSize int64
	// CompactionMemoryBytes batas logis memori kerja satu job compaction
	// (estimasi akuntansi engine, bukan batas RSS proses). 0 = perilaku
	// lama tanpa batas agar kompatibel; nilai negatif ditolak.
	CompactionMemoryBytes int64
	// BlobThresholdBytes > 0 memisahkan nilai >= ambang ke blob log
	// (kind BLOB_PTR di SST); 0 = semua nilai inline (default). Negatif ditolak.
	BlobThresholdBytes int
	// Keyring mengenkripsi semua file data (WAL, manifest, SST, blob);
	// nil hanya sah dengan InsecureNoEncryption (mode plaintext eksplisit).
	Keyring *crypto.Keyring
	// InsecureNoEncryption mengaktifkan mode plaintext eksplisit (uji/
	// pengembangan/migrasi). Default false = wajib enkripsi at-rest.
	InsecureNoEncryption bool
	// AllowPlaintextMigration mengizinkan Open dengan Keyring membaca
	// manifest/WAL plaintext lama lalu menulis file baru terenkripsi
	// (jalur migrasi eksplisit `icoriadb encrypt`).
	AllowPlaintextMigration bool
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

	mu             sync.Mutex
	readersOnce    sync.Once
	seq            uint64 // commit ts terakhir (HLC logis Fase 1)
	active         *memtable.Memtable
	imm            []immEntry // tertua di depan
	closed         bool
	walErr         error // durability WAL ambigu; perlu reopen sebelum menulis lagi
	flushErr       error // error persistensi flush; perlu reopen agar WAL direplay
	worker         *flushWorker
	flushLimit     *flushWriteLimiter
	blockCache     *blockcache.Cache
	readers        *readerCache
	compactErr     error
	compactWorker  *flushWorker
	compactionJobs uint64

	stallCount    uint64
	stallDuration time.Duration
	stallTimeouts uint64
	stallCanceled uint64
}

// Open membuka database: manifest → sweep yatim → recovery WAL →
// memtable aktif berisi replay.
func Open(fs vfs.FS, opts Options) (*Engine, error) {
	if opts.Keyring == nil && !opts.InsecureNoEncryption {
		return nil, errs.New("IC7002", "enkripsi at-rest wajib: sediakan MasterKey/Keyring atau opsi eksplisit InsecureNoEncryption", nil)
	}
	if opts.Keyring != nil && opts.InsecureNoEncryption {
		return nil, errs.New("IC2004", "Keyring dan InsecureNoEncryption tidak boleh dipakai bersamaan", nil)
	}
	if opts.BlockCacheBytes < 0 {
		return nil, errs.New("IC2004", "BlockCacheBytes tidak boleh negatif", nil)
	}
	if opts.CompactionMemoryBytes < 0 {
		return nil, errs.New("IC2004", "CompactionMemoryBytes tidak boleh negatif", nil)
	}
	if opts.WriteStallTimeout < 0 {
		return nil, errs.New("IC2004", "WriteStallTimeout tidak boleh negatif", nil)
	}
	if opts.BlobThresholdBytes < 0 {
		return nil, errs.New("IC2004", "BlobThresholdBytes tidak boleh negatif", nil)
	}
	if opts.WriteStallTimeout > 0 && opts.Env == nil {
		return nil, errs.New("IC2004", "WriteStallTimeout memerlukan Env dan worker latar", nil)
	}
	if opts.BackgroundCompaction && opts.Env == nil {
		return nil, errs.New("IC2004", "BackgroundCompaction memerlukan Env", nil)
	}
	if opts.BackgroundCompaction && opts.DisableBackgroundCompaction {
		return nil, errs.New("IC2004", "BackgroundCompaction dan DisableBackgroundCompaction tidak boleh bersamaan", nil)
	}
	for _, compression := range opts.CompressionByLevel {
		if !sstable.ValidCompression(compression) {
			return nil, errs.New("IC2004", "kompresi SST tidak valid pada level", nil)
		}
	}
	if opts.FlushRateBytesPerSecond < 0 || opts.FlushBurstBytes < 0 {
		return nil, errs.New("IC2004", "rate dan burst flush tidak boleh negatif", nil)
	}
	const maxExactBytes = int64(1 << 53)
	if opts.FlushRateBytesPerSecond > maxExactBytes || opts.FlushBurstBytes > maxExactBytes {
		return nil, errs.New("IC2004", "rate dan burst flush melampaui presisi limiter", nil)
	}
	if opts.FlushRateBytesPerSecond > 0 && float64(opts.FlushBurstBytes)/float64(opts.FlushRateBytesPerSecond)*float64(time.Second) >= float64(math.MaxInt64) {
		return nil, errs.New("IC2004", "waktu tunggu limiter flush melampaui batas", nil)
	}
	if (opts.FlushRateBytesPerSecond == 0) != (opts.FlushBurstBytes == 0) {
		return nil, errs.New("IC2004", "rate dan burst flush harus dikonfigurasi bersama", nil)
	}
	if opts.FlushRateBytesPerSecond > 0 && opts.Env == nil {
		return nil, errs.New("IC2004", "limiter flush memerlukan Env dan worker latar", nil)
	}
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
	if opts.MaxFlushBytes < 0 {
		return nil, errs.New("IC2004", "MaxFlushBytes tidak boleh negatif", nil)
	}
	if opts.Env != nil && opts.MaxFlushBytes == 0 {
		if opts.MemTableSize > int64(^uint64(0)>>1)/2 {
			opts.MaxFlushBytes = int64(^uint64(0) >> 1)
		} else {
			opts.MaxFlushBytes = 2 * opts.MemTableSize
		}
	}
	if opts.Env == nil {
		opts.MaxFlushBytes = 0
	}
	log, version, err := manifest.Open(fs, manifest.Options{
		DBUUID:         opts.DBUUID,
		Comparator:     "icoria",
		SyncAlways:     true,
		Rnd:            opts.Rnd,
		Keyring:        opts.Keyring,
		AllowPlaintext: opts.AllowPlaintextMigration,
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
	rec, err := wal.OpenReaderWithOptions("", fs, wal.ReaderOptions{
		Keyring:           opts.Keyring,
		DBUUID:            opts.DBUUID,
		RequireEncryption: opts.Keyring != nil && !opts.AllowPlaintextMigration,
	}).Recover()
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
		Keyring:    opts.Keyring,
		Rnd:        opts.Rnd,
		DBUUID:     opts.DBUUID,
	})
	if err != nil {
		_ = log.Close()
		return nil, err
	}
	e := &Engine{
		fs:     fs,
		wal:    w,
		log:    log,
		vs:     vs,
		opts:   opts,
		seq:    maxSeq(rec.LastSeq, lastSeq),
		active: mt,
	}
	if opts.BlockCacheBytes > 0 {
		e.blockCache = blockcache.New(opts.BlockCacheBytes)
	}
	e.readers = newReaderCache(fs, opts.Keyring, e.blockCache, defaultCachedReaders)
	if opts.Env != nil {
		e.worker = newFlushWorker(opts.Env)
		// Migrasi enkripsi menulis ulang seluruh SST secara sinkron dan
		// memeriksa tanpa snapshot; compaction latar dinonaktifkan otomatis
		// agar tidak berlomba dengan rewrite tersebut.
		if !opts.DisableBackgroundCompaction && !opts.AllowPlaintextMigration {
			e.compactWorker = newFlushWorker(opts.Env)
		}
		if opts.FlushRateBytesPerSecond > 0 {
			e.flushLimit = newFlushWriteLimiter(opts.Env.Clock(), opts.FlushRateBytesPerSecond, opts.FlushBurstBytes)
		}
	}
	return e, nil
}

func maxSeq(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

// getReaderCache mengembalikan cache reader engine; inisialisasi malas
// menjaga fixture Engine yang dibangun langsung di test tetap bekerja.
func (e *Engine) getReaderCache() *readerCache {
	e.readersOnce.Do(func() {
		if e.readers == nil {
			e.readers = newReaderCache(e.fs, e.opts.Keyring, e.blockCache, defaultCachedReaders)
		}
	})
	return e.readers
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

// estimatedBatchBytes sama dengan kenaikan Size dari applyBatch: op terakhir
// per key disimpan, plus biaya header/trailer yang dihitung MT.
func estimatedBatchBytes(b *wal.Batch) int64 {
	last := make(map[string]wal.Op, len(b.Ops))
	for _, op := range b.Ops {
		last[string(op.Key)] = op
	}
	var n int64
	for key, op := range last {
		size := int64(len(key)) + int64(len(op.Value)) + 8 + 32
		if size > int64(^uint64(0)>>1)-n {
			return int64(^uint64(0) >> 1)
		}
		n += size
	}
	return n
}

func (e *Engine) bufferedBytes() int64 {
	n := e.active.Size()
	for _, entry := range e.imm {
		size := entry.mt.Size()
		if size > int64(^uint64(0)>>1)-n {
			return int64(^uint64(0) >> 1)
		}
		n += size
	}
	return n
}

// waitFlushLocked menunggu tanpa menahan mutex; mu tetap dipegang saat kembali.
// Waktu tunggu dicatat sebagai write stall pada Stats dan dibatasi
// WriteStallTimeout bila diopt-in; timeout tidak memasang flushErr sehingga
// commit dapat diulang setelah flush selesai.
func (e *Engine) waitFlushLocked(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var started time.Time
	stalled := e.worker.isRunning()
	if stalled {
		started = e.worker.env.Clock().Now()
		e.stallCount++
	}
	e.mu.Unlock()
	timedOut, canceled := false, false
	var err error
	if e.opts.WriteStallTimeout > 0 || ctx.Done() != nil {
		timedOut, canceled, err = e.worker.waitContext(ctx, e.opts.WriteStallTimeout)
	} else {
		err = e.worker.wait()
	}
	e.mu.Lock()
	if stalled {
		e.stallDuration += e.worker.env.Clock().Since(started)
	}
	if timedOut {
		e.stallTimeouts++
		return errs.New("IC6003", "commit menunggu flush melampaui batas", nil)
	}
	if canceled {
		e.stallCanceled++
		return err
	}
	if err != nil {
		e.flushErr = err
		return errs.Wrap(err, "IC1003", "flush latar gagal; buka ulang sebelum menulis")
	}
	if len(e.imm) > 0 && !e.worker.isRunning() {
		if err := e.finishFlush(); err != nil {
			return wrapCompactionError(err)
		}
	}
	return nil
}

// wrapCompactionError mempertahankan kode IC6002 (anggaran memori) agar
// pemanggil bisa membedakan salah konfigurasi budget dari kegagalan manifest.
func wrapCompactionError(err error) error {
	if err == nil {
		return nil
	}
	if errs.Is(err, "IC6002") {
		return err
	}
	return errs.Wrap(err, "IC1003", "compaction gagal; buka ulang sebelum menulis")
}

// Commit batch atomik: fsync WAL dulu (durabilitas), baru terapkan ke
// memtable. Batch kosong = no-op. Batch yang lulus (nilai kembali nil)
// dijamin bertahan crash.
func (e *Engine) Commit(b *wal.Batch) error {
	return e.CommitContext(context.Background(), b)
}

// CommitContext seperti Commit, tetapi pembatalan/deadline context
// menghentikan tunggu kapasitas flush tanpa menandai engine gagal.
// Commit yang sudah append+fsync WAL sebelum context batal tetap berhasil.
func (e *Engine) CommitContext(ctx context.Context, b *wal.Batch) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(b.Ops) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	batchBytes := estimatedBatchBytes(b)
	for {
		e.mu.Lock()
		if e.closed {
			e.mu.Unlock()
			return errs.New("IC4002", "engine sudah ditutup", nil)
		}
		if e.walErr != nil {
			e.mu.Unlock()
			return errs.Wrap(e.walErr, "IC1001", "WAL gagal; buka ulang sebelum menulis")
		}
		if e.flushErr != nil {
			e.mu.Unlock()
			return errs.Wrap(e.flushErr, "IC1001", "flush gagal; buka ulang sebelum menulis")
		}
		if err := e.pollCompactionLocked(); err != nil {
			e.mu.Unlock()
			return wrapCompactionError(err)
		}
		if e.compactErr != nil {
			err := wrapCompactionError(e.compactErr)
			e.mu.Unlock()
			return err
		}
		if e.worker != nil {
			if batchBytes > e.opts.MaxFlushBytes {
				e.mu.Unlock()
				return errs.New("IC2007", "batch melebihi batas byte flush", nil)
			}
			if len(e.imm) > 0 && !e.worker.isRunning() {
				if err := e.worker.resultError(); err != nil {
					e.flushErr = err
					e.mu.Unlock()
					return errs.Wrap(err, "IC1003", "flush latar gagal; buka ulang sebelum menulis")
				}
				if err := e.finishFlush(); err != nil {
					e.mu.Unlock()
					return wrapCompactionError(err)
				}
			}
			needsRotate := e.active.Size() >= e.opts.MemTableSize
			if batchBytes > e.opts.MemTableSize && !e.active.Empty() {
				needsRotate = true
			} else if !needsRotate && batchBytes <= e.opts.MemTableSize {
				needsRotate = e.active.Size() > e.opts.MemTableSize-batchBytes
			}
			buffered := e.bufferedBytes()
			needsCapacity := buffered > e.opts.MaxFlushBytes-batchBytes
			if batchBytes > e.opts.MemTableSize {
				if len(e.imm) > 0 {
					if err := e.waitFlushLocked(ctx); err != nil {
						e.mu.Unlock()
						return err
					}
					e.mu.Unlock()
					continue
				}
				if !e.active.Empty() {
					if err := e.rotate(); err != nil {
						e.mu.Unlock()
						return err
					}
					if err := e.dispatchFlush(); err != nil {
						e.mu.Unlock()
						return err
					}
					if err := e.waitFlushLocked(ctx); err != nil {
						e.mu.Unlock()
						return err
					}
					e.mu.Unlock()
					continue
				}
			}
			if batchBytes <= e.opts.MemTableSize && (needsRotate || needsCapacity) && len(e.imm) > 0 {
				if err := e.waitFlushLocked(ctx); err != nil {
					e.mu.Unlock()
					return err
				}
				e.mu.Unlock()
				continue
			}
			if batchBytes <= e.opts.MemTableSize && (needsRotate || needsCapacity) && !e.active.Empty() {
				if err := e.rotate(); err != nil {
					e.mu.Unlock()
					return err
				}
				if err := e.dispatchFlush(); err != nil {
					e.mu.Unlock()
					return err
				}
				if needsCapacity {
					if err := e.waitFlushLocked(ctx); err != nil {
						e.mu.Unlock()
						return err
					}
					e.mu.Unlock()
					continue
				}
			}
		} else if e.active.Size() >= e.opts.MemTableSize {
			if err := e.rotate(); err != nil {
				e.mu.Unlock()
				return err
			}
		}
		if err := e.wal.AppendSync(b); err != nil {
			e.walErr = err
			e.mu.Unlock()
			return err
		}
		applyBatch(e.active, b)
		b.Seq = e.wal.LastSeq()
		e.seq = b.Seq
		if e.worker == nil && e.active.Size() >= e.opts.MemTableSize {
			if err := e.rotate(); err != nil {
				e.mu.Unlock()
				return err
			}
			if err := e.dispatchFlush(); err != nil {
				e.mu.Unlock()
				return err
			}
		} else if e.worker != nil && e.active.Size() >= e.opts.MemTableSize && len(e.imm) == 0 {
			if err := e.rotate(); err != nil {
				e.mu.Unlock()
				return err
			}
			if err := e.dispatchFlush(); err != nil {
				e.mu.Unlock()
				return err
			}
		}
		e.mu.Unlock()
		return nil
	}
}

// Seq commit ts terakhir.
func (e *Engine) Seq() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.seq
}

// rotate memindahkan memtable aktif ke daftar beku (tanpa flush).
// Harus memegang mu; dipakai snapshot untuk memotong tampilan.
func (e *Engine) rotate() error {
	if e.active.Empty() {
		return nil
	}
	if e.worker != nil {
		if len(e.imm) > 0 {
			return errs.New("IC1002", "kapasitas memtable immutable penuh", nil)
		}
	}
	e.imm = append(e.imm, immEntry{
		mt:       e.active,
		firstSeq: e.wal.LastSeq(),
		lastSeq:  e.wal.LastSeq(),
	})
	e.active = memtable.New(nil)
	return nil
}

// rotateAndFlush memutar memtable aktif, lalu drain flush sampai kosong.
func (e *Engine) rotateAndFlush() error {
	if e.worker != nil && len(e.imm) > 0 {
		if err := e.worker.wait(); err != nil {
			e.flushErr = err
			return err
		}
		if err := e.finishFlush(); err != nil {
			return wrapCompactionError(err)
		}
	}
	if err := e.rotate(); err != nil {
		return err
	}
	for len(e.imm) > 0 {
		if err := e.dispatchFlush(); err != nil {
			return err
		}
		if e.worker != nil {
			if err := e.worker.wait(); err != nil {
				e.flushErr = err
				return err
			}
		}
		if e.worker != nil {
			if err := e.finishFlush(); err != nil {
				if errs.Is(err, "IC6002") {
					return err
				}
				e.flushErr = err
				return err
			}
		} else if err := e.maybeCompact(); err != nil {
			e.compactErr = err
			return err
		}
	}
	return nil
}

// dispatchFlush memulai flush tertua; hanya satu pekerjaan dapat berjalan.
// Harus memegang mu.
func (e *Engine) dispatchFlush() error {
	if len(e.imm) == 0 {
		return nil
	}
	if e.worker == nil {
		if err := e.flushOldest(); err != nil {
			e.flushErr = err
			return err
		}
		if err := e.maybeCompact(); err != nil {
			e.compactErr = err
			return err
		}
		return nil
	}
	if e.worker.isRunning() {
		return nil
	}
	if e.worker.pending() {
		return nil
	}
	entry := e.imm[0]
	seg := e.wal.SegmentNum()
	return e.worker.start(func() error {
		_, err := FlushSSTable(entry.mt, e.vs, FlushOptions{
			DBUUID: e.opts.DBUUID, BitsPerKey: e.opts.BitsPerKey,
			Compression:        e.opts.CompressionByLevel[0],
			Keyring:            e.opts.Keyring,
			Rnd:                e.opts.Rnd,
			BlobThresholdBytes: e.opts.BlobThresholdBytes,
			WALNumber:          seg,
			LastSeq:            entry.lastSeq,
			writeLimiter:       e.flushLimit,
		})
		return err
	})
}

// finishFlush memublikasikan hasil flush latar sesudah manifest durabel.
// Harus memegang mu dan worker sudah selesai.
func (e *Engine) finishFlush() error {
	if e.worker == nil || len(e.imm) == 0 {
		return nil
	}
	completed, err := e.worker.takeResult()
	if err != nil {
		e.flushErr = err
		return err
	}
	if !completed {
		return errs.New("IC1002", "flush worker belum selesai", nil)
	}
	e.imm = e.imm[1:]
	if err := e.maybeCompact(); err != nil {
		e.compactErr = err
		return err
	}
	return nil
}

// flushOldest menuang memtable beku tertua ke SST L0. Harus memegang mu.
func (e *Engine) flushOldest() error {
	oldest := e.imm[0]
	seg := e.wal.SegmentNum()
	// FlushSSTable sudah mencatat LOG_NUMBER bersama NEW_FILE dalam satu edit.
	_, err := FlushSSTable(oldest.mt, e.vs, FlushOptions{
		DBUUID:             e.opts.DBUUID,
		BitsPerKey:         e.opts.BitsPerKey,
		Compression:        e.opts.CompressionByLevel[0],
		Keyring:            e.opts.Keyring,
		Rnd:                e.opts.Rnd,
		BlobThresholdBytes: e.opts.BlobThresholdBytes,
		WALNumber:          seg,
		LastSeq:            oldest.lastSeq,
	})
	if err != nil {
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
	// Pin versi agar file SST yang sedang dibaca tidak dihapus compaction
	// setelah mu dilepas. Urutan kunci tetap mu -> vs.mu (sama seperti Snapshot).
	v := e.vs.Acquire()
	e.mu.Unlock()
	defer e.vs.Release(v)
	return e.lookup(v, mts, key, SnapAll)
}

// lookup mencari versi terbaru key dengan ts <= snapTs pada versi yang sudah
// di-pin pemanggil. mts terurut terbaru dahulu. Sumber lebih baru selalu
// memuat versi lebih baru, jadi sumber pertama yang memuat versi terlihat
// menentukan hasilnya.
func (e *Engine) lookup(v *manifest.Version, mts []*memtable.Memtable, key []byte, snapTs uint64) (value []byte, found bool, err error) {
	resolver := newBlobResolver(e.fs, v.Blobs, e.opts.Keyring)
	defer resolver.Close()

	for _, mt := range mts {
		if v2, ok := mt.GetFrom(key, ^snapTs); ok {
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
				v2, tomb, found, err := e.getSST(files[i], key, snapTs, resolver)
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
			v2, tomb, found, err := e.getSST(*f, key, snapTs, resolver)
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

// BlockCacheStats mengembalikan (hits, misses, bytes) cache blok; nol bila nonaktif.
func (e *Engine) BlockCacheStats() (hits, misses, bytes int64) {
	if e.blockCache == nil {
		return 0, 0, 0
	}
	return e.blockCache.Hits(), e.blockCache.Misses(), e.blockCache.Bytes()
}

// Stats snapshot operabilitas flush latar dan write stall.
type Stats struct {
	// WriteStallCount jumlah commit yang menunggu flush latar yang berjalan.
	WriteStallCount uint64
	// WriteStallDuration akumulasi waktu tunggu commit tersebut.
	WriteStallDuration time.Duration
	// WriteStallTimeouts jumlah tunggu yang melewati WriteStallTimeout.
	WriteStallTimeouts uint64
	// WriteStallCanceled jumlah tunggu yang dibatalkan context pemanggil.
	WriteStallCanceled uint64
	// FlushBufferedBytes ukuran logis active + immutable saat snapshot.
	FlushBufferedBytes int64
	// FlushInProgress true bila worker flush latar sedang berjalan.
	FlushInProgress bool
	// CompactionInProgress true bila worker compaction latar sedang berjalan.
	CompactionInProgress bool
	// CompactionJobs jumlah job compaction latar yang selesai sukses.
	CompactionJobs uint64
}

// Stats mengembalikan snapshot metrik flush dan write stall.
func (e *Engine) Stats() Stats {
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = e.pollCompactionLocked()
	s := Stats{
		WriteStallCount:    e.stallCount,
		WriteStallDuration: e.stallDuration,
		WriteStallTimeouts: e.stallTimeouts,
		WriteStallCanceled: e.stallCanceled,
	}
	if !e.closed {
		s.FlushBufferedBytes = e.bufferedBytes()
	}
	if e.worker != nil {
		s.FlushInProgress = e.worker.isRunning()
	}
	if e.compactWorker != nil {
		s.CompactionInProgress = e.compactWorker.isRunning()
	}
	s.CompactionJobs = e.compactionJobs
	return s
}

// getSST versi terbaru kunci (snap penuh) dari satu SST; bloom menyaring
// sebelum blok. Tombstone dibedakan dari ketiadaan — pemanggil wajib
// berhenti pada tombstone (menutup versi SST lebih tua). Reader dipinjam
// dari cache engine agar tidak membuka file dan memvalidasi CRC seluruh
// file pada setiap Get; block cache dipasang sekali saat reader dibuka.
func (e *Engine) getSST(meta manifest.FileMeta, key []byte, snapTs uint64, resolver *blobResolver) (value []byte, tombstone, found bool, err error) {
	r, release, err := e.getReaderCache().acquire(meta.FileID)
	if err != nil {
		return nil, false, false, err
	}
	defer release()
	value, kind, found, err := r.GetVisibleKind(key, snapTs)
	if err != nil || !found {
		return nil, false, false, err
	}
	switch kind {
	case sstable.KindTombstone:
		return nil, true, true, nil
	case sstable.KindValue:
		return value, false, true, nil
	case sstable.KindBlobPtr:
		resolved, rerr := resolver.Resolve(key, value)
		if rerr != nil {
			return nil, false, false, rerr
		}
		return resolved, false, true, nil
	default:
		return nil, false, false, errs.New("IC1001", "kind entri SST tidak dikenal", nil)
	}
}

// Snapshot memotong tampilan konsisten: memtable aktif dibekukan,
// versi dipinjam. Release membebaskan.
func (e *Engine) Snapshot() (*Snapshot, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, errs.New("IC4002", "engine sudah ditutup", nil)
	}
	if e.worker != nil {
		// Snapshot mempertahankan pointer memtable; timestamp menyaring commit
		// setelah titik potong. Tidak perlu menunggu I/O worker.
	} else if err := e.rotate(); err != nil {
		return nil, err
	}
	srcs := make([]*memtable.Memtable, 0, len(e.imm)+1)
	srcs = append(srcs, e.active)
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
	release sync.Once
}

// Seq commit terakhir yang terlihat oleh snapshot; 0 berarti DB kosong.
func (s *Snapshot) Seq() uint64 { return s.snapTs }

// Release mengembalikan pinjaman versi (file lama boleh terhapus).
// Idempoten: pelepasan ganda tidak boleh mengurangi pin snapshot lain
// pada versi yang sama, karena file di bawahnya akan terhapus.
func (s *Snapshot) Release() {
	s.release.Do(func() { s.e.vs.Release(s.version) })
}

// Get mencari nilai key pada titik snapshot tanpa membuka iterator.
// Tombstone dilaporkan sebagai found=false.
func (s *Snapshot) Get(key []byte) (value []byte, found bool, err error) {
	return s.e.lookup(s.version, s.mems, key, s.snapTs)
}

// NewIterator iterator gabungan snapshot. lower/upper opsional
// (setengah-terbuka: lower ≤ kunci < upper). Iterator belum terposisi —
// panggil First() (kontrak EMBEDDED_API.md).
func (s *Snapshot) NewIterator(lower, upper []byte) (*MergeIter, error) {
	m, err := mergeWithCache(s.e.fs, s.version, s.mems, s.snapTs, true, s.e.opts.Keyring, s.e.blockCache, s.e.getReaderCache())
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
	if e.worker != nil {
		if len(e.imm) > 0 {
			if werr := e.worker.wait(); err == nil {
				err = werr
			}
			if werr := e.finishFlush(); err == nil {
				err = werr
			}
		}
	}
	if e.compactWorker != nil {
		_ = e.compactWorker.wait()
		if done, werr := e.compactWorker.takeResult(); done {
			if werr != nil {
				if e.compactErr == nil {
					e.compactErr = werr
				}
			} else {
				e.compactionJobs++
			}
		}
	}
	if werr := e.wal.Close(); err == nil {
		err = werr
	}
	if lerr := e.log.Close(); err == nil {
		err = lerr
	}
	if rerr := e.getReaderCache().Close(); err == nil {
		err = rerr
	}
	if err == nil && e.compactErr != nil {
		err = wrapCompactionError(e.compactErr)
	}
	return err
}

// MaxBatchBytes mengembalikan batas ukuran satu batch commit dalam byte
// ketika worker flush latar aktif; 0 berarti tidak dibatasi.
func (e *Engine) MaxBatchBytes() int64 {
	if e == nil {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.worker == nil {
		return 0
	}
	return e.opts.MaxFlushBytes
}
