package bench

import (
	"bytes"
	"strconv"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/kv"
)

func preloadMem(tb testing.TB, db *kv.DB, n int, value []byte) [][]byte {
	tb.Helper()
	keys := make([][]byte, n)
	for i := 0; i < n; i++ {
		keys[i] = newKey(i)
	}
	batch := db.NewBatch()
	for i, k := range keys {
		batch.Put(k, value)
		if batch.Len() == defaultBatchSize || i == len(keys)-1 {
			if err := db.Apply(batch); err != nil {
				tb.Fatalf("preload: %v", err)
			}
			batch.Reset()
		}
	}
	return keys
}

// BenchmarkMicro_PutMemtable mengukur Put dengan WAL + memtable pada
// MemFS tanpa flush/fsync; cocok untuk memantau biaya CPU jalur tulis.
func BenchmarkMicro_PutMemtable(b *testing.B) {
	fs := vfs.NewMem()
	db := openBenchDB(b, "data", &kv.Options{
		FS:                   fs,
		MemTableSize:         1 << 30,
		InsecureNoEncryption: true,
		SyncAlways:           false,
	})
	key := []byte("bench-key")
	value := bytes.Repeat([]byte("v"), defaultValueSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := db.Put(key, value); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	if err := db.Close(); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkMicro_GetMemtable mengukur Get dari memtable (tanpa SST).
func BenchmarkMicro_GetMemtable(b *testing.B) {
	fs := vfs.NewMem()
	db := openBenchDB(b, "data", &kv.Options{
		FS:                   fs,
		MemTableSize:         1 << 30,
		InsecureNoEncryption: true,
		SyncAlways:           false,
	})
	value := bytes.Repeat([]byte("v"), defaultValueSize)
	keys := preloadMem(b, db, 2000, value)
	rng := newBenchRNG(1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		k := keys[int(rng.next()%uint64(len(keys)))]
		if _, err := db.Get(k); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	if err := db.Close(); err != nil {
		b.Fatal(err)
	}
}

// reopenSST membuat database berisi SST (memtable terakhir di-flush
// lewat Close lalu dibuka ulang) untuk benchmark Get/scan.
func reopenSST(b *testing.B, cacheBytes int64) (*kv.DB, [][]byte) {
	b.Helper()
	fs := vfs.NewMem()
	value := bytes.Repeat([]byte("v"), defaultValueSize)
	opts := &kv.Options{
		FS:                   fs,
		MemTableSize:         64 << 10,
		InsecureNoEncryption: true,
		SyncAlways:           false,
	}
	db := openBenchDB(b, "data", opts)
	keys := preloadMem(b, db, 2000, value)
	if err := db.Close(); err != nil {
		b.Fatal(err)
	}
	opts.BlockCacheBytes = cacheBytes
	db = openBenchDB(b, "data", opts)
	return db, keys
}

func BenchmarkMicro_GetSST(b *testing.B) {
	for _, tc := range []struct {
		name  string
		cache int64
	}{
		{name: "cache-off", cache: 0},
		{name: "cache-on", cache: 1 << 20},
	} {
		b.Run(tc.name, func(b *testing.B) {
			db, keys := reopenSST(b, tc.cache)
			rng := newBenchRNG(2)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				k := keys[int(rng.next()%uint64(len(keys)))]
				if _, err := db.Get(k); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			if err := db.Close(); err != nil {
				b.Fatal(err)
			}
		})
	}
}

// BenchmarkMicro_SnapshotGetSST mengukur pembacaan titik lewat snapshot;
// harus sebanding dengan GetSST, tidak tumbuh linear dengan jumlah kunci.
func BenchmarkMicro_SnapshotGetSST(b *testing.B) {
	db, keys := reopenSST(b, 1<<20)
	snap, err := db.NewSnapshot()
	if err != nil {
		b.Fatal(err)
	}
	rng := newBenchRNG(2)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		k := keys[int(rng.next()%uint64(len(keys)))]
		if _, err := snap.Get(k); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	snap.Release()
	if err := db.Close(); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkMicro_ScanSeek mengukur scan 100 entri dari snapshot dengan
// SeekGE pada SST (pola operasi scan YCSB E).
func BenchmarkMicro_ScanSeek(b *testing.B) {
	db, keys := reopenSST(b, 0)
	rng := newBenchRNG(3)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		lower := keys[int(rng.next()%uint64(len(keys)))]
		snap, err := db.NewSnapshot()
		if err != nil {
			b.Fatal(err)
		}
		it, err := snap.NewIterator(lower, nil)
		if err != nil {
			snap.Release()
			b.Fatal(err)
		}
		if it.SeekGE(lower) {
			for n := 0; n < defaultScanLen && it.Valid(); n++ {
				_ = it.Key()
				it.Next()
			}
		}
		if err := it.Err(); err != nil {
			it.Close()
			snap.Release()
			b.Fatal(err)
		}
		it.Close()
		snap.Release()
	}
	b.StopTimer()
	if err := db.Close(); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkMicro_BatchApply mengukur latensi per batch (bukan per key)
// untuk ukuran batch 1/16/64 pada MemFS tanpa fsync.
func BenchmarkMicro_BatchApply(b *testing.B) {
	for _, size := range []int{1, 16, 64} {
		b.Run("size="+strconv.Itoa(size), func(b *testing.B) {
			fs := vfs.NewMem()
			db := openBenchDB(b, "data", &kv.Options{
				FS:                   fs,
				MemTableSize:         1 << 30,
				InsecureNoEncryption: true,
				SyncAlways:           false,
			})
			value := bytes.Repeat([]byte("v"), defaultValueSize)
			keys := make([][]byte, size)
			for i := range keys {
				keys[i] = newKey(i)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				batch := db.NewBatch()
				for _, k := range keys {
					batch.Put(k, value)
				}
				if err := db.Apply(batch); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			if err := db.Close(); err != nil {
				b.Fatal(err)
			}
		})
	}
}

// BenchmarkMicro_PutSyncAlways mengukur Put dengan fsync WAL pada
// filesystem nyata; ini batas durable satu commit per operasi.
func BenchmarkMicro_PutSyncAlways(b *testing.B) {
	dir := b.TempDir()
	db := openBenchDB(b, dir, &kv.Options{
		MemTableSize:         1 << 30,
		InsecureNoEncryption: true,
		SyncAlways:           true,
	})
	key := []byte("bench-key")
	value := bytes.Repeat([]byte("v"), defaultValueSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := db.Put(key, value); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	if err := db.Close(); err != nil {
		b.Fatal(err)
	}
}
