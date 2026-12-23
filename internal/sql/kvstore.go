package sql

import (
	"context"
	"errors"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/kv"
)

// KVStore adaptor Store di atas database KV embedded (kv.DB). Satu batch
// Apply dipetakan ke kv.Batch sehingga atomik dan durabel lewat WAL.
type KVStore struct {
	DB *kv.DB
}

// Get membaca kunci dari kv.DB.
func (s *KVStore) Get(key []byte) ([]byte, bool, error) {
	v, err := s.DB.Get(key)
	if errors.Is(err, kv.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return v, true, nil
}

// Apply menulis puts dan deletes sebagai satu kv.Batch atomik.
// Operasi kosong tidak menyentuh WAL.
func (s *KVStore) Apply(ctx context.Context, puts []KeyValue, deletes [][]byte) error {
	if len(puts) == 0 && len(deletes) == 0 {
		return nil
	}
	b := s.DB.NewBatch()
	for _, p := range puts {
		b.Put(p.Key, p.Value)
	}
	for _, k := range deletes {
		b.Delete(k)
	}
	return s.DB.ApplyContext(ctx, b)
}

// ScanPrefix memindai seluruh entri dengan awalan prefix dalam urutan
// kunci menaik. Snapshot dipakai agar hasil konsisten; callback harus
// menyalin key/value yang disimpan setelah kembali. Mengembalikan false
// dari callback menghentikan iterasi lebih awal tanpa error.
func (s *KVStore) ScanPrefix(ctx context.Context, prefix []byte, fn func(key, value []byte) (bool, error)) error {
	return s.ScanRange(ctx, prefix, PrefixEnd(prefix), fn)
}

// ScanRange memindai entri dengan lower <= kunci < upper dalam urutan
// menaik memakai snapshot. upper nil berarti tanpa batas atas.
func (s *KVStore) ScanRange(ctx context.Context, lower, upper []byte, fn func(key, value []byte) (bool, error)) error {
	if s == nil || s.DB == nil {
		return errs.New("IC2004", "DB KV nil", nil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	snap, err := s.DB.NewSnapshot()
	if err != nil {
		return err
	}
	defer snap.Release()
	it, err := snap.NewIterator(lower, upper)
	if err != nil {
		return err
	}
	defer it.Close()
	for it.First(); it.Valid(); it.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		cont, err := fn(it.Key(), it.Value())
		if err != nil {
			return err
		}
		if !cont {
			break
		}
	}
	return it.Err()
}
