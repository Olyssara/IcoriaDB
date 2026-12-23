# RFC 0001: Flush dan Compaction Latar Berbatas

- **Status:** Diterima dan diimplementasikan; flush serta compaction latar aktif default dengan opt-out `DisableBackgroundFlush`/`DisableBackgroundCompaction`. Subcompaction paralel dan limiter compaction ditunda sampai benchmark menunjukkan kebutuhan
- **Penulis:** dibantu AI; menunggu maintainer
- **Tanggal:** 2026-12-21
- **Area:** engine
- **Issue/PR terkait:** #12, [#16](https://github.com/Olyssara/IcoriaDB/issues/16)

## 1. Ringkasan

Memindahkan flush dan compaction dari jalur commit ke pekerjaan latar dengan
antrean berbatas, anggaran memori/I/O, aturan backpressure, dan shutdown yang
tidak mengorbankan durabilitas. RFC ini hanya mengusulkan perilaku; belum
menyetujui API maupun implementasi.

## 2. Motivasi

`Engine.Commit` saat ini menahan `Engine.mu` ketika memutar dan menulis memtable,
lalu dapat menjalankan compaction sinkron. I/O lambat menahan commit dan pembaca.
Memindahkan I/O ke worker mengurangi stall, tetapi menambah state yang harus
selamat dari error, crash, antrean penuh, snapshot lama, dan shutdown.

## 3. Desain yang diusulkan

### Invarian yang tidak boleh berubah

1. Commit hanya dianggap berhasil setelah WAL sync berhasil.
2. Memtable immutable yang belum terpasang ke manifest tetap dipertahankan;
   WAL tidak boleh dibuang sebelum edit manifest yang mencakupnya tahan lama.
3. Output SST menjadi aktif hanya melalui satu edit manifest atomik.
4. Error worker tidak boleh membuat data yang sudah di-ack hilang atau dianggap
   gagal secara ambigu. Error dan status pemulihan harus terlihat oleh pemanggil.
5. Semua antrean dan memori sementara memiliki batas keras; tidak ada goroutine
   yatim atau pekerjaan yang diam-diam dibuang.

### Tahapan

1. **Flush latar dahulu:** satu worker, antrean berurutan dan berbatas byte.
   Rotasi memtable hanya mempublikasikan immutable; worker menulis SST, lalu
   memasangnya lewat edit manifest. I/O dilakukan tanpa memegang kunci panas.
   Eksperimen: batas byte mencakup active + immutable; default
   `2*MemTableSize`, konfigurasi negatif ditolak. Batch tunggal boleh melampaui
   `MemTableSize` bila tetap di bawah `MaxFlushBytes`; batch lebih besar ditolak
   sebelum append WAL. Worker I/O tidak memegang `Engine.mu`; limit tetap logis,
   bukan RSS/overhead allocator.
2. **Backpressure:** saat antrean/debt mencapai batas, penulis menunggu kapasitas
   atau menerima error terdokumentasi. Tidak menerima commit baru sebelum
   kapasitas tersedia. Batas mencakup active + immutable + pekerjaan berjalan.
3. **Compaction latar:** scheduler memasukkan satu job pada satu waktu. Input
   dipilih dari version set yang dipin; sebelum install, worker memvalidasi
   bahwa input masih aktif. Output yatim dibersihkan hanya setelah dipastikan
   tidak dirujuk manifest.
4. **I/O limiter (tahap awal):** token bucket opt-in membatasi byte write fisik
   SST pada worker flush saja; WAL, manifest, compaction, dan read-back hash tidak
   dibatasi. Tiap write dipecah paling besar sebesar burst. Token dikenakan
   sebelum write; write parsial/gagal tetap membayar seluruh chunk yang dicoba.
   Rate/burst wajib positif dan dikonfigurasi berpasangan; default nonaktif.
   Worker menunggu tanpa memegang `Engine.mu`; `Close` drain tanpa tenggat,
   termasuk saat limiter menunggu. Checksum, sync, dan urutan persistensi tetap
   wajib. Implementasi memakai `Env.Clock` supaya refill dapat diuji virtual.
5. **Shutdown:** hentikan admission, drain pekerjaan sampai selesai, lalu tutup
   WAL/manifest. Bila drain gagal/timeout, kembalikan error dan pertahankan
   sumber durabel agar reopen dapat recovery; jangan klaim shutdown bersih.

Implementasi awal tidak menjalankan subcompaction paralel. Satu worker membuat
urutan manifest dan penggunaan memori lebih mudah dibatasi; paralelisme baru
dipertimbangkan setelah benchmark menunjukkan kebutuhan.

### State crash yang perlu dimodelkan

`queued → writing → output synced → manifest installed → source obsolete`.
Crash sebelum `manifest installed` harus recovery ke versi lama dan menganggap
output tak terpasang sebagai yatim. Crash sesudahnya harus memakai versi baru.
Kegagalan sync/append di setiap transisi tidak boleh menghapus sumber sebelum
keputusan manifest diketahui.

