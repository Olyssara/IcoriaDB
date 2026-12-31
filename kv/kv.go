// Package kv API key-value publik IcoriaDB (docs/EMBEDDED_API.md).
// Engine dapat dipakai sebagai library tanpa server SQL.
//
// Kontrak: seluruh method DB aman lintas goroutine; Batch, Snapshot,
// dan iterator satu pemilik. Setelah Close, method mengembalikan
// ErrClosed.
package kv

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/config"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/engine"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

// Error publik — gunakan errors.Is.
var (
	// ErrNotFound kunci tidak ada (termasuk yang terhapus).
	ErrNotFound = errors.New("kv: tidak ditemukan")
	// ErrClosed database sudah ditutup.
	ErrClosed = errors.New("kv: database tertutup")
	// ErrLocked data dir dipakai proses lain (LOCK).
	ErrLocked = errors.New("kv: data dir terkunci")
	// ErrCorruption data tidak dapat dipulihkan — kondisi fatal.
	ErrCorruption = errors.New("kv: data korup")
	// ErrIO kegagalan I/O (disk penuh, dsb.).
	ErrIO = errors.New("kv: kesalahan I/O")
	// ErrWriteStall timeout menunggu antrean flush penuh; commit dapat diulang.
	ErrWriteStall = errors.New("kv: timeout write stall")
)

// mapErr menerjemahkan kode internal ke sentinel publik.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errs.Is(err, "IC1001"), errs.Is(err, "IC1002"), errs.Is(err, "IC1003"):
		return fmt.Errorf("%w: %w", ErrCorruption, err) // Go 1.20+: dua %w
	case errs.Is(err, "IC1005"):
		return err
	case errs.Is(err, "IC1004"):
		return fmt.Errorf("%w: %w", ErrIO, err)
	case errs.Is(err, "IC4002"):
		return fmt.Errorf("%w: %w", ErrClosed, err)
	case errs.Is(err, "IC6003"):
		return fmt.Errorf("%w: %w", ErrWriteStall, err)
	}
	return err
}

// Durabilitas WAL (EMBEDDED_API.md).
const (
	// SyncAlways fsync tiap commit (default, aman crash).
	SyncAlways = true
	// SyncNone tidak pernah fsync — hanya untuk pengujian performa.
	SyncNone = false
)

// Jenis kompresi data block SST untuk Options.CompressionByLevel.
const (
	CompressionNone = byte(0)
	CompressionLZ4  = byte(1)
	CompressionZSTD = byte(2)
)

