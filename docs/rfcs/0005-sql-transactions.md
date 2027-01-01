# RFC 0005: Transaksi SQL di Atas Engine Durabel

- **Status:** Diterima; tahap 0–6 selesai, integrasi on-disk lanjutan/spill belum diimplementasikan
- **Penulis:** dibantu AI; menunggu maintainer
- **Tanggal:** 2026-12-27
- **Area:** sql / engine / protokol
- **Issue/PR terkait:** #74 (serialisasi penulis sementara, ADR-0047); ADR-0050 (tahap 0–1); ADR-0051 (tahap 2); ADR-0052 (tahap 3); ADR-0053 (tahap 4); ADR-0054 (tahap 5); ADR-0055 (tahap 6)

## 1. Ringkasan

RFC ini mengusulkan cara menghubungkan transaksi ke data SQL yang durabel, sehingga `BEGIN`/`COMMIT`/`ROLLBACK`, savepoint, dan level isolasi berlaku lintas koneksi. Intinya: snapshot memakai versi yang sudah disimpan engine LSM, tulisan disangga di memori per transaksi, konflik dicegah dengan kunci baris, dan commit menjadi satu batch WAL. Format on-disk tidak berubah.

## 2. Motivasi

- `BEGIN`, `COMMIT`, dan `ROLLBACK` saat ini error sintaks. Banyak driver, ORM, dan alat migrasi memakainya, jadi ini menghambat rilis 0.5.
- `internal/txn` bekerja di atas `mvcc.Store` yang hanya ada di memori dan tidak terhubung ke data SQL.
- Penulis SQL diserialkan dengan satu semaphore per `Catalog` (ADR-0047). Semaphore itu tidak bisa dipegang sepanjang transaksi eksplisit: satu klien yang diam di tengah transaksi akan menghentikan seluruh penulis lain.

## 3. Kondisi saat ini

Diperiksa pada `main` `bc30cc1`. Angka berasal dari uji sementara di mesin pengembangan dengan filesystem memori; pakai sebagai petunjuk arah, bukan benchmark.

| Fakta | Akibat untuk desain |
|---|---|
| Kunci internal engine adalah `user_key ‖ ^seq ‖ kind`; satu batch mendapat satu `seq` dan satu record WAL | Versi dan atomisitas commit sudah tersedia di engine |
| `Engine.Snapshot` memegang versi file, memtable, dan `seq` | Snapshot transaksi tidak perlu store versi kedua |
| `kv.Snapshot.Get` memindai dari kunci pertama: sekitar 0,19 ms pada 1.000 kunci dan 40 ms pada 100.000 kunci | Harus diperbaiki sebelum dipakai transaksi |
| Compaction tidak dimulai selama ada snapshot. Beban uji yang sama menjalankan 8 job tanpa snapshot dan 0 job saat satu snapshot ditahan | Transaksi panjang akan menumpuk file L0 |
| Batch di atas `MaxFlushBytes` (default 2 × memtable = 32 MiB) ditolak `IC2007`, sedangkan batas transaksi default 64 MiB | Batas harus disamakan agar kegagalan tidak baru muncul saat `COMMIT` |
| Setiap `ScanRange` membuat snapshot sendiri | Satu `SELECT` dengan JOIN dapat membaca dua titik waktu berbeda |
| Kunci entri indeks memuat locator baris | Dua baris dengan nilai `UNIQUE` sama menulis kunci berbeda, jadi konflik tulis per kunci saja tidak cukup |
| `AllocateRowID` dikunci per `Session` dan menulis durabel per baris | Hanya aman karena semaphore tulis; perlu alokator bersama |
| Simple Query multi-pernyataan meng-commit tiap pernyataan | Berbeda dari PostgreSQL, yang memakai satu transaksi implisit |
| `ReadyForQuery` selalu melaporkan `I` | Klien tidak dapat mengetahui status transaksi |

## 4. Desain

### 4.1 Gambaran

```text
Session ── TxnStore (sql.Store + scan) ──┬── write set lokal (menang)
                                         └── kv.Snapshot pada read_seq
   │ kunci baris / penjaga / tabel ── LockManager
   └ COMMIT ── commitMu: validasi → satu kv.Batch → catat commit terbaru
```

`Session.store` tetap menjadi titik integrasi. Selama transaksi, `Session` memakai `TxnStore` yang menggabungkan snapshot dengan tulisan lokal, sehingga executor, planner, dan validasi constraint sebagian besar tidak berubah. Pernyataan autocommit memakai jalur yang sama sebagai transaksi satu pernyataan.

