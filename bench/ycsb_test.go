package bench

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/kv"
)

const (
	defaultRecords   = 5000
	defaultValueSize = 100
	defaultBatchSize = 100
	defaultScanLen   = 100
	keyWidth         = 16
)

// benchInt membaca override positif dari environment; nilai tidak valid
// menggagalkan benchmark agar baseline tidak diam-diam berubah.
func benchInt(tb testing.TB, name string, def int) int {
	tb.Helper()
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		tb.Fatalf("%s=%q harus bilangan positif", name, raw)
	}
	return n
}

// formatKey menulis user key terurut leksikografis: "user" + indeks
// desimal 16 digit. Key dibuat ulang di buffer pemanggil tanpa alokasi.
func formatKey(dst []byte, idx int) []byte {
	dst = append(dst[:0], "user"...)
	var digits [keyWidth]byte
	for i := keyWidth - 1; i >= 0; i-- {
		digits[i] = byte('0' + idx%10)
		idx /= 10
	}
	return append(dst, digits[:]...)
}

func newKey(idx int) []byte {
	return formatKey(make([]byte, 0, 4+keyWidth), idx)
}

// rng deterministik xorshift64*; bench tidak memakai math/rand agar
// urutan operasi stabil antar-run dan antar-Go.
type benchRNG struct{ state uint64 }

func newBenchRNG(seed uint64) *benchRNG {
	if seed == 0 {
		seed = 0x9e3779b97f4a7c15
	}
	return &benchRNG{state: seed}
}

func (r *benchRNG) next() uint64 {
	x := r.state
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	r.state = x
	return x * 2685821657736338717
}

func (r *benchRNG) float64() float64 {
	return float64(r.next()>>11) / float64(uint64(1)<<53)
}

// zipfian memilih indeks 0..n-1 dengan distribusi Zipf theta. CDF
// dihitung sekali agar biaya sampling tetap O(log n).
type zipfian struct {
	cdf []float64
	rng *benchRNG
}

func newZipfian(n int, theta float64, rng *benchRNG) *zipfian {
	cdf := make([]float64, n)
	var total float64
	for i := 0; i < n; i++ {
		total += 1 / math.Pow(float64(i+1), theta)
		cdf[i] = total
	}
	for i := range cdf {
		cdf[i] /= total
	}
	return &zipfian{cdf: cdf, rng: rng}
}

func (z *zipfian) next() int {
	u := z.rng.float64()
	// cdf menaik; cari indeks pertama dengan cdf > u.
	i := sort.Search(len(z.cdf), func(i int) bool { return z.cdf[i] > u })
	if i >= len(z.cdf) {
		i = len(z.cdf) - 1
	}
	return i
}

func openBenchDB(tb testing.TB, dir string, opts *kv.Options) *kv.DB {
	tb.Helper()
	db, err := kv.Open(dir, opts)
	if err != nil {
		tb.Fatalf("buka database benchmark: %v", err)
	}
	return db
}

// seedRecords mengisi record awal dengan batch agar biaya setup tidak
// mendominasi; nilai disalin sekali per kunci oleh Batch karena Op
// menyimpan referensi slice sampai Apply.
func seedRecords(tb testing.TB, db *kv.DB, records int, value []byte) {
	tb.Helper()
	batch := db.NewBatch()
	for i := 0; i < records; i++ {
		batch.Put(newKey(i), value)
		if batch.Len() == defaultBatchSize {
			if err := db.Apply(batch); err != nil {
				tb.Fatalf("seed batch: %v", err)
			}
			batch.Reset()
		}
	}
	if batch.Len() > 0 {
		if err := db.Apply(batch); err != nil {
			tb.Fatalf("seed batch terakhir: %v", err)
		}
	}
}

// ycsbWorkload mendefinisikan proporsi operasi dalam persen.
type ycsbWorkload struct {
	name                  string
	read, update, insert  int
	scan, readModifyWrite int
}

var ycsbWorkloads = []ycsbWorkload{
	{name: "A", read: 50, update: 50},
	{name: "B", read: 95, update: 5},
	{name: "C", read: 100},
	{name: "D", read: 95, insert: 5},
	{name: "E", insert: 5, scan: 95},
	{name: "F", read: 50, readModifyWrite: 50},
}

func (w ycsbWorkload) usesLatest() bool {
	return w.name == "D"
}