// Options pembukaan database.
type Options struct {
	// MemTableSize batas memtable sebelum flush (default 16 MB).
	MemTableSize int64
	// BackgroundFlush dipertahankan untuk kompatibilitas. Worker flush latar
	// aktif secara default; gunakan DisableBackgroundFlush untuk memaksa
	// flush sinkron (kompatibilitas perilaku lama).
	BackgroundFlush bool
	// DisableBackgroundFlush memaksa flush sinkron. Saat aktif, compaction
	// latar juga tidak berjalan dan WriteStallTimeout positif ditolak.
	DisableBackgroundFlush bool
	// BackgroundCompaction dipertahankan untuk kompatibilitas. Compaction
	// latar aktif secara default bersama flush latar; gunakan
	// DisableBackgroundCompaction untuk memaksa compaction sinkron.
	// Nilai true bersama DisableBackgroundFlush tetap ditolak IC2004.
	BackgroundCompaction bool
	// DisableBackgroundCompaction memaksa compaction sinkron sementara
	// flush latar tetap berjalan.
	DisableBackgroundCompaction bool
	// MaxFlushBytes batas logis active + immutable; 0 = 2*MemTableSize.
	// Berlaku saat worker flush latar aktif.
	MaxFlushBytes int64
	// WriteStallTimeout batas tunggu commit saat antrean flush latar penuh.
	// 0 = tanpa batas (default); berlaku saat flush latar aktif (default,
	// nonaktif dengan DisableBackgroundFlush).
	// Timeout dibungkus ErrWriteStall dan commit dapat diulang.
	WriteStallTimeout time.Duration
	// SyncAlways fsync WAL tiap commit (default true). false hanya
	// untuk pengujian — commit bisa hilang saat crash.
	SyncAlways bool
	// FS filesystem kustom (uji fault injection); nil = os pada Dir.
	FS vfs.FS
	// BitsPerKey bloom filter (0 = default 10).
	BitsPerKey int
	// BlockCacheBytes anggaran payload block cache SST; metadata menambah overhead.
	// Nilai 0 menonaktifkan cache.
	// Cache berbagi blok data plaintext terdekompresi antar Get/iterator.
	BlockCacheBytes int64
	// CompressionByLevel memilih kompresi data block SST per level.
	// Gunakan CompressionNone, CompressionLZ4, atau CompressionZSTD; default seluruh level none.
	CompressionByLevel [engine.NumLevels]byte
	// CompactionMemoryBytes batas logis memori kerja satu job compaction
	// (estimasi akuntansi engine, bukan batas RSS). 0 = tanpa batas lama.
	CompactionMemoryBytes int64
	// BlobThresholdBytes > 0 memisahkan nilai besar ke blob log (value
	// separation) dan menjalankannya lewat compaction; 0 = inline (default).
	BlobThresholdBytes int
	// MasterKey 32 byte untuk enkripsi at-rest wajib (WAL, manifest, SST,
	// blob). Simpan di luar data dir (mis. file 0400 di /etc/icoriadb/).
	// Kosong ditolak kecuali InsecureNoEncryption true.
	MasterKey []byte
	// KEKVersion versi KEK; 0 = 1.
	KEKVersion uint32
	// InsecureNoEncryption membuka database mode plaintext eksplisit
	// (uji/pengembangan/migrasi). Ditolak pada profil high/non-loopback
	// oleh pembaca konfigurasi server/CLI.
	InsecureNoEncryption bool
	// AllowPlaintextMigration mengizinkan Keyring membuka manifest/WAL
	// plaintext lama untuk ditulis ulang terenkripsi oleh migrasi.
	AllowPlaintextMigration bool
	// AutoMemoryProfile mendeteksi RAM sadar cgroup, memilih profil S/M/L,
	// menerapkan GOMEMLIMIT proses (~85% RAM), dan mengisi MemTableSize
	// serta BlockCacheBytes yang nol. Nilai eksplisit nonzero menang.
	// Deteksi RAM yang gagal menggagalkan Open dengan IC6002.
	AutoMemoryProfile bool
	// TotalRAMBytes override deteksi RAM untuk AutoMemoryProfile (0 = deteksi).
	// Nilai negatif ditolak; tidak boleh diisi tanpa AutoMemoryProfile.
	TotalRAMBytes int64
}

// DB database embedded.
type DB struct {
	fs            vfs.FS
	e             *engine.Engine
	lock          *lockFile
	keyring       *crypto.Keyring
	memoryProfile string
	memoryLimit   int64
	memTableSize  int64
	blockCache    int64
}

// MaxBatchBytes mengembalikan kapasitas maksimum satu batch commit dalam
// byte saat flush latar aktif; 0 berarti tanpa batas engine.
func (db *DB) MaxBatchBytes() int64 {
	if db == nil || db.e == nil {
		return 0
	}
	return db.e.MaxBatchBytes()
}

// MemoryProfile mengembalikan profil auto memori S/M/L, atau "" bila
// AutoMemoryProfile tidak dipakai.
func (db *DB) MemoryProfile() string { return db.memoryProfile }

// MemoryLimitBytes mengembalikan target GOMEMLIMIT yang diterapkan oleh
// AutoMemoryProfile, atau 0 bila tidak dipakai.
func (db *DB) MemoryLimitBytes() int64 { return db.memoryLimit }

