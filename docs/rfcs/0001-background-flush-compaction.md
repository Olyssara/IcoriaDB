# RFC 0001: Flush dan Compaction Latar Berbatas

- **Status:** Draf; prototipe flush opsional parsial, RFC belum diterima
- **Penulis:** dibantu AI; menunggu maintainer
- **Tanggal:** 2026-12-21
- **Area:** engine
- **Issue/PR terkait:** #12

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
4. **I/O limiter (usulan untuk ditinjau):** limiter token membatasi byte tulis
   fisik SST dari worker flush; tahap awal tidak membatasi WAL, manifest,
   compaction, atau baca ulang untuk checksum/hash. Charge bersifat konservatif
   atas byte yang dicoba ditulis—kegagalan tidak mengembalikan token. Limiter
   hanya menunda sebelum write; tidak boleh melewati checksum, sync, atau urutan
   persistensi. Opsi nonaktif mempertahankan perilaku saat ini. Algoritme burst,
   nama/kontrak konfigurasi, dan batas tunggu belum diputuskan.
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
- Untuk limiter: jam virtual menguji burst/refill dan batas byte; fault write
  memastikan kegagalan tetap mengembalikan error dan tidak merusak drain `Close`.
  Benchmark limiter aktif/nonaktif mengukur throughput flush dan stall commit.
- Crash soak dan benchmark commit latency/throughput dibanding implementasi
  sinkron; tidak ada klaim peningkatan sebelum hasil terukur.

## 7. Rencana implementasi

1. Review/terima RFC dan putuskan pertanyaan terbuka.
2. Model antrean byte + fault/race test; prototipe parsial, tes fault lintas
   transisi parsial tersedia: create/write/sync SST dan append/sync manifest
   diuji dengan recovery dari WAL; fault directory/rename dan crash di tiap
   transisi masih diperlukan.
3. Implementasikan worker compaction, limiter, dan observabilitas terpisah.
4. Promosikan default hanya setelah crash soak, batas memori, dan benchmark lulus.

Usulan limiter dipisah ke issue [#16](https://github.com/Olyssara/IcoriaDB/issues/16).
Jangan implementasikan sebelum disepakati cakupan, burst, konfigurasi, dan
perilaku shutdown saat worker tertahan.

## 8. Risiko dan pertanyaan terbuka

1. Apakah API `Commit` boleh menunggu tanpa batas saat disk lambat, atau perlu
   API context baru? Saat ini `Commit` tidak menerima context.
2. Bagaimana memilih limit antrean: byte tetap, proporsi anggaran memori, atau
   keduanya? Apa default profil S/M/L?
3. Apakah Close selalu drain tanpa tenggat, atau menerima context/deadline baru?
   Bagaimana objek Engine dipakai setelah Close gagal?
4. Apakah error flush membuat Engine menolak commit segera, atau tetap menerima
   sampai debt mencapai hard limit? Syarat WAL retention harus dibuktikan.
5. Bagaimana snapshot panjang membatasi pembersihan file dan memori compaction?
6. Bagaimana limiter berbasis byte diuji deterministik tanpa memakai jam nyata?
7. Untuk limiter flush tahap awal, apakah write SST saja cukup; byte dihitung
   dari ukuran write fisik atau byte yang berhasil; bagaimana memilih burst dan
   batas tunggu `Close` tanpa API pembatalan?

## 9. Dokumen yang perlu diperbarui

`TODO.md`, `CHANGELOG.md`, `docs/CONCURRENCY_MODEL.md`, `docs/LIMITS.md`,
`docs/FORMAL_SPECS.md`, `specs/Compaction.tla`, dan pengujian terkait setelah
RFC diterima dan implementasi dimulai.
