# RFC 0002: Anggaran Memori Compaction

- **Status:** Diterima untuk implementasi opt-in; review manusia atas korektness L0 parsial tetap diwajibkan
- **Penulis:** dibantu AI; menunggu review manusia
- **Tanggal:** 2026-12-22
- **Area:** engine / compaction
- **Issue terkait:** [#19](https://github.com/Olyssara/IcoriaDB/issues/19), #12

## 1. Ringkasan

Tentukan batas kerja compaction yang dapat diuji tanpa mengubah kontrak atomik
manifest, prioritas snapshot, atau kebenaran tombstone. Batas `TargetFileSize`
saat ini hanya ukuran satu SST output; bukan batas memori seluruh job.

Keputusan implementasi: **anggaran byte logis deterministik per job** yang
membatasi fan-in input, metadata output/edit manifest, dan buffer kerja utama.
Ini bukan klaim batas keras RSS proses; overhead allocator, GC, runtime Go, dan
scratch sementara dilaporkan terpisah lewat benchmark/profil.

## 2. Kondisi saat ini

`pickCompaction` memilih seluruh L0 dan file L1 yang overlap untuk tiering.
`runCompaction` membuka semua input sekaligus, menyimpan cursor per sumber, lalu
mengumpulkan semua metadata output hingga satu edit manifest atomik. Fan-in dan
metadata karena itu tumbuh mengikuti ukuran job.

## 3. Invarian

1. Input tetap hidup hingga satu edit manifest yang mengganti seluruh input sukses
   dan durable; kegagalan append mempertahankan versi lama.
2. Pembaca tetap melihat nilai terbaru. Tombstone hanya boleh dibuang bila aturan
   level terbawah membuktikan tidak ada nilai lama di bawahnya.
3. Snapshot yang meminjam versi lama tetap menunda penghapusan/compaction yang
   dapat mengubah hasil bacanya.
4. Anggaran membatasi byte logis engine yang didefinisikan, bukan mengklaim batas
   RSS proses.
5. Tidak ada job oversize yang menyebabkan commit atau `Close` menunggu selamanya
   tanpa status/error yang jelas.

## 4. Keputusan desain

### 4.1 Accounting yang dipilih

Accounting per job memakai aritmetika saturating (`int64` tidak boleh overflow):

- Cadangan dasar job: `32 KiB` builder/output buffer + `2 KiB` edit manifest.
- Per input SST: `Size + 4 KiB` untuk `Size >= 0`; `Size` negatif dianggap tak
  terhingga (estimasi jenuh ke `MaxInt64`). `Size` file adalah batas atas kasar
  untuk buffer index/filter/blok yang dapat dimuat reader; `4 KiB` mencakup
  cursor/iterator, buffer blok aktif, dan metadata input yang dihapus di edit
  manifest.
- Perkiraan jumlah output: `inputTotal / TargetFileSize + 2` (default target
  `2 MiB`). Perkiraan ini dipakai selector; eksekusi memeriksa metadata aktual.
- Per output: `512 + 2 * (len(smallest) + len(largest) + 32)` byte untuk
  `FileMeta`, backing slice key, dan overhead encode edit manifest. Selector
  memakai batas atas key terbesar input.
- Estimasi job = cadangan dasar + total byte input + perkiraan jumlah output ×
  reserve metadata output.

Saat eksekusi, `runCompaction` memeriksa ulang estimasi job sebelum membuka input,
lalu menambahkan biaya metadata aktual setiap output selesai ditulis. Bila
melewati anggaran, seluruh output yang sudah dibuat maupun builder aktif
dibersihkan dan manifest tidak diubah.

### 4.2 Pemilihan job

- **L0 tiered:** pilih prefix file L0 terlama yang muat anggaran, lalu sertakan
  semua file L1 yang overlap dengan rentang prefix tersebut. File L0 yang
  tersisa selalu lebih baru daripada prefix yang dipindahkan, sehingga pembaca
  dan iterator yang memindai L0 terbaru-dahulu sebelum L1 tetap melihat versi
  terbaru; output L1 tidak pernah menutupi L0 yang tersisa. Estimasi monoton naik
  saat prefix diperpanjang, jadi loop berhenti pada kandidat pertama yang
  melebihi anggaran.
- **Leveled:** pertahankan urutan round-robin dari compact pointer; pilih
  kandidat pertama yang muat beserta semua file level bawah yang overlap. Bila
  kandidat pertama oversize, lanjutkan ke kandidat berikutnya. Bila tidak ada
  kandidat yang muat, hasilnya error terukur.
- **Snapshot:** `maybeCompact` tetap menunda seluruh compaction bila ada versi
  yang dipinjam snapshot. Tidak ada pemilihan job baru yang menembus pin tersebut.

### 4.3 Batas dan job oversize

- Opsi baru: `engine.Options.CompactionMemoryBytes` dan
  `kv.Options.CompactionMemoryBytes`. Nilai `0` mempertahankan perilaku lama
  (tanpa batas) sampai benchmark/auto-profil memberi dasar default baru; nilai
  negatif ditolak `Open` dengan `IC2004`.
- Job yang sedang jatuh tempo tetapi kandidat terkecilnya melebihi anggaran
  menghasilkan `IC6002` (anggaran memori tercapai) yang deterministik. Tidak ada
  edit manifest, versi lama tetap aktif, input tetap hidup, dan output sementara
  dibersihkan.
- Jalur commit/`Close` meneruskan error tersebut; engine menandai kegagalan
  compaction dan menolak penulisan lanjutan dengan `IC6002` sampai dibuka ulang
  dengan anggaran yang cukup. Commit yang memicu flush sebelum error dapat sudah
  durable di WAL/SST; pemulihan dibuka ulang tetap memuat data yang durable.
- Output metadata aktual yang melebihi estimasi juga gagal deterministik dengan
  `IC6002` dan pembersihan output yang sama. Tidak ada staged install parsial.

## 5. Rencana verifikasi

- Uji budget sangat kecil membuktikan prefix L0 parsial membuat progres dan
  estimasi tiap job tidak melewati anggaran.
- Uji overlap L0/L1, nilai lintas level, tombstone bottom/non-bottom, snapshot
  aktif, dan key yang dinaungi file L0 tersisa.
- Uji input/job oversize, kandidat leveled yang muat vs semua oversize, dan output
  metadata aktual yang melebihi estimasi (input terkompresi) tetap membersihkan
  output serta mempertahankan versi lama.
- Injeksi kegagalan sync output, append manifest gagal, dan append manifest ambigu
  (fsync/rotasi) dengan reopen dan kesetaraan model referensi.
- Uji end-to-end engine berbudget kecil, penolakan tulis saat oversize, reopen
  dengan budget cukup, serta race commit/snapshot/read.
- Benchmark legacy vs budget aktif dan profil alokasi; pisahkan biaya selector,
  alokasi heap, dan batas logis dari RSS proses.

## 6. Dampak

- Tidak ada perubahan on-disk, format, dependency, atau perilaku default saat
  `CompactionMemoryBytes=0`.
- Partial compaction L0 menambah jumlah edit manifest dan dapat menambah write
  amplification; ukur sebelum memilih default.
- RFC #0001 tetap mengatur queue/worker flush dan I/O limiter. RFC ini hanya
  membatasi working set compaction sinkron yang ada.

### Bukti awal benchmark dan alokasi

Lingkungan lokal: Linux amd64, Intel Xeon Gold 6252, 100 iterasi × 3 run,
4 file L0 × 100 kunci, `TargetFileSize=4096`:

| Benchmark | Waktu | Alokasi | Catatan |
|---|---|---|---|
| `runLegacy` | 1.04–1.13 ms/op | 1.352.929 B/op, 1010 allocs/op | tanpa batas |
| `runBudgeted` | 1.04–1.29 ms/op | 1.352.871 B/op, 1009–1010 allocs/op | budget 151.336 B |
| `pick` | 1.31–1.71 µs/op | 1.680 B/op, 8 allocs/op | overhead selector |

Profil `-memprofile`/`pprof -alloc_space` untuk kedua path didominasi
`vfs.(*memFile).WriteAt`, `engine.hashFile`, `memtable.(*Memtable).allocData`,
dan `sstable.Builder.crcSoFar` — buffer I/O/SST yang sudah ada, bukan accounting
budget baru. Accounting budget tidak menambah alokasi berarti pada job yang
sama. Ini bukan bukti batas RSS: ukuran budget adalah batas logis deterministik
yang diuji lewat estimasi dan pemeriksaan runtime.

## 7. Penerimaan dan implementasi

1. [x] Maintainer/agen memilih accounting, selector, oversize policy, opsi/default
   untuk implementasi opt-in ini; review manusia tetap diminta di PR.
2. [x] `specs/Compaction.tla` dan dokumen RFC diperbarui bersama kode.
3. [x] Satu selector/job path diimplementasikan dengan uji fault + model + race.
4. [ ] Promosi default, worker compaction latar, dan tuning lanjutan menunggu
   benchmark produksi/auto-profil.
