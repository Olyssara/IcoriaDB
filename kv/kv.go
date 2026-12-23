// Package kv API key-value publik IcoriaDB (docs/EMBEDDED_API.md).
// Engine dapat dipakai sebagai library tanpa server SQL.
//
// Kontrak: seluruh method DB aman lintas goroutine; Batch, Snapshot,
// dan iterator satu pemilik. Setelah Close, method mengembalikan
// ErrClosed.
package kv

import (
	"bytes"
	"errors"
	"fmt"
	"time"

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
	CompressionZSTD = byte(2)
)

// Options pembukaan database.
type Options struct {
	// MemTableSize batas memtable sebelum flush (default 16 MB).
	MemTableSize int64
	// BackgroundFlush mengaktifkan satu worker flush latar. Saat satu
	// memtable immutable tertahan, commit menunggu batas byte tersedia.
	BackgroundFlush bool
	// MaxFlushBytes batas logis active + immutable; 0 = 2*MemTableSize.
	// Hanya berlaku saat BackgroundFlush aktif.
	MaxFlushBytes int64
	// WriteStallTimeout batas tunggu commit saat antrean flush latar penuh.
	// 0 = tanpa batas (default); hanya berlaku saat BackgroundFlush aktif.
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
	// Gunakan CompressionNone atau CompressionZSTD; default seluruh level none.
	CompressionByLevel [engine.NumLevels]byte
	// CompactionMemoryBytes batas logis memori kerja satu job compaction
	// (estimasi akuntansi engine, bukan batas RSS). 0 = tanpa batas lama.
	CompactionMemoryBytes int64
	// MasterKey 32 byte mengaktifkan enkripsi SST; simpan di luar data dir.
	// Kosong mempertahankan mode plaintext lama (belum aman untuk produksi).
	MasterKey []byte
	// KEKVersion versi KEK; 0 = 1.
	KEKVersion uint32
}

// DB database embedded.
type DB struct {
	fs      vfs.FS
	e       *engine.Engine
	lock    *lockFile
	keyring *crypto.Keyring
}

// Open membuka (atau membuat) database di dir.
func Open(dir string, opts *Options) (*DB, error) {
	if opts == nil {
		opts = &Options{}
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
	if opts.BackgroundFlush {
		realEnv, err := env.NewReal(dir)
		if err != nil {
			_ = lock.release(fs)
			return nil, mapErr(err)
		}
		workerEnv = realEnv
	}
	if len(opts.MasterKey) != 0 {
		if len(opts.MasterKey) != 32 {
			_ = lock.release(fs)
			return nil, errs.New("IC7002", "master key harus 32 byte", nil)
		}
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
		MemTableSize:          opts.MemTableSize,
		MaxFlushBytes:         opts.MaxFlushBytes,
		WriteStallTimeout:     opts.WriteStallTimeout,
		SyncAlways:            opts.SyncAlways,
		BitsPerKey:            opts.BitsPerKey,
		BlockCacheBytes:       opts.BlockCacheBytes,
		CompressionByLevel:    opts.CompressionByLevel,
		CompactionMemoryBytes: opts.CompactionMemoryBytes,
		Keyring:               keyring,
		Rnd:                   rnd,
		Env:                   workerEnv,
	})
	if err != nil {
		if keyring != nil {
			keyring.Zeroize()
		}
		_ = lock.release(fs)
		return nil, mapErr(err)
	}
	return &DB{fs: fs, e: e, lock: lock, keyring: keyring}, nil
}

// Put tulis satu kunci (atomik, tahan crash).
func (db *DB) Put(key, value []byte) error {
	b := db.NewBatch()
	b.Put(key, value)
	return db.Apply(b)
}

// Delete hapus satu kunci.
func (db *DB) Delete(key []byte) error {
	b := db.NewBatch()
	b.Delete(key)
	return db.Apply(b)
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
func (b *Batch) Reset() { b.ops = b.ops[:0] }

// Apply commit batch: semua atau tidak sama sekali. Nilai kembali nil =
// dijamin bertahan crash.
func (db *DB) Apply(b *Batch) error {
	return mapErr(db.e.Commit(&wal.Batch{Ops: b.ops}))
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
	// snapshot iterasi-only Fase 1: Get lewat iterator tunggal
	it, err := s.NewIterator(nil, nil)
	if err != nil {
		return nil, err
	}
	defer func() { it.Close() }()
	for it.First(); it.Valid(); it.Next() {
		c := bytes.Compare(it.Key(), key)
		if c == 0 {
			return it.Value(), nil
		}
		if c > 0 {
			break
		}
	}
	if err := it.Err(); err != nil {
		return nil, err
	}
	return nil, ErrNotFound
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
	WriteStallCount    uint64
	WriteStallDuration time.Duration
	WriteStallTimeouts uint64
	FlushBufferedBytes int64
	FlushInProgress    bool
}

// Stats mengembalikan snapshot metrik operabilitas flush/write stall.
func (db *DB) Stats() Stats {
	s := db.e.Stats()
	return Stats{
		WriteStallCount:    s.WriteStallCount,
		WriteStallDuration: s.WriteStallDuration,
		WriteStallTimeouts: s.WriteStallTimeouts,
		FlushBufferedBytes: s.FlushBufferedBytes,
		FlushInProgress:    s.FlushInProgress,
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