### 4.2 Timestamp

Transaksi memakai `seq` engine sebagai `read_seq` dan `commit_seq`. HLC belum dipakai untuk versi on-disk.

- `seq` sudah durabel, naik ketat, dan pulih dari WAL.
- Nilai HLC (milidetik Unix digeser 16 bit) jauh lebih besar daripada `seq` yang realistis. Peralihan ke HLC untuk replikasi atau `AS OF` tetap mungkin tanpa membalik urutan versi, tetapi memerlukan RFC sendiri.

`mvcc.Store` tidak dipakai pada jalur produksi. Perannya menjadi model referensi untuk uji diferensial.

### 4.3 Pembacaan

| Level | Snapshot |
|---|---|
| `READ COMMITTED` (default PostgreSQL) | Satu snapshot baru per pernyataan |
| `REPEATABLE READ` | Satu snapshot per transaksi, diambil pada pernyataan pertama |
| `SERIALIZABLE` | Ditolak `0A000` sampai tahap 6; tidak diturunkan diam-diam |

`READ UNCOMMITTED` diperlakukan sebagai `READ COMMITTED`, sama seperti PostgreSQL. Seluruh pembacaan dalam satu pernyataan memakai snapshot yang sama. `SELECT` biasa tidak mengambil kunci.

### 4.4 Kunci tulis

Penulis mengambil kunci lewat `LockManager` yang sudah ada dan memegangnya sampai transaksi selesai.

| Kunci | Mode | Diambil oleh |
|---|---|---|
| Tabel | shared | `INSERT`, `UPDATE`, `DELETE`, `COPY FROM`, `SELECT ... FOR UPDATE/SHARE` |
| Tabel | exclusive | DDL pada tabel tersebut dan tabel yang dirujuk foreign key-nya |
| Baris | exclusive | `UPDATE`, `DELETE`, `SELECT ... FOR UPDATE` |
| Penjaga kunci unik (tabel, kolom, tuple) | exclusive | Insert, delete, atau perubahan nilai pada PK/`UNIQUE` |
| Penjaga kunci unik milik tabel induk | shared | Insert/update anak yang merujuk foreign key |

Penjaga hanya ada di memori dan tidak ditulis ke disk. Penjaga dipisah dari kunci baris agar update kolom biasa pada tabel induk tidak menghalangi insert pada tabel anak. Tuple yang memuat `NULL` tidak memerlukan penjaga.

Setelah kunci didapat, penulis memeriksa apakah kunci itu di-commit transaksi lain setelah snapshot-nya:

- **`READ COMMITTED`:** ulangi pernyataan dengan snapshot baru sambil tetap memegang kunci yang sudah didapat. Update bersamaan mengantre dan tidak gagal `40001`; insert duplikat menunggu, lalu menerima `23505`. Pengulangan dibatasi; bila batas habis, kembalikan `40001`.
- **`REPEATABLE READ`:** gagal `40001`.

Deadlock ditangani deteksi yang sudah ada (`40P01`). Tunggu kunci mengikuti context, dan `lock_timeout` ditambahkan sebagai batas eksplisit.

### 4.5 Commit

`commitMu` tingkat database membuat validasi dan urutan `seq` atomik:

1. Periksa status, umur, dan ukuran transaksi.
2. Validasi write set dan penjaga terhadap tabel commit terbaru. Untuk `READ COMMITTED`, pembandingnya adalah snapshot pernyataan yang menulis kunci itu. Dengan kunci pada 4.4, langkah ini seharusnya selalu lolos; ia menjadi lapisan pengaman kedua.
3. Tulis satu `kv.Batch`, yaitu satu record WAL yang di-`fsync`.
4. Catat kunci dan penjaga dengan `seq` baru, lalu pasang katalog baru bila ada DDL.
5. Lepas `commitMu`, kunci, dan snapshot, baru kirim ack ke klien.

**Tabel commit terbaru** adalah map di memori dari kunci ke `seq` terakhir. Map ini menghindari pembacaan disk di dalam `commitMu`, dan tetap mencatat penghapusan walaupun tombstone-nya sudah dibuang compaction. Entri yang lebih tua dari snapshot aktif tertua dipangkas. Ukurannya dibatasi: bila penuh, batas bawah dinaikkan dan transaksi yang snapshot-nya lebih tua gagal `40001` saat menulis. Setelah restart map kosong, dan itu benar karena tidak ada transaksi yang bertahan melewati restart.