## 4. Alternatif

- Tetap sinkron: paling sederhana dan benar, tetapi I/O compaction menahan
  commit dan lock.
- Worker tak berbatas: ditolak; backlog dapat menghabiskan memori/disk.
- Banyak worker sejak awal: ditunda; overlap input dan pengurutan edit manifest
  meningkatkan kompleksitas sebelum ada profil performa.

## 5. Dampak

| Aspek | Penilaian |
|---|---|
| Kompatibilitas (format, protokol, SQL, API) | Targetnya tanpa perubahan format; API/context untuk admission masih terbuka. |
| Migrasi / upgrade / downgrade | Tidak ada migrasi yang diusulkan; manifest tetap sumber kebenaran. |
| Keamanan dan kripto | Tidak mengubah kripto; file tetap melalui kebijakan enkripsi yang berlaku. |
| Performa dan memori | Mengurangi I/O di jalur commit; perlu batas byte terkonfigurasi/default rendah dan benchmark. |
| Operasional | Perlu metrik debt, antrean, stall, error worker, waktu drain, serta runbook reopen. |
| Kepatuhan/privasi | Tidak mengubah data yang disimpan atau dikirim. |

## 6. Rencana pengujian

- Model TLA+ mencakup queue, worker, output sementara, manifest install, crash,
  error sync, retry, backpressure, snapshot, dan shutdown.
- Fault injection di setiap titik I/O; verifikasi model referensi setelah reopen.
- Race/stress untuk commit, flush, compaction, snapshot, iterator, dan Close.
- Tes kapasitas membuktikan debt/memori tidak melewati batas saat disk lambat,
  penuh, atau gagal.
- Crash soak dan benchmark commit latency/throughput dibanding implementasi
  sinkron; tidak ada klaim peningkatan sebelum hasil terukur.
- Limiter: burst/refill virtual, byte write gagal/parsial, penolakan konfigurasi,
  drain `Close`, dan benchmark limiter aktif/nonaktif.

## 7. Rencana implementasi

1. Review/terima RFC dan putuskan pertanyaan terbuka.
2. Model antrean byte + fault/race test; prototipe parsial, tes fault lintas
   transisi parsial tersedia: create/write/sync SST dan append/sync manifest
   diuji dengan recovery dari WAL; fault directory/rename dan crash di tiap
   transisi masih diperlukan.
3. Implementasikan worker compaction, limiter, dan observabilitas terpisah.
   Worker compaction aktif default bersama worker flush (`DisableBackgroundCompaction`
   untuk memaksa sinkron). Validasi input aktif sebelum instal edit, drain `Close`,
   statistik `CompactionInProgress`/`CompactionJobs`, fault create, dan uji
   konkurensi commit/snapshot tersedia; limiter compaction belum.
4. Promosi default dilakukan bersama `DisableBackgroundFlush`/`DisableBackgroundCompaction`,
   uji default/opt-out, dan smoke `make check`; crash soak serta benchmark
   pembanding tetap wajib sebelum klaim peningkatan performa. Batas RSS/overhead
   allocator dan fault directory/rename tetap di luar cakupan implementasi awal.

## 8. Risiko dan pertanyaan terbuka

1. Apakah API `Commit` boleh menunggu tanpa batas saat disk lambat, atau perlu
   API context baru? Saat ini `Commit` tetap default tanpa batas demi kompatibilitas,
   sedangkan `Engine.CommitContext`/`kv.DB.ApplyContext`/`PutContext`/`DeleteContext`
   menyediakan pembatalan per operasi saat menunggu kapasitas flush.
2. Bagaimana memilih limit antrean: byte tetap, proporsi anggaran memori, atau
   keduanya? Apa default profil S/M/L?
3. Apakah Close selalu drain tanpa tenggat, atau menerima context/deadline baru?
   Bagaimana objek Engine dipakai setelah Close gagal? Implementasi saat ini
   mempertahankan `Close` drain tanpa tenggat dan mengembalikan error drain;
   objek dianggap tidak dapat dipakai lagi setelah `Close` dipanggil.
4. Apakah error flush membuat Engine menolak commit segera, atau tetap menerima
   sampai debt mencapai hard limit? Syarat WAL retention harus dibuktikan.
5. Bagaimana snapshot panjang membatasi pembersihan file dan memori compaction?
6. Untuk ekspansi limiter ke compaction/baca atau pembatalan drain, perlu RFC
   lanjutan; implementasi awal hanya membatasi write SST flush.

## 9. Dokumen yang perlu diperbarui

`TODO.md`, `CHANGELOG.md`, dan pengujian limiter diperbarui bersama implementasi
awal. `docs/CONCURRENCY_MODEL.md`, `docs/LIMITS.md`, `docs/FORMAL_SPECS.md`, dan
`specs/Compaction.tla` tetap perlu diperbarui saat RFC diterima atau compaction
latar mulai dikerjakan.