// Open membuka (atau membuat) database di dir.
func Open(dir string, opts *Options) (*DB, error) {
	if opts == nil {
		opts = &Options{}
	}
	if opts.TotalRAMBytes != 0 && !opts.AutoMemoryProfile {
		return nil, errs.New("IC2004", "TotalRAMBytes memerlukan AutoMemoryProfile", nil)
	}
	if opts.BlobThresholdBytes < 0 {
		return nil, errs.New("IC2004", "BlobThresholdBytes tidak boleh negatif", nil)
	}
	if len(opts.MasterKey) == 0 && !opts.InsecureNoEncryption {
		return nil, errs.New("IC7002", "enkripsi at-rest wajib: MasterKey diperlukan (atau InsecureNoEncryption eksplisit)", nil)
	}
	if len(opts.MasterKey) != 0 && opts.InsecureNoEncryption {
		return nil, errs.New("IC2004", "MasterKey dan InsecureNoEncryption tidak boleh dipakai bersamaan", nil)
	}
	if len(opts.MasterKey) != 0 && len(opts.MasterKey) != 32 {
		return nil, errs.New("IC7002", "master key harus 32 byte", nil)
	}
	if opts.BackgroundCompaction && opts.DisableBackgroundCompaction {
		return nil, errs.New("IC2004", "BackgroundCompaction dan DisableBackgroundCompaction tidak boleh bersamaan", nil)
	}
	backgroundFlush := !opts.DisableBackgroundFlush
	if opts.BackgroundCompaction && !backgroundFlush {
		return nil, errs.New("IC2004", "BackgroundCompaction memerlukan BackgroundFlush (aktif secara default)", nil)
	}
	backgroundCompaction := backgroundFlush && !opts.DisableBackgroundCompaction
	if opts.AllowPlaintextMigration {
		// Migrasi enkripsi menulis ulang seluruh SST secara sinkron.
		backgroundFlush = false
		backgroundCompaction = false
	}
	var budget config.MemoryBudget
	memTableSize := opts.MemTableSize
	blockCacheBytes := opts.BlockCacheBytes
	if opts.AutoMemoryProfile {
		ram := opts.TotalRAMBytes
		if ram == 0 {
			detected, err := config.DetectTotalRAM()
			if err != nil {
				return nil, err
			}
			ram = detected
		}
		var err error
		budget, err = config.AutoMemoryBudget(ram)
		if err != nil {
			return nil, err
		}
		if memTableSize == 0 {
			memTableSize = budget.MemTableSize
		}
		if blockCacheBytes == 0 {
			blockCacheBytes = budget.BlockCacheBytes
		}
	}
	fs := opts.FS
	if fs == nil {
		os, err := vfs.NewOS(dir)
		if err != nil {
			return nil, mapErr(err)
		}
		fs = os
	}
	lock, err := acquireLock(fs)
	if err != nil {
		return nil, err
	}
	var keyring *crypto.Keyring
	var rnd env.Rand
	var workerEnv env.Env
	if backgroundFlush {
		realEnv, err := env.NewRealWithFS(fs)
		if err != nil {
			_ = lock.release(fs)
			return nil, mapErr(err)
		}
		workerEnv = realEnv
	}
	if len(opts.MasterKey) != 0 {
		rnd, err = env.NewCryptoRand()
		if err != nil {
			_ = lock.release(fs)
			return nil, mapErr(err)
		}
		version := opts.KEKVersion
		if version == 0 {
			version = 1
		}
		keyring, err = crypto.NewKeyring(opts.MasterKey, version, rnd)
		if err != nil {
			_ = lock.release(fs)
			return nil, mapErr(err)
		}
	}
	e, err := engine.Open(fs, engine.Options{
		MemTableSize:                memTableSize,
		MaxFlushBytes:               opts.MaxFlushBytes,
		WriteStallTimeout:           opts.WriteStallTimeout,
		SyncAlways:                  opts.SyncAlways,
		BitsPerKey:                  opts.BitsPerKey,
		BlockCacheBytes:             blockCacheBytes,
		CompressionByLevel:          opts.CompressionByLevel,
		CompactionMemoryBytes:       opts.CompactionMemoryBytes,
		BlobThresholdBytes:          opts.BlobThresholdBytes,
		DisableBackgroundCompaction: !backgroundCompaction,
		Keyring:                     keyring,
		InsecureNoEncryption:        opts.InsecureNoEncryption,
		AllowPlaintextMigration:     opts.AllowPlaintextMigration,
		Rnd:                         rnd,
		Env:                         workerEnv,
	})
	if err != nil {
		if keyring != nil {
			keyring.Zeroize()
		}
		_ = lock.release(fs)
		return nil, mapErr(err)
	}
	db := &DB{
		fs:           fs,
		e:            e,
		lock:         lock,
		keyring:      keyring,
		memTableSize: memTableSize,
		blockCache:   blockCacheBytes,
	}
	if opts.AutoMemoryProfile {
		config.ApplyGOMEMLIMIT(budget)
		db.memoryProfile = string(budget.Profile)
		db.memoryLimit = budget.MemoryLimitBytes
	}
	return db, nil
}