Commit penjaga *shared* juga dicatat. Dengan begitu, penghapusan baris induk mendeteksi insert anak yang di-commit setelah snapshot-nya. Dua pemegang *shared* tidak saling konflik.

Seluruh penulis data SQL harus melewati jalur ini, termasuk DDL, `COPY FROM`, dan pemanggil `KVMap`.

### 4.6 Hasil commit yang tidak pasti

- Pembatalan context sebelum langkah 3 berarti rollback. Setelah langkah 3 dimulai, pembatalan diabaikan sampai hasilnya diketahui.
- Bila append atau `fsync` WAL gagal, record mungkin tersimpan mungkin tidak. Server mengembalikan kode baru dengan SQLSTATE `08007` dan **tidak pernah** `40001`, karena klien mengulang `40001` secara otomatis dan dapat menulis dua kali. Engine sudah menolak tulisan berikutnya sampai dibuka ulang.

### 4.7 Protokol dan SQL

- Sintaks: `BEGIN`/`START TRANSACTION` dengan level isolasi dan `READ ONLY`/`READ WRITE`, `COMMIT`/`END`, `ROLLBACK`/`ABORT`, `SAVEPOINT`, `ROLLBACK TO`, `RELEASE`, `SET TRANSACTION`, dan `SHOW transaction_isolation`.
- `ReadyForQuery` mengirim `I`, `T`, atau `E`.
- Setelah error di dalam transaksi, status menjadi `E`. Hanya `ROLLBACK`, `ROLLBACK TO`, dan `COMMIT` yang diterima; `COMMIT` pada status ini melakukan rollback dan membalas tag `ROLLBACK`. Pernyataan lain ditolak `25P02`.
- `BEGIN` di dalam transaksi (`25001`) serta `COMMIT`/`ROLLBACK` di luar transaksi (`25P01`) hanya menghasilkan peringatan, sehingga `NoticeResponse` perlu ditambahkan.
- Satu pesan Simple Query multi-pernyataan menjadi satu transaksi implisit, dan rangkaian Extended Query menjadi satu transaksi implisit sampai `Sync`. Ini mengubah perilaku saat ini agar sesuai PostgreSQL.
- Portal ditutup saat transaksi selesai. Prepared statement tetap ada.
- `SET` di dalam transaksi dibatalkan oleh rollback.
- Koneksi putus, `Terminate`, dan shutdown server selalu melakukan rollback serta melepas kunci dan snapshot.

### 4.8 Katalog dan DDL

Transaksi menyimpan salinan katalog immutable yang diambil bersama snapshot-nya, sehingga skema dan data berasal dari titik yang sama. Kunci tabel mencegah DDL mengubah tabel yang sedang ditulis.

Pada tahap 5, DDL di dalam transaksi eksplisit maupun implisit menulis katalog dan entri indeks ke write set yang sama dengan DML, sehingga seluruh batch bisa di-commit atau di-rollback atomik. State katalog hasil DDL disimpan sebagai overlay privat transaksi dan baru dipasang ke `Catalog.state` setelah batch KV berhasil durable. DDL dari dua transaksi saling konflik pada kunci katalog; kunci tabel eksklusif yang sama juga melindungi pemeliharaan indeks dan backfill.

### 4.9 Rowid

Alokator rowid dipindah dari `Session` ke tingkat database dan memesan ID per blok secara durabel, di luar transaksi. Rollback atau restart meninggalkan celah, tetapi ID tidak pernah dipakai ulang. Ini juga menghilangkan satu `fsync` per baris.

### 4.10 Batas sumber daya

- Batas write set efektif adalah nilai terkecil antara `txn_max_size` dan kapasitas batch engine, dihitung dengan overhead per operasi. Pelanggaran dilaporkan pada pernyataan yang melewatinya, bukan saat `COMMIT`.
- Total write set semua transaksi memiliki anggaran bersama, agar banyak koneksi tidak menghabiskan RAM.
- Umur transaksi pada tahap 1–3 hanya diperiksa saat ada operasi. Klien yang diam tetap memegang kunci dan snapshot, jadi tahap 4 menambahkan pengawas aktif untuk `max_txn_age` dan `idle_in_transaction_timeout` (`25P03`).
- Spill ke disk dan commit multi-batch berada di luar cakupan RFC ini.

