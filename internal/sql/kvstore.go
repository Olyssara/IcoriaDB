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

// MaxBatchBytes meneruskan kapasitas batch engine ke batas transaksi SQL.
func (s *KVStore) MaxBatchBytes() int64 {
	if s == nil || s.DB == nil {
		return 0
	}
	return s.DB.MaxBatchBytes()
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
	_, err := s.ApplySeq(ctx, puts, deletes)
	return err
}

// ApplySeq seperti Apply dan mengembalikan nomor commit (lihat SeqApplier).
func (s *KVStore) ApplySeq(ctx context.Context, puts []KeyValue, deletes [][]byte) (uint64, error) {
	if len(puts) == 0 && len(deletes) == 0 {
		return 0, nil
	}
	b := s.DB.NewBatch()
	for _, p := range puts {
		b.Put(p.Key, p.Value)
	}
	for _, k := range deletes {
		b.Delete(k)
	}
	err := s.DB.ApplyContext(ctx, b)
	return b.Seq(), err
}

// OpenView memotong tampilan konsisten; pemanggil wajib memanggil Release.
func (s *KVStore) OpenView() (ReadView, error) {
	if s == nil || s.DB == nil {
		return nil, errs.New("IC2004", "DB KV nil", nil)
	}
	snap, err := s.DB.NewSnapshot()
	if err != nil {
		return nil, err
	}
	return &kvView{snap: snap}, nil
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
	if err := ctx.Err(); err != nil {
		return err
	}
	view, err := s.OpenView()
	if err != nil {
		return err
	}
	defer view.Release()
	return view.ScanRange(ctx, lower, upper, fn)
}

// kvView ReadView di atas kv.Snapshot.
type kvView struct {
	snap *kv.Snapshot
}

func (v *kvView) Seq() uint64 { return v.snap.Seq() }

func (v *kvView) Release() { v.snap.Release() }

func (v *kvView) Get(key []byte) ([]byte, bool, error) {
	val, err := v.snap.Get(key)
	if errors.Is(err, kv.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return val, true, nil
}

func (v *kvView) ScanPrefix(ctx context.Context, prefix []byte, fn func(key, value []byte) (bool, error)) error {
	return v.ScanRange(ctx, prefix, PrefixEnd(prefix), fn)
}

func (v *kvView) ScanRange(ctx context.Context, lower, upper []byte, fn func(key, value []byte) (bool, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	it, err := v.snap.NewIterator(lower, upper)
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
