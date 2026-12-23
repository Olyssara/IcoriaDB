package sql

import (
	"context"
	"errors"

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