### 4.11 Perubahan engine

1. `Snapshot.Get` memakai seek terarah.
2. Snapshot dan hasil commit mengekspos `seq`.
3. Compaction boleh berjalan saat ada snapshot. Versi yang dipin menahan file lamanya, dan snapshot baru selalu mengambil `seq` terbaru, jadi output compaction cukup memuat versi terbaru. Akibatnya beralih dari penumpukan L0 menjadi ruang disk sementara. Argumen ini harus dibuktikan lewat perubahan `specs/Compaction.tla`, uji model, dan crash test sebelum batasan lama dihapus.

### 4.12 Urutan kunci

`LockManager` → `commitMu` → mutex katalog → engine. Tidak ada tunggu kunci baris sambil memegang `commitMu`. Semaphore ADR-0047 dihapus pada akhir tahap 2.

`commitMu` dipegang selama `fsync`. Ini tidak memperburuk keadaan sekarang karena engine sudah menahan mutex-nya selama `fsync`, tetapi group commit antar transaksi belum tercapai. Pemisahan append dan `fsync` menjadi pekerjaan lanjutan setelah ada benchmark.

### 4.13 Implementasi tahap 2

- `Catalog` memegang `LockManager`, `committer`, dan satu `rowIDAllocator` tingkat database. Kunci tabel (`0x03 't'`), baris (`0x03 'r'`), penjaga unik/FK (`0x03 'g'`), dan katalog (`0x03 'c'`) memakai ruang kunci in-memory bersama.
- `INSERT`/`UPDATE`/`DELETE`/`COPY FROM` mengambil kunci tabel shared (termasuk tabel induk dan anak foreign key) sebelum snapshot. `INSERT`/`UPDATE` mengambil penjaga PK/UNIQUE/indeks unik exclusive dan penjaga FK induk shared sebelum membaca baris; `UPDATE`/`DELETE` mengambil kunci baris exclusive. DDL mengambil kunci katalog exclusive lalu kunci tabel exclusive terurut.
- Bila kunci yang didapat bertabrakan dengan commit setelah snapshot, `READ COMMITTED` mengulang pernyataan dengan snapshot baru sambil memegang kunci (maksimal 1024 kali), sedangkan `REPEATABLE READ` gagal `IC2001`. Tabel commit terbaru mencatat kunci shared dan exclusive; validasi penjaga shared hanya membandingkan commit exclusive agar insert anak bersamaan ke induk yang sama tidak saling konflik.
- `rowIDAllocator` memesan blok 256 ID durabel di luar transaksi; rollback atau restart meninggalkan celah, tetapi ID tidak dipakai ulang.
- Semaphore ADR-0047 dihapus. `specs/TxnCommit.tla` memeriksa validasi, append, pencatatan, ack, dan append ambigu; uji diferensial menjalankan jadwal acak yang sama pada `internal/txn`/`mvcc.Store` dan jalur commit SQL di atas `KVStore`, lalu memeriksa `CheckHistory`.
- Kunci tabel `SELECT ... FOR UPDATE/SHARE` diambil lewat `LockManager` transaksi pada `Session`; penyatuan penuh dengan `Catalog.locks` dan DML lintas transaksi eksplisit diselesaikan pada tahap 3. Format on-disk tidak berubah.

### 4.14 Implementasi tahap 3