// Put tulis satu kunci (atomik, tahan crash).
func (db *DB) Put(key, value []byte) error {
	return db.PutContext(context.Background(), key, value)
}

// PutContext seperti Put, tetapi dapat dibatalkan saat menunggu write stall.
func (db *DB) PutContext(ctx context.Context, key, value []byte) error {
	b := db.NewBatch()
	b.Put(key, value)
	return db.ApplyContext(ctx, b)
}

// Delete hapus satu kunci.
func (db *DB) Delete(key []byte) error {
	return db.DeleteContext(context.Background(), key)
}

// DeleteContext seperti Delete, tetapi dapat dibatalkan saat write stall.
func (db *DB) DeleteContext(ctx context.Context, key []byte) error {
	b := db.NewBatch()
	b.Delete(key)
	return db.ApplyContext(ctx, b)
}

// Get nilai kunci; ErrNotFound bila tidak ada.
func (db *DB) Get(key []byte) ([]byte, error) {
	v, found, err := db.e.Get(key)
	if err != nil {
		return nil, mapErr(err)
	}
	if !found {
		return nil, ErrNotFound
	}
	return v, nil
}

// Batch kumpulan operasi atomik (satu pemilik).
type Batch struct {
	ops []wal.Op
	seq uint64
}

// NewBatch batch kosong.
func (db *DB) NewBatch() *Batch { return &Batch{} }

// Put tambah operasi tulis.
func (b *Batch) Put(key, value []byte) {
	b.ops = append(b.ops, wal.OpPut(1, key, value))
}

// Delete tambah operasi hapus.
func (b *Batch) Delete(key []byte) {
	b.ops = append(b.ops, wal.OpDelete(1, key))
}

// Len jumlah operasi.
func (b *Batch) Len() int { return len(b.ops) }

// Reset kosongkan untuk dipakai ulang.
func (b *Batch) Reset() { b.ops, b.seq = b.ops[:0], 0 }

// Seq nomor commit batch setelah Apply; naik ketat antar commit dan tetap
// berlanjut setelah DB dibuka ulang. 0 berarti batch belum terlihat pembaca.
// Seq bisa bukan nol walaupun Apply mengembalikan error, yaitu bila batch
// sudah ter-commit dan yang gagal adalah pemeliharaan sesudahnya.
func (b *Batch) Seq() uint64 { return b.seq }

// Apply commit batch: semua atau tidak sama sekali. Nilai kembali nil =
// dijamin bertahan crash.
func (db *DB) Apply(b *Batch) error {
	return db.ApplyContext(context.Background(), b)
}

// ApplyContext seperti Apply, tetapi pembatalan context menghentikan
// tunggu write stall tanpa menandai database gagal. errors.Is(err,
// context.Canceled/DeadlineExceeded) tetap dapat diperiksa pemanggil.
func (db *DB) ApplyContext(ctx context.Context, b *Batch) error {
	wb := &wal.Batch{Ops: b.ops}
	err := db.e.CommitContext(ctx, wb)
	b.seq = 0
	// WAL mengisi wb.Seq sebelum menulis; engine baru memajukan seq-nya
	// setelah batch durabel dan terpasang di memtable.
	if err == nil || db.e.Seq() >= wb.Seq {
		b.seq = wb.Seq
	}
	return mapErr(err)
}

// GCBlobs menjalankan garbage collection blob log (nilai besar yang
// dipisahkan ke blob/*.blob) dan mengembalikan jumlah job GC yang
// dijalankan. Aman dipanggil saat ada snapshot; file lama dipertahankan
// sampai snapshot dilepas.
func (db *DB) GCBlobs() (int, error) {
	n, err := db.e.GCBlobs()
	return n, mapErr(err)
}