// ycsbBench menjalankan satu workload pada database default OSFS nyata
// (atau MemFS via env) dengan SyncAlways=false (baseline throughput, bukan
// uji durabilitas).
func ycsbBench(b *testing.B, w ycsbWorkload) {
	records := benchInt(b, "ICORIA_BENCH_RECORDS", defaultRecords)
	valueSize := benchInt(b, "ICORIA_BENCH_VALUE_SIZE", defaultValueSize)
	value := bytes.Repeat([]byte("v"), valueSize)

	var fs vfs.FS
	dir := b.TempDir()
	if os.Getenv("ICORIA_BENCH_FS") == "mem" {
		fs = vfs.NewMem()
		dir = "data"
	}
	db := openBenchDB(b, dir, &kv.Options{
		FS:                   fs,
		MemTableSize:         64 << 10,
		InsecureNoEncryption: true,
		SyncAlways:           false,
	})
	seedRecords(b, db, records, value)

	keys := make([][]byte, records)
	for i := range keys {
		keys[i] = newKey(i)
	}
	rng := newBenchRNG(0x123456789abcdef)
	zipf := newZipfian(records, 0.99, rng)
	nextKey := records
	var keyBuf []byte
	var scanCount, insertCount, scanOps, ops int64

	pick := func(latest bool) int {
		rank := zipf.next()
		if latest {
			return records - 1 - rank
		}
		return rank
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		op := int(rng.next() % 100)
		switch {
		case op < w.read:
			idx := pick(w.usesLatest())
			got, err := db.Get(keys[idx])
			if err != nil {
				b.Fatalf("Get(%d): %v", idx, err)
			}
			if len(got) != valueSize {
				b.Fatalf("Get(%d) panjang %d, mau %d", idx, len(got), valueSize)
			}
		case op < w.read+w.readModifyWrite:
			idx := pick(false)
			got, err := db.Get(keys[idx])
			if err != nil {
				b.Fatalf("RMW Get(%d): %v", idx, err)
			}
			got[0] ^= 1
			if err := db.Put(keys[idx], got); err != nil {
				b.Fatalf("RMW Put(%d): %v", idx, err)
			}
		case op < w.read+w.readModifyWrite+w.update:
			idx := pick(false)
			if err := db.Put(keys[idx], value); err != nil {
				b.Fatalf("Put(%d): %v", idx, err)
			}
		case op < w.read+w.readModifyWrite+w.update+w.insert:
			if nextKey >= math.MaxInt32 {
				b.Fatal("kunci insert melewati batas generator")
			}
			keyBuf = formatKey(keyBuf, nextKey)
			nextKey++
			if err := db.Put(keyBuf, value); err != nil {
				b.Fatalf("Insert(%d): %v", nextKey-1, err)
			}
			insertCount++
		default:
			// Scan 100 entri mulai dari lower bound terdistribusi Zipfian
			// (YCSB E); SeekGE menghindari pemindaian sumber dari awal.
			idx := pick(false)
			lower := keys[idx]
			snap, err := db.NewSnapshot()
			if err != nil {
				b.Fatalf("Snapshot: %v", err)
			}
			it, err := snap.NewIterator(lower, nil)
			if err != nil {
				snap.Release()
				b.Fatalf("NewIterator: %v", err)
			}
			if it.SeekGE(lower) {
				scanOps++
				for n := 0; n < defaultScanLen && it.Valid(); n++ {
					scanCount++
					it.Next()
				}
			}
			if err := it.Err(); err != nil {
				it.Close()
				snap.Release()
				b.Fatalf("iterator scan: %v", err)
			}
			it.Close()
			snap.Release()
		}
		ops++
	}
	b.StopTimer()
	if err := db.Close(); err != nil {
		b.Errorf("tutup database benchmark: %v", err)
	}
	// Metrik informatif: jumlah operasi yang benar-benar menyentuh scan/insert.
	if scanOps > 0 {
		b.ReportMetric(float64(scanOps)/float64(ops), "scan/op")
		b.ReportMetric(float64(scanCount)/float64(ops), "entries/op")
	}
	if insertCount > 0 {
		b.ReportMetric(float64(insertCount)/float64(ops), "insert/op")
	}
}

func BenchmarkYCSB_WorkloadA(b *testing.B) { ycsbBench(b, ycsbWorkloads[0]) }
func BenchmarkYCSB_WorkloadB(b *testing.B) { ycsbBench(b, ycsbWorkloads[1]) }
func BenchmarkYCSB_WorkloadC(b *testing.B) { ycsbBench(b, ycsbWorkloads[2]) }
func BenchmarkYCSB_WorkloadD(b *testing.B) { ycsbBench(b, ycsbWorkloads[3]) }
func BenchmarkYCSB_WorkloadE(b *testing.B) { ycsbBench(b, ycsbWorkloads[4]) }
func BenchmarkYCSB_WorkloadF(b *testing.B) { ycsbBench(b, ycsbWorkloads[5]) }

// TestYCSB_helpers memverifikasi generator deterministik dan format kunci
// yang menjadi dasar baseline (dijalankan CI tanpa -bench).
func TestYCSB_helpers(t *testing.T) {
	for i := 0; i < 3; i++ {
		k1 := newKey(i)
		k2 := formatKey(make([]byte, 0, 32), i)
		if !bytes.Equal(k1, k2) || len(k1) != 4+keyWidth {
			t.Fatalf("formatKey(%d) tidak deterministik: %q vs %q", i, k1, k2)
		}
	}
	if bytes.Compare(newKey(2), newKey(10)) >= 0 {
		t.Fatal("key harus terurut leksikografis")
	}
	r1 := newBenchRNG(7)
	r2 := newBenchRNG(7)
	for i := 0; i < 100; i++ {
		if r1.next() != r2.next() {
			t.Fatal("RNG tidak deterministik")
		}
	}
	z := newZipfian(100, 0.99, newBenchRNG(11))
	for i := 0; i < 1000; i++ {
		idx := z.next()
		if idx < 0 || idx >= 100 {
			t.Fatalf("zipf index di luar batas: %d", idx)
		}
	}
	if len(ycsbWorkloads) != 6 {
		t.Fatalf("workload=%d, mau 6", len(ycsbWorkloads))
	}
	for _, w := range ycsbWorkloads {
		total := w.read + w.update + w.insert + w.scan + w.readModifyWrite
		if total != 100 {
			t.Fatalf("workload %s total %d, mau 100", w.name, total)
		}
	}
}

func Example_formatKey() {
	fmt.Printf("%s\n", newKey(42))
	// Output: user0000000000000042
}