- `Session` menyimpan state transaksi `sessionTxn`: status `I`/`T`/`E`, level isolasi, mode read-only, penanda implisit, pemilik kunci, write set `TxnStore`, salinan pengaturan sesi, serta kunci tulis `writeLocks`. Commit memakai `Catalog.commits` dan `commitMu` yang sama dengan tahap 2; rollback melepas write set, kunci, dan snapshot tanpa menulis apa pun.
- `READ COMMITTED` membuka snapshot baru per pernyataan sambil mempertahankan write set dan kunci; `REPEATABLE READ` dan `SERIALIZABLE` menahan snapshot pertama sampai transaksi selesai. `READ UNCOMMITTED` dipetakan ke `READ COMMITTED`; `SERIALIZABLE` diaktifkan dengan SSI pada tahap 6. DML, `COPY FROM`, dan `SELECT ... FOR UPDATE/SHARE` di dalam transaksi memakai `Catalog.locks` dan tetap mengikuti retry/deadlock tahap 2.
- Status `E` hanya menerima `ROLLBACK`, `ROLLBACK TO`, dan `COMMIT`; `COMMIT` pada status `E` melakukan rollback dengan tag `ROLLBACK`, pernyataan lain ditolak `25P02`. `BEGIN` di dalam transaksi menghasilkan peringatan `25001` lewat `NoticeResponse`; `COMMIT`/`ROLLBACK` di luar transaksi menghasilkan peringatan `25P01`. Keduanya tidak mengubah status transaksi.
- Simple Query multi-pernyataan dan rangkaian Extended Query sampai `Sync` menjadi satu transaksi implisit. Error di dalamnya me-rollback seluruh pernyataan dalam rangkaian dan mengembalikan `ReadyForQuery` `I`; transaksi eksplisit yang gagal tetap memegang status `E`. `Sync` meng-commit transaksi implisit dan menutup portal; prepared statement tetap ada. `SET` di dalam transaksi dipulihkan oleh rollback dan wire mengirim ulang `ParameterStatus` yang berubah.
- DDL implisit satu pernyataan ditunda sampai commit implisit; DDL di dalam transaksi implisit multi-pernyataan atau setelah pernyataan lain sebelum `Sync` ditolak `0A000` agar tidak ada perubahan parsial. DDL di dalam transaksi eksplisit tetap ditolak `0A000` sampai tahap 5. `SET TRANSACTION` hanya dapat mengubah mode sebelum pernyataan pertama (`25001`/`IC2010` setelahnya), dan `SHOW transaction_isolation` melaporkan mode aktif.
- Putus koneksi, `Terminate`, EOF, pembatalan context, dan shutdown server me-rollback transaksi aktif lewat `RollbackActive`. Rincian pengujian ada di [TESTING_QUALITY.md](../TESTING_QUALITY.md) dan keputusan di [DECISIONS.md](../DECISIONS.md) ADR-0052.

### 4.15 Implementasi tahap 4

Tahap 4 diimplementasikan sebagai berikut:

- `SAVEPOINT`, `ROLLBACK TO SAVEPOINT`, dan `RELEASE SAVEPOINT` aktif pada
  transaksi SQL eksplisit. Setiap savepoint menyalin write set
  (`map[string]localWrite` beserta total byte), salinan `runtime.settings`,
  dan peta `writeLocks.recorded`. `ROLLBACK TO` memulihkan ketiganya, membuang
  savepoint setelah titik tujuan, mempertahankan savepoint tujuan, dan
  mengubah status `E` kembali ke `T`; `RELEASE` membuang savepoint tujuan
  beserta seluruh savepoint setelahnya. Nama ganda memakai pencarian LIFO.
  Kunci `LockManager` tidak dilepas oleh rollback ke savepoint dan baru
  dilepas saat commit/rollback transaksi.
- Savepoint di luar transaksi ditolak `IC2009` (`25P01`). `SAVEPOINT` dan
  `RELEASE` pada status `E` ditolak `IC2011` (`25P02`); `ROLLBACK TO` tetap
  diizinkan untuk memulihkan transaksi. Nama savepoint yang tidak ada
  dipetakan ke kode baru `IC2012` (`3B001`) agar sesuai SQLSTATE PostgreSQL.
- Batas write set SQL memakai `txn.TransactionLimits{MaxWrites, MaxBytes}`.
  `TxnStore.Apply` menghitung kunci unik dan estimasi byte
  `len(key)+len(value)+40` (menyamai overhead batch engine), memeriksa
  sebelum mutasi, dan mengembalikan `txn.ErrTxnTooLarge` → `IC2004`
  (`54000`). Batas byte efektif adalah nilai minimum `txn-max-bytes` dan
  kapasitas `MaxFlushBytes` worker engine yang diekspos lewat
  `BatchCapProvider`; pelanggaran dilaporkan pada pernyataan, bukan saat
  `COMMIT`.
- Default SQL adalah `MaxAge=1h`, `IdleTimeout=5m`, `MaxWrites=100000`, dan
  `MaxBytes=64MiB`. CLI `start` mengekspos `--max-txn-age`,
  `--idle-in-transaction-timeout`, `--txn-max-writes`, dan
  `--txn-max-bytes`; nilai nol menonaktifkan batas terkait. Nilai negatif
  ditolak `IC2004`.