// EncryptAtRest memigrasikan database plaintext lama ke enkripsi at-rest
// penuh. Database harus dibuka dengan MasterKey dan
// AllowPlaintextMigration=true. Aman dipanggil berulang.
func (db *DB) EncryptAtRest() error {
	return mapErr(db.e.EncryptAtRest())
}

// Snapshot tampilan konsisten pada satu titik.
type Snapshot struct {
	s *engine.Snapshot
}

// NewSnapshot memotong tampilan saat ini. Panggil Release saat selesai
// agar file lama boleh dibersihkan.
func (db *DB) NewSnapshot() (*Snapshot, error) {
	s, err := db.e.Snapshot()
	if err != nil {
		return nil, mapErr(err)
	}
	return &Snapshot{s: s}, nil
}

// Get nilai pada titik snapshot.
func (s *Snapshot) Get(key []byte) ([]byte, error) {
	v, found, err := s.s.Get(key)
	if err != nil {
		return nil, mapErr(err)
	}
	if !found {
		return nil, ErrNotFound
	}
	return v, nil
}

// NewIterator iterator snapshot dengan bounds setengah-terbuka
// (lower ≤ kunci < upper; nil = tanpa batas).
func (s *Snapshot) NewIterator(lower, upper []byte) (*Iterator, error) {
	m, err := s.s.NewIterator(lower, upper)
	if err != nil {
		return nil, mapErr(err)
	}
	return &Iterator{m: m}, nil
}

// Seq nomor commit terakhir yang terlihat snapshot. Batch dengan
// Batch.Seq() <= Seq() terlihat, sisanya tidak.
func (s *Snapshot) Seq() uint64 { return s.s.Seq() }

// Release bebaskan snapshot.
func (s *Snapshot) Release() { s.s.Release() }

// Iterator iterator snapshot (satu pemilik).
type Iterator struct {
	m *engine.MergeIter
}

// Key kunci saat ini — sah sampai Next berikutnya.
func (it *Iterator) Key() []byte { return it.m.Key().User }

// Value nilai saat ini (nil = tombstone) — sah sampai Next berikutnya.
func (it *Iterator) Value() []byte { return it.m.Value() }

// Valid true bila masih ada entri.
func (it *Iterator) Valid() bool { return it.m.Valid() }

// Next maju satu.
func (it *Iterator) Next() { it.m.Next() }

// First mundur ke awal rentang.
func (it *Iterator) First() { it.m.First() }

// SeekGE memposisikan ke kunci pertama >= key dalam batas iterator.
// Mengembalikan true bila ada entri; setelah false iterator tidak valid.
func (it *Iterator) SeekGE(key []byte) bool { return it.m.SeekGE(key) }

// Err error iterasi (SST korup, dsb.).
func (it *Iterator) Err() error { return mapErr(it.m.Err()) }

// Close tutup iterator.
func (it *Iterator) Close() { it.m.Close() }

// Stats snapshot metrik flush dan write stall database.
type Stats struct {
	WriteStallCount      uint64
	WriteStallDuration   time.Duration
	WriteStallTimeouts   uint64
	WriteStallCanceled   uint64
	FlushBufferedBytes   int64
	FlushInProgress      bool
	CompactionInProgress bool
	CompactionJobs       uint64
}

// Stats mengembalikan snapshot metrik operabilitas flush/write stall.
func (db *DB) Stats() Stats {
	s := db.e.Stats()
	return Stats{
		WriteStallCount:      s.WriteStallCount,
		WriteStallDuration:   s.WriteStallDuration,
		WriteStallTimeouts:   s.WriteStallTimeouts,
		WriteStallCanceled:   s.WriteStallCanceled,
		FlushBufferedBytes:   s.FlushBufferedBytes,
		FlushInProgress:      s.FlushInProgress,
		CompactionInProgress: s.CompactionInProgress,
		CompactionJobs:       s.CompactionJobs,
	}
}

// Close flush + tutup database dan lepaskan kunci.
func (db *DB) Close() error {
	err := mapErr(db.e.Close())
	if db.keyring != nil {
		db.keyring.Zeroize()
		db.keyring = nil
	}
	if db.lock != nil {
		if lerr := db.lock.release(db.fs); err == nil && lerr != nil {
			err = mapErr(lerr)
		}
	}
	return err
}
