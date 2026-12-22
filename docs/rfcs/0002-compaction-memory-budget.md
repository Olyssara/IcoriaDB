# RFC 0002: Anggaran Memori Compaction

- **Status:** Draf; bukan izin implementasi
- **Penulis:** dibantu AI; menunggu maintainer
- **Tanggal:** 2026-12-22
- **Area:** engine / compaction
- **Issue terkait:** [#19](https://github.com/Olyssara/IcoriaDB/issues/19), #12

## 1. Ringkasan

Tentukan batas kerja compaction yang dapat diuji tanpa mengubah kontrak atomik
manifest, prioritas snapshot, atau kebenaran tombstone. Batas `TargetFileSize`
saat ini hanya ukuran satu SST output; bukan batas memori seluruh job.

## 2. Kondisi saat ini

`pickCompaction` memilih seluruh L0 dan file L1 yang overlap untuk tiering.
`runCompaction` membuka semua input sekaligus, menyimpan cursor per sumber, lalu
mengumpulkan semua metadata output hingga satu edit manifest atomik. Fan-in dan
metadata karena itu tumbuh mengikuti ukuran job. Batas RSS tidak dapat dijamin
hanya dengan menghitung ukuran file: reader, heap, builder, allocator, dan runtime
menambah overhead.

## 3. Invarian

1. Input tetap hidup hingga satu edit manifest yang mengganti seluruh input sukses
   dan durable; kegagalan append mempertahankan versi lama.
2. Pembaca tetap melihat nilai terbaru. Tombstone hanya boleh dibuang bila aturan
   level terbawah membuktikan tidak ada nilai lama di bawahnya.
3. Snapshot yang meminjam versi lama tetap menunda penghapusan/compaction yang
   dapat mengubah hasil bacanya.
4. Anggaran membatasi memori kerja engine yang didefinisikan, bukan mengklaim
   batas RSS proses.
5. Tidak ada job oversize yang menyebabkan commit atau `Close` menunggu selamanya
   tanpa status/error yang jelas.

## 4. Pilihan desain yang perlu diputuskan

### Apa yang dihitung

Usulan accounting konservatif per job mencakup kapasitas input reader/cursor,
heap merge, buffer output aktif, serta metadata output dan edit manifest. Input
SST bytes adalah estimasi/fallback, bukan pengganti accounting buffer. Perlu
memutuskan apakah buffer internal reader dapat diekspos/dianggarkan atau perlu
lebih dulu dibatasi secara tersendiri. RSS/GC overhead dilaporkan melalui profil,
bukan dihitung sebagai hard guarantee.

### Pemilihan job

- **Current behavior:** seluruh L0 + semua L1 overlap. Sederhana, tetapi tidak
  bounded.
- **Kandidat bounded:** pilih satu file L0 atau satu file level utama per job,
  lalu semua file di level berikutnya yang overlap. Ini menurunkan fan-in pada
  L0, tetapi L0 yang tersisa dapat overlap output L1; urutan baca dan iterasi
  harus dibuktikan. Pada level non-overlap, fan-in input tetap dapat besar bila
  rentang satu file lebar.
- **Kandidat paged merge:** batasi jumlah reader terbuka dan merge bertahap.
  Ini menambah I/O sementara dan memerlukan pembuktian snapshot/tombstone serta
  semantik output temporary; belum diusulkan sebagai implementasi awal.

Tidak ada opsi yang dipilih. Jangan mengubah selector atau manifest sampai
maintainer menerima desain beserta bukti kebenarannya.

### Batas dan job oversize

Pilih opsi konfigurasi (byte, default nol mempertahankan perilaku saat ini),
minimum yang valid, dan apakah batas mencakup metadata edit yang menunggu append.
Jika satu input atau output metadata sendiri melampaui budget: tentukan perilaku
eksplisit (error terukur, satu-item oversize dengan batas terpisah, atau desain
staged install). Staged install tidak boleh mengekspos hasil parsial atau
melemahkan recovery atomik. Jangan diam-diam memecah satu edit manifest.

## 5. Rencana verifikasi

- Tiny-budget tests membuktikan accounting tidak melewati batas dan job membuat
  progres; ukur bytes aktual yang dianggarkan, bukan hanya jumlah file.
- Uji L0 overlap yang menyisakan L0, nilai dengan versi lintas beberapa level,
  tombstone bottom/non-bottom, snapshot aktif, dan rentang key bertumpuk.
- Injeksi kegagalan write/sync output dan append/sync manifest; reopen harus sama
  dengan model referensi, input lama tetap hidup saat install gagal.
- Input tunggal oversize dan jumlah output besar harus menghasilkan perilaku
  yang dipilih secara deterministik.
- Race, alokasi/profil, serta benchmark untuk konfigurasi lama dan budget aktif;
  pisahkan working-set bound dari RSS proses.

## 6. Dampak

- Tidak mengusulkan perubahan on-disk, dependency, atau perilaku sampai keputusan
  diterima.
- Job lebih kecil dapat menambah write amplification dan jumlah edit manifest;
  ukur sebelum memilih default.
- RFC #0001 tetap mengatur queue/worker flush dan I/O limiter. RFC ini hanya
  membatasi working set compaction.

## 7. Penerimaan dan implementasi

1. Maintainer memilih accounting, selector, oversize policy, opsi/default.
2. Perbarui `specs/Compaction.tla` dan dokumentasi concurrency/batas sebelum kode.
3. Implementasikan satu selector/job path, lalu tes fault + model + race.
4. Baru pertimbangkan compaction latar atau promosi default setelah benchmark.