- Pemeriksaan lazy tetap dilakukan di awal pernyataan SQL dan operasi COPY.
  Pengawas aktif di `internal/wire/pg` berjalan lewat `env.Go` dengan
  `context.CancelFunc` dan `WaitGroup`; interval adaptif seperempat batas
  terpendek (10 ms–1 dtk). Saat kedaluwarsa, `Session.ExpireTransactionIfTimedOut`
  me-rollback transaksi, melepas kunci/snapshot, dan menyimpan fatal error
  untuk dikirim sebagai `FATAL` pada pesan klien berikutnya.
- `Session.mu` melindungi state transaksi dari pengawas. Penanda
  `wireActive` mencegah pengawas membatalkan transaksi saat handler sedang
  memproses/menulis pesan; aktivitas diperbarui setelah pernyataan dan setelah
  pesan selesai agar waktu eksekusi tidak dihitung sebagai idle. Pemeriksaan
  ulang umur setelah pernyataan memastikan transaksi yang melampaui
  `max_txn_age` selama pernyataan berjalan ditolak sebelum hasil sukses
  dikirim.

Cakupan tahap ini belum termasuk DDL transaksional (tahap 5), `SERIALIZABLE`
SQL/SSI (tahap 6), maupun pemindahan `internal/txn`/`mvcc.Store` ke
penyimpanan on-disk SQL.

### 4.16 Implementasi tahap 5

Tahap 5 diimplementasikan tanpa mengubah format on-disk:

- `sessionTxn` menyimpan `ddlState *catalogState`, `ddlBaseVer`, `ddlKeys`,
  dan `baseCatalog`. `stageTxnDDL` menjalankan mutator katalog murni yang
  sama dengan autocommit (`applyCatalogStatement`), lalu menulis record
  katalog dan pemeliharaan indeks ke `TxnStore` transaksi.
- Kunci katalog (`0x03 'c'`) dan kunci tabel target/induk FK diambil dengan
  owner transaksi lewat `tx.wlocks`, sehingga dipegang sampai commit atau
  rollback. Nama target DDL memakai state staged bila transaksi sudah punya
  DDL sebelumnya.
- `openTxnStatementView` memasang overlay `ddlState` ke setiap tampilan
  katalog pernyataan. Dengan demikian DML setelah DDL dalam transaksi yang
  sama melihat tabel/indeks baru, termasuk pada `READ COMMITTED` yang membuka
  snapshot baru.
- Pemeliharaan indeks (`collectIndexMaintenance`) memakai snapshot terbaru
  yang digabung dengan write set transaksi. Ini penting untuk
  `REPEATABLE READ`: snapshot pernyataan bisa lebih lama daripada commit DDL
  lain sebelum kunci eksklusif diperoleh, sedangkan kunci tabel membuat
  target stabil setelah dikunci.
- Saat commit, seluruh write set DML + katalog + indeks menjadi satu batch
  `ApplySeq`/WAL. Kunci katalog/indeks hasil DDL dicatat di `ddlKeys` dan
  dikecualikan dari validasi `readSeq` karena sudah dilindungi kunci
  eksklusif; kunci DML biasa tetap divalidasi. Setelah batch berhasil,
  `Catalog.installTxnState` memasang state katalog baru sebelum kunci
  transaksi dilepas.
- Rollback transaksi membuang write set dan overlay katalog privat tanpa
  memutasi katalog shared. Savepoint juga menyimpan pointer state katalog
  dan `ddlKeys`; `ROLLBACK TO` memulihkan katalog, write set, dan kunci
  DDL ke titik savepoint.
- Jalur DDL implisit tahap 3 (`ddlStmt`/penundaan commit) dihapus; Simple
  Query multi-pernyataan dan Extended pipeline memperlakukan DDL+DML sebagai
  satu transaksi atomik. DDL autocommit di luar transaksi tetap memakai
  `Catalog.ApplyDDL`.
- Describe protokol memakai overlay katalog transaksi sehingga Parse/Bind
  Extended terhadap objek yang baru dibuat dalam transaksi yang sama tetap
  dapat menyelesaikan metadata.

Uji mencakup commit/rollback DDL, DDL+DML kedua urutan, backfill indeks,
savepoint DDL, kegagalan DDL, reopen, `REPEATABLE READ`, batas byte,
Describe, jalur wire, dan crash SIGKILL setelah commit batch DDL+DML.

### 4.17 Implementasi tahap 6

