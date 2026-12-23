# Baseline Benchmark IcoriaDB

Paket `bench/` berisi baseline benchmark mikro dan profil beban bergaya
[YCSB](https://github.com/brianfrankcooper/YCSB) untuk engine KV embedded.
Benchmark memakai API publik `kv/` (tanpa akses internal engine) agar
mengukur perilaku yang benar-benar dilihat pengguna library.

Semua angka adalah baseline relatif pada mesin yang sama, **bukan janji
SLA**. Jalankan ulang di mesin target sebelum membandingkan perubahan.

## Perintah

```bash
# semua benchmark repo
make bench

# benchmark mikro + YCSB (default)
go test ./bench -run '^$' -bench . -benchtime=1000x -count=3 -benchmem

# hanya YCSB
make bench-ycsb

# variasi ukuran data / filesystem
ICORIA_BENCH_RECORDS=10000 ICORIA_BENCH_VALUE_SIZE=200 \
  go test ./bench -run '^$' -bench 'BenchmarkYCSB_Workload[ABC]' \
  -benchtime=1000x -count=3 -benchmem
ICORIA_BENCH_FS=mem go test ./bench -run '^$' -bench 'BenchmarkYCSB_' \
  -benchtime=1000x -count=1 -benchmem
```

Variabel environment:

| Variabel | Default | Arti |
|---|---|---|
| `ICORIA_BENCH_RECORDS` | `5000` | jumlah record awal YCSB |
| `ICORIA_BENCH_VALUE_SIZE` | `100` | ukuran value (byte) |
| `ICORIA_BENCH_FS` | `os` | `os` = temp dir nyata; `mem` = `vfs.MemFS` |

`-benchtime=1000x` dipakai agar jumlah operasi tetap dan operasi insert
tidak membuat dataset membengkak tanpa batas. Untuk YCSB, baseline
memakai `SyncAlways=false` (throughput, bukan jaminan crash), `MemTableSize`
64 KiB, `BlockCacheBytes=0`, dan compaction default. Baseline durable
satu-commit mengikuti `BenchmarkMicro_PutSyncAlways`.

## Workload YCSB

Key berbentuk `user` + 16 digit indeks sehingga urutan leksikografis =
urutan numerik. Distribusi `zipfian` theta 0.99 untuk A/B/C/E/F; D
memakai `latest` (indeks terbesar paling sering, approksim YCSB `latest`).
Workload E memindai 100 entri mulai dari lower bound memakai `SeekGE`.

| Workload | Proporsi operasi |
|---|---|
| A | 50% read, 50% update |
| B | 95% read, 5% update |
| C | 100% read |
| D | 95% read (latest), 5% insert |
| E | 95% scan 100 entri (zipfian), 5% insert |
| F | 50% read, 50% read-modify-write |

## Benchmark mikro

| Benchmark | Fokus |
|---|---|
| `BenchmarkMicro_PutMemtable` | Put WAL+memtable tanpa flush/fsync |
| `BenchmarkMicro_GetMemtable` | Get dari memtable |
| `BenchmarkMicro_GetSST/cache-off` | Get SST tanpa block cache |
| `BenchmarkMicro_GetSST/cache-on` | Get SST dengan cache 1 MiB |
| `BenchmarkMicro_ScanSeek` | snapshot + iterator `SeekGE` + 100 entri dari SST |
| `BenchmarkMicro_BatchApply/size=1,16,64` | latensi batch per commit (ns/op = batch) |
| `BenchmarkMicro_PutSyncAlways` | Put durable dengan fsync WAL pada OSFS |

## Hasil baseline awal (sebelum reader cache)

Diambil 2026-12-23 pada Linux amd64 (container), Intel Xeon Gold 6252
2.10 GHz, `GOMAXPROCS=4`, Go 1.26.0, `-benchtime=1000x -count=3 -benchmem`.
Micro memakai MemFS kecuali `PutSyncAlways` (OSFS temp dir); YCSB memakai
OSFS temp dir. Angka adalah median 3 run; format `ns/op` lalu `B/op` dan
`allocs/op`. Ini snapshot relatif, bukan SLA.

| Benchmark | ns/op | B/op | allocs/op |
|---|---:|---:|---:|
| `Micro_PutMemtable` | 1922 | 1118 | 8 |
| `Micro_GetMemtable` | 1021 | 112 | 1 |
| `Micro_GetSST/cache-off` | 298977 | 81861 | 77 |
| `Micro_GetSST/cache-on` | 291220 | 77557 | 76 |
| `Micro_ScanSeek` | 365459 | 121933 | 392 |
| `Micro_BatchApply/size=1` | 1715 | 1222 | 9 |
| `Micro_BatchApply/size=16` | 49262 | 32790 | 56 |
| `Micro_BatchApply/size=64` | 175360 | 148820 | 163 |
| `Micro_PutSyncAlways` | 832436 | 826 | 8 |
| `YCSB_WorkloadA` | 515835 | 61250 | 48 |
| `YCSB_WorkloadB` | 413100 | 156719 | 110 |
| `YCSB_WorkloadC` | 489584 | 217980 | 152 |
| `YCSB_WorkloadD` | 202426 | 97732 | 57 |
| `YCSB_WorkloadE` | 934830 | 367432 | 734 |
| `YCSB_WorkloadF` | 649716 | 124256 | 91 |

Metrik tambahan YCSB: D ±0.046 insert/op; E ±0.949 scan/op,
±94.82 entries/op, ±0.051 insert/op (ternormalisasi per operasi).

## Hasil terkini (dengan reader cache)

Diambil 2026-12-23 dengan mesin, `GOMAXPROCS=4`, perintah, dan
`-benchtime=1000x -count=3 -benchmem` yang sama setelah cache reader SST
ber-refcount aktif. Reader tidak lagi dibuka ulang dan CRC seluruh file
tidak lagi divalidasi pada setiap Get/scan; block cache tetap nonaktif
pada YCSB baseline.

| Benchmark | ns/op | B/op | allocs/op |
|---|---:|---:|---:|
| `Micro_PutMemtable` | 2199 | 1118 | 8 |
| `Micro_GetMemtable` | 709 | 112 | 1 |
| `Micro_GetSST/cache-off` | 10577 | 6229 | 3 |
| `Micro_GetSST/cache-on` | 6350 | 1928 | 2 |
| `Micro_ScanSeek` | 65081 | 46287 | 318 |
| `Micro_BatchApply/size=1` | 1827 | 1222 | 9 |
| `Micro_BatchApply/size=16` | 33960 | 32790 | 56 |
| `Micro_BatchApply/size=64` | 143502 | 148820 | 163 |
| `Micro_PutSyncAlways` | 684471 | 826 | 8 |
| `YCSB_WorkloadA` | 377773 | 3180 | 8 |
| `YCSB_WorkloadB` | 42178 | 5013 | 4 |
| `YCSB_WorkloadC` | 10986 | 6553 | 5 |
| `YCSB_WorkloadD` | 44874 | 5244 | 3 |
| `YCSB_WorkloadE` | 204819 | 92311 | 517 |
| `YCSB_WorkloadF` | 359320 | 5022 | 10 |

Metrik tambahan YCSB: D ±0.046 insert/op; E ±0.949 scan/op,
±94.82 entries/op, ±0.051 insert/op (ternormalisasi per operasi).

Perbandingan utama:

- `Micro_GetSST/cache-off` turun dari ~299 µs menjadi ~10.6 µs (~28x),
  dan alokasi per operasi dari 77 menjadi 3; `cache-on` ~6.4 µs.
  Selisih cache-on vs off kini terlihat jelas karena biaya buka reader
  sudah hilang.
- `Micro_ScanSeek` turun dari ~365 µs menjadi ~65 µs (~5.6x), dan
  `YCSB_WorkloadC` (baca murni) dari ~490 µs menjadi ~11 µs.
- Workload tulis/campuran (A, F) dan `PutMemtable` tetap didominasi
  WAL/memtable/flush; `PutSyncAlways` bergantung pada fsync storage.
- Angka B/op dan allocs/op hanya mencakup heap Go yang dilaporkan
  `testing`; ini bukan pengukuran RSS proses atau overhead metadata
  block cache. Evaluasi RSS block cache dan tuning default tetap
  pekerjaan terpisah sebelum mengubah default `BlockCacheBytes`.

## Catatan metodologi

- Semua benchmark membuka database dengan `InsecureNoEncryption: true`
  eksplisit agar mengukur overhead engine tanpa enkripsi; angka tabel adalah
  snapshot historis sebelum enkripsi wajib dan flush/compaction latar default,
  jadi ukur ulang sebelum membandingkan perubahan baru.
- Benchmark memakai `testing.B` dan `-benchmem`; alokasi per operasi
  termasuk operasi API publik (mis. `Get` menyalin value).
- YCSB tidak durable (`SyncAlways=false`) dan tidak memakai block cache;
  hasilnya bukan batas durabilitas atau RSS.
- Setup dataset (seed batch) dan `Close` tidak dihitung dalam timer.
- `BenchmarkMicro_PutMemtable` dan `BatchApply` memakai MemFS dengan
  pertumbuhan kapasitas geometris; tanpa itu biaya salin file O(n²)
  mendominasi.
- Workload D memakai approksim `latest` atas kunci awal (bukan sliding
  window insert YCSB asli); kunci hasil insert D/E tidak ikut dipilih
  sampai reopen. Workload E memakai Zipfian untuk titik awal scan.
- Workload E memakai snapshot per scan (kontrak API iterator saat ini);
  biaya pembukaan snapshot/iterator termasuk dalam ns/op scan.
- Mesin dengan fsync nyata akan berbeda pada `PutSyncAlways`; bandingkan
  hanya di environment yang sama.

## Evaluasi overhead metadata block cache

`BlockCacheBytes` membatasi byte payload blok yang disimpan, bukan seluruh
heap cache. Pengukuran ad-hoc pada container/Go yang sama memakai
`internal/cache.New(16 MiB)` (16 shard default), mengisi cache dengan kunci
unik 2x anggaran, lalu memanggil `runtime.GC()` dan membandingkan
`runtime.MemStats.HeapAlloc` sebelum/sesudah terhadap `Cache.Bytes()`
(median 3 run):

| Ukuran blok | Payload tersimpan | Entri | Heap delta | Overhead vs payload |
|---:|---:|---:|---:|---:|
| 512 B | 16,769,024 B | 32,752 | ~20.59 MB | ~22.8% |
| 4096 B | 16,711,680 B | 4,080 | ~17.20 MB | ~2.9% |
| 16384 B | 16,515,072 B | 1,008 | ~16.65 MB | ~0.8% |

Overhead berasal dari map/entry/key dan struktur LRU/sketch per shard
(sekitar 116–120 B per entri pada ukuran blok ini, plus biaya tetap sketch).
Ini adalah heap Go yang dilaporkan runtime, bukan RSS proses penuh
(scavenger, metadata runtime, dan fragmentasi allocator tidak termasuk).

Kebijakan sementara: `BlockCacheBytes` tetap opt-in (`0` = nonaktif) pada
API langsung; `AutoMemoryProfile` mengisi anggaran cache dari profil S/M/L.
Untuk workload dengan blok kecil, siapkan ruang heap sekitar 25% di atas
anggaran payload; untuk blok 4 KiB overhead terukur sekitar 3%.