Tahap 6 mengaktifkan `SERIALIZABLE` SQL dengan implementasi SSI native di lapisan SQL, bukan memakai `txn.Manager` yang terikat `mvcc.Store` in-memory:

- `TxnStore` memiliki sink `ssiReadSet`. `Get` mencatat kunci yang dibaca (termasuk `found=false`), sedangkan `ScanPrefix`/`ScanRange` mencatat rentang setengah-terbuka. Pembacaan yang dilayani write set lokal tidak dicatat sebagai pembacaan snapshot.
- `sessionTxn` menyimpan `ssiReadSet`; transaksi Serializable memakai jalur snapshot tetap seperti `REPEATABLE READ` sehingga snapshot tidak berpindah antar-pernyataan.
- Graf SSI disimpan pada `committer` dan seluruh pemeriksaan siklus berjalan di bawah `committer.mu`, bersamaan dengan validasi commit dan apply batch. Algoritma tepi rw/wr/ww, deteksi siklus, dan pruning diport dari `internal/txn/ssi.go` dengan timestamp diganti commit `seq`.
- Commit transaksi tulis menjalankan pemeriksaan siklus sebelum `ApplySeq`. Commit seq belum tersedia sebelum apply, sehingga kandidat memakai seq sentinel maksimum yang ekuivalen dengan seq baru untuk pemeriksaan tepi; setelah apply, record disimpan dengan seq asli. Transaksi read-only divalidasi dengan commit seq 0 tanpa batch KV.
- Semua transaksi SQL yang commit menambahkan record write-only (read set kosong) ke graf. Ini menutup anomali predikat antara pembaca Serializable dan penulis RC/RR tanpa mengubah isolasi penulis tersebut.
- Savepoint menyimpan dan memulihkan read set SSI bersama write set, pengaturan, kunci, dan state katalog.
- Error siklus memakai `txn.ErrSerializationFailure` yang sudah dipetakan `IC2001`/`40001`; transaksi gagal di-rollback oleh jalur commit yang ada.

Cakupan ini tidak mengubah format on-disk, WAL, atau manifest. Record SSI tetap advisory dan hanya di memori; setelah restart tidak ada transaksi SQL yang bertahan.

## 5. Alternatif

| Opsi | Alasan ditolak |
|---|---|
| Tidak melakukan apa-apa | Aplikasi yang memakai transaksi tidak dapat berjalan |
| Pegang semaphore ADR-0047 sepanjang transaksi | Satu klien diam menghentikan semua penulis |
| `mvcc.Store` sebagai cache di depan engine | Seluruh data harus muat di RAM, dan ada dua sumber kebenaran |
| Encode versi HLC di dalam kunci SQL | Versi menjadi ganda dengan `seq` engine dan mengubah format on-disk |
| Optimistis murni tanpa kunci | `READ COMMITTED` akan sering gagal `40001`, sedangkan aplikasi PostgreSQL tidak mengharapkannya |
| Baca `seq` terbaru dari engine saat validasi | Membaca disk di dalam `commitMu`, dan tombstone yang sudah dibuang tidak terlihat |

## 6. Dampak

| Aspek | Penilaian |
|---|---|
| Format on-disk | Tidak berubah; database lama dapat langsung dibuka |
| SQL dan protokol | Fitur baru. Multi-pernyataan Simple Query menjadi atomik (perubahan perilaku) |
| API `kv` | Penambahan `seq` pada snapshot/batch; tidak ada yang dihapus |
| Upgrade / downgrade | Tidak ada migrasi |
| Keamanan | Write set di RAM berisi data pengguna dan tidak boleh masuk log. Transaksi diam menjadi jalur penghabisan sumber daya, sehingga batas pada 4.10 wajib ada |
| Performa | Penulis pada baris berbeda dapat berjalan bersamaan sampai commit. DML masih memindai seluruh tabel untuk validasi constraint; itu masalah terpisah |
| Memori | Write set, tabel kunci, dan tabel commit terbaru; semuanya berbatas |

## 7. Rencana pengujian

- **Uji diferensial:** history acak ber-seed dijalankan pada implementasi baru dan `internal/txn` di atas `mvcc.Store`, lalu diperiksa `CheckHistory`.
- **Anomali antar koneksi:** lost update, dirty read, non-repeatable read, write skew, `UNIQUE` dan foreign key bersamaan, serta DDL bersamaan dengan DML. Enam uji `TestConcurrency_*` harus tetap lulus tanpa semaphore.
- **Crash:** `kill -9` di sekitar commit. Transaksi yang di-ack terlihat utuh; yang tidak di-ack terlihat utuh atau tidak sama sekali.
- **Fault injection:** kegagalan append dan `fsync` menghasilkan `08007`, bukan `40001`.
- **Kebocoran:** setelah commit, rollback, putus koneksi, dan timeout, tidak ada kunci, snapshot, atau goroutine yang tersisa.
- **Spesifikasi:** `specs/TxnCommit.tla` untuk urutan validasi, append, pencatatan, dan ack.
- **Klien nyata:** `psql`, pgx, psycopg 3, node-postgres, pgjdbc, dan `pgbench` dengan skrip transaksi bawaan.
- Fuzz parser untuk sintaks baru, `-race`, dan benchmark sebelum/sesudah.

## 8. Rencana implementasi

| Tahap | Isi | Syarat selesai |
|---|---|---|
| 0 | Perubahan engine 4.11 | Uji model dan crash test lulus; compaction berjalan saat snapshot ditahan |
| 1 | `TxnStore`, snapshot per pernyataan, `commitMu`, dan tabel commit terbaru untuk autocommit; semaphore masih ada | Uji SQL lama lulus tanpa perubahan hasil |
| 2 | Kunci baris, penjaga, kunci tabel, dan alokator rowid; semaphore dihapus | Uji konkurensi dan diferensial lulus |
| 3 | `BEGIN`/`COMMIT`/`ROLLBACK`, status `I`/`T`/`E`, transaksi implisit | Klien nyata lulus skenario transaksi |
| 4 | Savepoint, batas sumber daya, dan pengawas timeout | Uji kebocoran dan batas lulus |
| 5 | DDL di dalam transaksi | Rollback DDL dan crash test lulus |
| 6 | `SERIALIZABLE` (SSI) | Checker isolasi bersih pada level ini |

Setiap tahap dipecah menjadi PR kecil. Usulan syarat rilis 0.5 adalah tahap 0 sampai 4.

## 9. Risiko dan keputusan yang diminta

Risiko terbesar:

- Melonggarkan compaction saat ada snapshot menyentuh jalur durabilitas.
- Jalur tulis yang lupa mengambil penjaga akan melanggar constraint tanpa error. Pengambilan penjaga perlu dipusatkan di `mutationBatch`.
- SSI pada tahap 6 mencatat rentang baca. Karena DML memindai seluruh tabel, hampir semua penulis pada tabel yang sama akan dianggap konflik sampai validasi constraint memakai indeks.

Keputusan maintainer (2026-12-27): kelima rekomendasi berikut diterima.

1. **`READ COMMITTED` dengan kunci dan pengulangan pernyataan (4.4).** Rekomendasi: setuju, karena paling dekat dengan perilaku PostgreSQL. Biayanya implementasi lebih rumit daripada optimistis murni.
2. **`seq` engine sebagai timestamp, HLC ditunda (4.2).** Rekomendasi: setuju.
3. **DDL di dalam transaksi untuk 0.5.** Keputusan awal: tidak wajib. Implementasi tahap 5 kemudian tetap mendaratkan DDL transaksional sebelum 0.5 karena fondasi write set/kunci tahap 1–4 sudah tersedia; alat migrasi yang membungkus DDL+DML dalam satu transaksi kini didukung.
4. **Default `idle_in_transaction_timeout`.** Rekomendasi: 5 menit. PostgreSQL menonaktifkannya secara default, jadi ini penyimpangan yang disengaja dan perlu didokumentasikan.
5. **Default `max_txn_age`.** Kode memakai 5 menit, sedangkan rancangan konfigurasi menyebut 1 jam. Rekomendasi: 1 jam setelah pengawas idle tersedia.

## 10. Dokumen yang perlu diperbarui

Saat implementasi: [TRANSACTIONS_MVCC](../TRANSACTIONS_MVCC.md), [POSTGRES_PROTOCOL](../POSTGRES_PROTOCOL.md), [QUERY_PLANNER](../QUERY_PLANNER.md), [TESTING_QUALITY](../TESTING_QUALITY.md), [CLIENT_COMPATIBILITY](../CLIENT_COMPATIBILITY.md), ADR baru di [DECISIONS](../DECISIONS.md) yang menggantikan ADR-0047, `specs/`, `TODO.md`, dan `CHANGELOG.md`.
