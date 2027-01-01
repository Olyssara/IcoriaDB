# Transaksi dan MVCC

Dokumen ini menjelaskan fondasi transaksi dan MVCC IcoriaDB. Implementasi
dimulai pada Fase 4; bagian yang belum ada ditandai eksplisit.

## Hybrid Logical Clock (HLC)

`internal/mvcc/hlc.go` menyediakan `Timestamp` 64-bit dan `Clock` HLC untuk
memberi urutan kejadian yang monoton tanpa bergantung pada sinkronisasi jam
sempurna antar-node.

### Tata letak timestamp

| Bit | Isi |
|---|---|
| 63..16 | milidetik Unix (`Physical`, 48 bit) |
| 15..0 | counter logis (`Logical`, 16 bit) |

Nilai `Timestamp` dibandingkan sebagai `uint64` biasa: urutan numerik sama
dengan urutan HLC. `MakeTimestamp` menolak komponen fisik di atas
`MaxPhysicalMillis` dengan `ErrClockOverflow`. `Physical`, `Logical`,
`WallTime`, dan `String` menyediakan akses baca tanpa mengubah nilai.

### Operasi clock

`Clock` memakai `env.Clock` (tidak pernah `time.Now` langsung) sehingga dapat
dijalankan deterministik dengan `env.SimClock`.

- `Now()` untuk event lokal. Bila waktu dinding lebih besar dari komponen fisik
  terakhir, timestamp menjadi `(wall, 0)`. Bila jam diam atau mundur, counter
  logis naik; overflow counter logis menaikkan komponen fisik sebesar 1 ms dan
  mereset counter ke 0.
- `Receive(remote)` untuk event penerimaan. Implementasi mengikuti aturan HLC
  standar: ambil physical maksimum dari jam lokal, state lokal, dan remote;
  bila physical yang menang sama dengan state lokal dan/atau remote, counter
  logis dihitung dari nilai maksimum yang sesuai lalu ditambah satu; bila jam
  lokal menang ketat, counter direset ke 0.
- `NewClock` memakai batas maju jam remote `DefaultMaxOffset` (5 detik).
  `Receive` menolak remote yang komponen fisiknya melebihi jam lokal +
  `maxOffset` dengan `ErrRemoteTooFarAhead` **tanpa mengubah state**. Nilai
  `maxOffset` negatif ditolak `ErrInvalidMaxOffset`; `maxOffset` 0 menonaktifkan
  pemeriksaan tersebut.
- Kegagalan overflow fisik pada `Now`/`Receive` mengembalikan
  `ErrClockOverflow` tanpa mengubah state. Jam sebelum epoch Unix dijepit ke
  fisik 0.

`Clock` aman dipakai goroutine bersamaan; seluruh `Now`/`Receive` diserialisasi
dengan mutex sehingga timestamp yang dihasilkan unik dan naik ketat.

### Versi dan snapshot

`internal/mvcc/store.go` menyediakan `Store` versi in-memory yang thread-safe
di atas `Timestamp` HLC. Satu `Commit(ts, mutations)` menerapkan seluruh
mutasi secara atomik pada satu timestamp global yang wajib naik ketat
(`ErrTimestampOrder`). Mutasi berisi `Put(key, value)` atau `Delete(key)`
(tombstone); kunci kosong ditolak (`ErrEmptyKey`) sebelum state berubah, dan
bila kunci yang sama muncul beberapa kali dalam satu batch hanya mutasi terakhir
yang disimpan. Batch kosong adalah no-op. Semua input dan output disalin
defensif sehingga mutasi buffer pemanggil tidak memengaruhi versi tersimpan.

Setiap kunci menyimpan riwayat `Version{Timestamp, Value, Deleted}` urut
timestamp naik. `History(key)` mengembalikan seluruh riwayat (termasuk
tombstone), sedangkan `LatestTimestamp(key)` mengembalikan timestamp versi
terbaru suatu kunci.

`Snapshot()` memotong tampilan konsisten pada commit terakhir dan
`SnapshotAt(ts)` memotong pada timestamp historis `ts` (inklusif); timestamp di
masa depan ditolak `ErrSnapshotFuture`. Snapshot tidak berubah oleh commit
setelahnya selama riwayat versi dipertahankan; setelah GC dijalankan, snapshot
yang akan dibaca melewati GC wajib dipin terlebih dahulu (lihat bagian GC).
`Snapshot.Get` mengambil versi terbaru dengan timestamp `<= ts` dan
mengembalikan `ErrNotFound` bila kunci belum ada atau versi terlihat terbaru
adalah tombstone. `Snapshot.Scan` mengembalikan pasangan kunci/nilai yang
terlihat pada snapshot dalam rentang setengah-terbuka `[lower, upper)` terurut
kunci menaik.

## Garbage collection versi (compaction filter + watermark)

`Store` menyediakan GC versi lama melalui *compaction filter* per kunci dan
*watermark* snapshot (ADR-0040):

- `Watermark()` mengembalikan watermark aman saat ini: timestamp pin minimum
  bila ada snapshot yang dipin, atau commit terakhir bila tidak ada pin.
  `Pin(ts)` menahan versi untuk pembaca pada timestamp `ts` dan mengembalikan
  fungsi release idempoten; timestamp masa depan ditolak `ErrSnapshotFuture`,
  sedangkan timestamp di bawah watermark GC yang sudah diterapkan ditolak
  `ErrSnapshotTooOld`. `SnapshotPinned()` dan `SnapshotAtPinned(ts)` mengambil
  snapshot sekaligus pin secara atomik sehingga GC tidak dapat menyela di
  antara pemotongan dan peminaan.
- `GC()` memajukan watermark sampai watermark aman, sedangkan
  `GCTo(watermark)` memakai target eksplisit yang harus monoton
  (`ErrWatermarkRewind`), tidak melewati commit terakhir
  (`ErrWatermarkFuture`), dan tidak melewati pin aktif
  (`ErrWatermarkPinned`). `GCWatermark()` melaporkan watermark terakhir yang
  diterapkan dan `GCStats` melaporkan jumlah versi/kunci yang dipadatkan atau
  dihapus. Pemanggilan dengan watermark yang sama idempoten.
- Compaction filter mempertahankan versi basis terbaru dengan timestamp
  `<= watermark` bila berupa nilai, lalu seluruh transisi setelah watermark.
  Tombstone yang tidak lagi menutupi nilai hidup (tombstone basis atau
  tombstone beruntun di depan state kosong) dibuang; kunci yang seluruh
  versinya terbuang dihapus dari peta. Tombstone di atas watermark yang
  menutupi nilai lama tetap dipertahankan agar snapshot setelah penghapusan
  tidak melihat nilai yang sudah dihapus. `SnapshotAt`/`Pin` untuk timestamp
  di bawah watermark ditolak `ErrSnapshotTooOld`, dan `History` hanya memuat
  versi yang masih dipertahankan.
- `Manager` memin snapshot awal setiap transaksi aktif secara otomatis
  sehingga `Manager.GC()` tidak membuang versi yang masih dibutuhkan transaksi
  berjalan (termasuk transaksi `READ COMMITTED` yang tetap memakai snapshot
  awal untuk pemeriksaan konflik tulis). Pin dilepas ketika transaksi selesai
  lewat commit (termasuk hanya-baca), rollback, abort konflik tulis, abort
  SSI, atau abort deadlock; watermark kemudian dapat maju dan `Manager.GC()`
  memadatkan versi lama. `Manager.GCWatermark()` mengekspos watermark yang
  sudah diterapkan. Snapshot di luar transaksi dari `Manager.Snapshot()` tidak
  dipin otomatis sehingga pemanggil yang membaca melewati GC harus meminnya
  lewat `mvcc.Store.Pin` atau `SnapshotPinned`/`SnapshotAtPinned`.
- GC berjalan di memori di atas `Store`; belum terhubung ke compaction engine
  LSM, `GC_WATERMARK` manifest, maupun persistensi timestamp lintas restart.

## Snapshot isolation dan konflik tulis-menulis

`internal/txn/txn.go` menyediakan `Manager` dan `Txn` di atas `mvcc.Store`
dengan isolasi **snapshot isolation** dan aturan **first-committer-wins**.

- `Manager` memiliki `mvcc.Store` serta `mvcc.Clock`; `NewManager(clock)`
  membuat store kosong (`clock` nil memakai jam nyata lewat
  `mvcc.NewClock(nil)`). Semua commit diserialisasi dengan mutex manager
  sehingga urutan timestamp HLC sama dengan urutan commit dan pemeriksaan
  konflik atomik terhadap commit lain.
- `Begin()` mengambil snapshot pada commit terakhir. `Get` dan `Scan`
  membaca snapshot tersebut ditambah tulisan transaksi sendiri
  (*read-your-writes*); tombstone lokal menghasilkan `mvcc.ErrNotFound`, dan
  `Scan` menggabungkan tulisan lokal ke dalam rentang setengah-terbuka.
- `Set`/`Delete` menyangga mutasi di memori; kunci yang sama dalam satu
  transaksi memakai mutasi terakhir. `Rollback()` membuang buffer tanpa
  menulis ke store. Setelah commit/rollback, seluruh operasi transaksi
  mengembalikan `ErrTxnClosed`.
- `Commit()` memeriksa setiap kunci yang ditulis terhadap versi terbaru di
  store. Bila versi terbaru memiliki timestamp lebih besar dari snapshot,
  transaksi lain sudah commit lebih dulu pada kunci tersebut sehingga commit
  gagal `ErrWriteConflict`, transaksi menjadi *aborted*, dan tidak ada tulisan
  yang diterapkan. Bila tidak ada konflik, `Manager` mengambil timestamp HLC
  baru dan menerapkan seluruh mutasi sebagai satu commit atomik. Transaksi
  tanpa tulisan selesai tanpa mengalokasikan timestamp.
- `CommitTimestamp()` mengembalikan timestamp commit (nol untuk transaksi
  hanya-baca/belum commit); `Manager.LastCommit()` dan `Manager.Snapshot()`
  tersedia untuk observasi.

Snapshot isolation ini murni berbasis kunci yang ditulis: konflik hanya
terdeteksi pada *write-write* terhadap kunci yang sama, sehingga *write skew*
masih mungkin terjadi. Lihat [ADR-0035](DECISIONS.md).

## Level isolasi dan pemetaan protokol

`IsolationLevel` di `internal/txn` memetakan nama level SQL/protokol ke
perilaku transaksi (`ParseIsolationLevel`, `IsolationLevel.String`):

| Nama SQL/protokol | Level internal | Perilaku |
|---|---|---|
| `READ COMMITTED`, `READ UNCOMMITTED` | `ReadCommitted` | `Get`/`Scan` mengambil snapshot commit terbaru pada setiap operasi; read-your-writes tetap menimpa snapshot; konflik tulis tetap diperiksa terhadap snapshot awal transaksi |
| `REPEATABLE READ`, `SNAPSHOT ISOLATION` | `RepeatableRead` | Satu snapshot dipakai seluruh transaksi (snapshot isolation / first-committer-wins) |
| `SERIALIZABLE` | `Serializable` | Snapshot isolation ditambah pelacakan read set dan validasi graf ketergantungan serialisasi saat commit (SSI); siklus dibatalkan dengan `ErrSerializationFailure` |

`Manager.BeginWithIsolation(level)` memvalidasi level (`ErrInvalidIsolation`
untuk nilai tak dikenal) dan `Txn.IsolationLevel()` mengembalikan level aktif.
`Manager.Begin()` tetap setara `RepeatableRead` agar perilaku snapshot
isolation sebelumnya tidak berubah. `READ UNCOMMITTED` dipetakan ke
`ReadCommitted` mengikuti perilaku umum PostgreSQL. Seluruh level yang dikenal
dapat dimulai; `ErrUnsupportedIsolation` dipertahankan untuk kompatibilitas API.
Pemetaan ke SQLSTATE protokol (`ErrWriteConflict`/`ErrSerializationFailure`
sebagai kelas serialization failure `40001`) dilakukan lapisan wire di Fase 5.
Lihat [ADR-0036](DECISIONS.md) dan [ADR-0038](DECISIONS.md).

## SSI untuk SERIALIZABLE

Transaksi `Serializable` memakai snapshot `RepeatableRead` ditambah pelacakan
read set dan validasi graf ketergantungan serialisasi saat commit
(*Serializable Snapshot Isolation* berbasis graf konflik):

- `Get` mencatat kunci yang dibaca (termasuk kunci yang tidak ditemukan/tombstone)
  ke read set; `Scan` mencatat rentang setengah-terbuka `[lower, upper)` yang
  dibaca, sehingga kunci baru yang muncul di rentang tersebut juga dianggap
  berkonflik. Pembacaan yang dilayani tulisan lokal tidak menambah read set.
  Batas rentang disalin saat `Scan` sehingga mutasi buffer pemanggil tidak
  memengaruhi validasi.
- Setiap transaksi `Serializable` yang commit direkam di `Manager` bersama
  `startTS`, `commitTS` (nol untuk transaksi hanya-baca), read set, dan write
  set. Saat commit, manajer membentuk graf ketergantungan atas record yang
  dipertahankan ditambah record baru, lalu menolak commit dengan
  `ErrSerializationFailure` bila terbentuk siklus. Tulisan tidak diterapkan,
  transaksi menjadi *aborted*, kunci dilepas, dan registry dibersihkan.
- Tepi graf mengikuti konflik serialisasi: *write-read* (penulis commit sebelum
  snapshot pembaca dan pembaca membaca kuncinya), *write-write* (dua penulis
  kunci sama dalam urutan commit), dan *read-write* (pembaca melihat versi
  sebelum penulis menulis kunci yang dibacanya). Kombinasi ini menangkap
  *write skew* dua transaksi, anomali read-only, serta siklus yang melibatkan
  `Scan`/kunci absen, sementara transaksi yang dapat diserialkan tetap commit.
- First-committer-wins tetap berlaku untuk konflik tulis-menulis kunci yang
  sama; transaksi tanpa tulisan divalidasi terhadap graf yang sama tetapi tidak
  mengalokasikan timestamp. Pemangkasan `pruneSSILocked` mempertahankan record yang
  dapat dicapai dari penulis yang commit setelah snapshot transaksi
  `Serializable` aktif dan membuang record lain agar pemakaian memori tidak
  tumbuh tanpa batas.
- SSI hanya berlaku di antara transaksi `Serializable`; transaksi `ReadCommitted`
  dan `RepeatableRead` tetap memakai perilaku snapshot isolation masing-masing
  dan tidak ikut divalidasi sebagai bagian graf. Lihat
  [ADR-0038](DECISIONS.md).

## Savepoint

`Txn` menyediakan savepoint bernama di dalam transaksi aktif:

- `Savepoint(name)` menandai titik pemulihan berisi salinan buffer tulisan
  (`writes`/`order`) dan read set SSI (`readKeys`/`readRanges`). Nama kosong
  ditolak `ErrEmptySavepointName`; nama yang sama boleh dibuat berulang dan
  nama terbaru yang dirujuk operasi berikutnya.
- `RollbackToSavepoint(name)` mengembalikan buffer tulisan dan read set ke
  kondisi savepoint, lalu mempertahankan savepoint tersebut aktif dan membuang
  savepoint yang dibuat setelahnya. Tulisan/penghapusan dan pembacaan SSI
  setelah savepoint tidak lagi memengaruhi commit; nama yang tidak ada
  menghasilkan `ErrSavepointNotFound` tanpa mengubah state.
- `ReleaseSavepoint(name)` menghapus savepoint bernama beserta savepoint yang
  dibuat setelahnya tanpa membatalkan tulisan atau read set yang sudah terjadi.
- Seluruh operasi savepoint pada transaksi yang sudah commit/rollback/abort
  mengembalikan `ErrTxnClosed`; commit, rollback, dan abort membersihkan stack
  savepoint. Savepoint tidak melepas kunci baris yang sudah diperoleh; kunci
  tetap dipegang sampai transaksi selesai (perilaku konservatif yang aman).
- Salinan buffer/read set memakai peta dan slice baru sehingga perubahan
  setelah savepoint maupun rollback berulang tidak saling memengaruhi. Lihat
  [ADR-0039](DECISIONS.md).

### Savepoint SQL

RFC 0005 tahap 4 mengekspos kemampuan ini lewat pernyataan standar
`SAVEPOINT <nama>`, `ROLLBACK TO SAVEPOINT <nama>`, dan
`RELEASE SAVEPOINT <nama>` pada `Session` SQL:

- `sessionTxn.savepoints` menyimpan nama, salinan write set
  (`map[string]localWrite` dan `writeBytes`), salinan pengaturan sesi, dan
  salinan `writeLocks.recorded`.
- Nama ganda memakai semantik LIFO: `ROLLBACK TO`/`RELEASE` merujuk savepoint
  bernama terbaru. `ROLLBACK TO` memulihkan state ke titik tersebut, membuang
  savepoint setelahnya, mempertahankan savepoint tujuan, dan mengubah status
  transaksi `E` kembali ke `T`. `RELEASE` membuang savepoint tujuan dan
  seluruh savepoint setelahnya tanpa membatalkan tulisan.
- Kunci `LockManager` yang sudah diperoleh tidak dilepas oleh rollback ke
  savepoint; kunci tersebut tetap dipegang pemilik transaksi sampai `COMMIT`,
  `ROLLBACK`, atau timeout.
- Savepoint di luar transaksi menghasilkan `IC2009` (`25P01`). `SAVEPOINT`
  dan `RELEASE` pada transaksi berstatus `E` menghasilkan `IC2011`
  (`25P02`), sedangkan `ROLLBACK TO` tetap diizinkan sebagai jalur pemulihan.
  Nama yang tidak ditemukan menghasilkan `IC2012` (`3B001`).

### DDL transaksional

Tahap 5 RFC 0005 memindahkan DDL SQL ke jalur write set transaksi:

- `CREATE TABLE`, `DROP TABLE`, `CREATE INDEX`, dan `DROP INDEX` memakai
  mutator katalog murni yang sama dengan DDL autocommit, tetapi hasilnya
  disimpan sebagai `catalogState` staged pada `sessionTxn`.
- Record katalog dan entri indeks hasil backfill/drop ditulis ke
  `TxnStore`, sehingga commit menjadi satu batch KV/WAL bersama DML.
- Kunci katalog dan tabel target/induk FK dipegang owner transaksi sampai
  selesai. State katalog shared baru dipasang setelah batch commit berhasil.
- `READ COMMITTED` membuka snapshot baru per pernyataan dan tetap melihat
  DDL sebelumnya dalam transaksi karena overlay katalog staged.
  `REPEATABLE READ` memakai snapshot data lama, tetapi backfill indeks DDL
  memindai state terbaru yang digabung write set; kunci tabel eksklusif
  membuat target stabil.
- Savepoint menyimpan state katalog dan daftar kunci DDL. Rollback ke
  savepoint mengembalikan katalog, write set, dan pengecualian validasi
  commit ke titik tersebut.
- Kunci katalog/indeks DDL dikecualikan dari validasi `readSeq` karena
  dilindungi kunci eksklusif; kunci DML biasa tetap divalidasi.

## Batas umur dan ukuran transaksi

`internal/txn/limits.go` menambahkan batas konservatif agar transaksi yang
terbengkalai atau menyangga terlalu banyak data tidak menahan snapshot, kunci,
dan memori tanpa batas (ADR-0042):

- `TransactionLimits{MaxAge, MaxWrites, MaxBytes}` dengan nilai nol berarti
  tanpa batas untuk field tersebut; nilai negatif ditolak `ErrInvalidLimits`
  oleh `Validate`, `NewManagerWithOptions`, dan `NewManagerWithLimits`.
  `NewManager` memakai `DefaultTransactionLimits()` (`MaxAge` 5 menit,
  `MaxWrites` 100000 kunci berbeda, `MaxBytes` 64 MiB);
  `NewManagerWithOptions` menerima `ManagerOptions{Clock, Limits}` untuk jam
  pengukuran umur kustom (mis. `env.Sim`) dan batas eksplisit, sedangkan
  `Manager.Limits()` mengekspos konfigurasi aktif.
- Batas umur diukur sejak `Begin` dengan `env.Clock.Since` (default
  `env.RealClock`). Pemeriksaan dilakukan secara *lazy* pada setiap operasi
  transaksi (`Get`/`Set`/`Delete`/`Scan`/`Lock`/`Savepoint`/
  `RollbackToSavepoint`/`ReleaseSavepoint`), sebelum dan sesudah menunggu
  kunci, serta sebelum commit. Bila `age >= MaxAge`, transaksi di-abort
  (buffer/tulisan dibuang, kunci dilepas, pin GC dilepas, dan registry SSI
  dibersihkan) lalu operasi mengembalikan `ErrTxnExpired`; operasi berikutnya
  pada transaksi yang sama mengembalikan `ErrTxnClosed`. `Rollback` tetap
  berhasil setelah batas umur dan melepas pin/kunci.
- Batas ukuran mencakup buffer tulisan: `MaxWrites` membatasi jumlah kunci
  berbeda dan `MaxBytes` membatasi total `len(key)+len(value)` seluruh kunci
  di buffer (tombstone hanya menghitung panjang kunci). Mengubah kunci yang
  sudah ada menghitung ulang ukuran tanpa menambah jumlah kunci; `Delete`
  tetap menyimpan kunci di buffer sampai commit sehingga tetap memakai satu
  slot kunci. `Set`/`Delete` yang akan melampaui batas ditolak
  `ErrTxnTooLarge` tanpa mengubah buffer, kunci, atau state transaksi.
  Savepoint menyimpan dan memulihkan akumulasi byte/kunci bersama buffer
  tulisan sehingga rollback ke savepoint membebaskan kembali kuota.
- Pemeriksaan umur bersifat *lazy*: transaksi yang ditinggal tanpa operasi
  baru tidak di-abort oleh latar belakang, dan `Lock` dengan `WaitBlock` tetap
  mengikuti context pemanggil; batas umur baru berlaku saat operasi selesai
  menunggu atau operasi/commit berikutnya dipanggil. Pemetaan error SQL:
  transaksi kedaluwarsa pada `SELECT ... FOR UPDATE/SHARE` menghasilkan
  `IC2008` (transaksi tidak aktif).

### Batas transaksi SQL dan pengawas idle

RFC 0005 tahap 4 memasang batas tersebut ke transaksi SQL:

- `SessionTxnConfig{Limits, IdleTimeout, Clock}` menyimpan konfigurasi per
  sesi. Default SQL adalah `MaxAge=1h`, `IdleTimeout=5m`,
  `MaxWrites=100000`, dan `MaxBytes=64MiB`. CLI `start` menimpanya lewat
  `--max-txn-age`, `--idle-in-transaction-timeout`, `--txn-max-writes`, dan
  `--txn-max-bytes`; nilai nol menonaktifkan batas yang sesuai.
- `TxnStore.Apply` memeriksa jumlah kunci dan estimasi byte
  `len(key)+len(value)+40` sebelum mengubah write set. Estimasi ini
  menyamakan overhead batch engine. Batas byte efektif juga memakai
  `BatchCapProvider.MaxBatchBytes()` (kapasitas `MaxFlushBytes` worker
  engine) sehingga transaksi tidak menumpuk batch yang pasti ditolak engine.
  Pelanggaran menghasilkan `txn.ErrTxnTooLarge` → `IC2004` (`54000`) pada
  pernyataan yang melewati batas; write set tidak bermutasi.
- `max_txn_age` diperiksa lazy di awal dan akhir pernyataan SQL/COPY.
  `idle_in_transaction_timeout` hanya mengukur waktu tanpa aktivitas
  pernyataan; eksekusi pernyataan panjang dan penulisan respons protokol
  tidak dihitung sebagai idle.
- Pengawas aktif pada `internal/wire/pg` berjalan dengan `env.Go`, context
  cancel, dan `WaitGroup`. Pengawas memanggil
  `Session.ExpireTransactionIfTimedOut`; saat kedaluwarsa, transaksi
  di-rollback, snapshot/kunci dilepas, dan error fatal
  (`IC4003`/`25P03` untuk idle atau `IC2005`/`25006` untuk umur) disimpan
  sampai pesan klien berikutnya. `Session.mu` dan penanda `wireActive`
  menyelaraskan pengawas dengan eksekusi pernyataan.

## Lock manager dan penguncian baris SELECT

`internal/txn/lock.go` menyediakan `LockManager` yang dapat dipakai langsung
maupun melalui `Manager.LockManager()` dan `Txn.Lock`. Kunci diidentifikasi
oleh byte key (untuk SQL, kunci baris KV hasil `RowKeyFor`) dan dimiliki oleh
ID transaksi.

- Mode kunci: `LockShared` (kompatibel dengan `LockShared` lain) dan
  `LockExclusive` (memerlukan akses tunggal). Pemilik yang sama boleh meminta
  ulang kunci yang kompatibel; permintaan `LockExclusive` atas `LockShared`
  miliknya sendiri melakukan upgrade dan menunggu pemegang shared lain.
- Kebijakan tunggu: `WaitBlock` menunggu sampai kunci tersedia atau context
  selesai, `WaitNoWait` langsung gagal `ErrLockNotAvailable`, dan
  `WaitSkipLocked` langsung gagal `ErrLockSkipped` tanpa membatalkan transaksi.
- Antrean tunggu per kunci dibangunkan saat pemilik melepas kunci. Pelepasan
  terjadi otomatis ketika transaksi `Commit()` (termasuk commit tanpa tulisan),
  `Rollback()`, abort akibat konflik tulis, atau abort akibat deadlock. Context
  yang dibatalkan menghapus waiter dari antrean tanpa melepas kunci yang sudah
  dimiliki.
- Deadlock dideteksi sebelum menunggu dengan membangun graf tunggu dari
  pemegang kunci dan seluruh waiter aktif. Bila permintaan membentuk siklus yang
  melibatkan peminta, peminta diperlakukan sebagai korban: seluruh kuncinya
  dilepas, waiternya dibatalkan, transaksi di-abort, dan `Lock` mengembalikan
  `ErrDeadlock`. Graf ini juga menangkap deadlock tiga transaksi dan deadlock
  akibat upgrade shared ke exclusive.
- Validasi argumen: pemilik nol `ErrInvalidLockOwner`, key kosong
  `ErrEmptyKey`, mode/kebijakan asing `ErrInvalidLockMode`/`ErrInvalidWaitPolicy`,
  dan transaksi yang sudah selesai `ErrTxnClosed`.

### SELECT FOR UPDATE/SHARE di SQL

Parser menerima klausa `FOR UPDATE` atau `FOR SHARE` setelah `LIMIT`/`OFFSET`
dengan opsi `NOWAIT` atau `SKIP LOCKED` (tidak bersamaan); AST menyimpannya
sebagai `SelectStmt.Lock` (`LockClause`). Executor hanya mendukung penguncian
untuk satu tabel tanpa JOIN, `DISTINCT`, `GROUP BY`, `HAVING`, atau agregat,
dan memerlukan `Session` yang terikat transaksi lewat
`NewSessionWithTransaction`; tanpa transaksi atau untuk bentuk yang belum
didukung dikembalikan `IC3012`. `Session.Execute` memetakan `FOR UPDATE` ke
`LockExclusive` dan `FOR SHARE` ke `LockShared`; `SKIP LOCKED` melewati baris
yang terkunci sehingga `LIMIT`/`OFFSET` dihitung dari baris yang berhasil
dikunci, sedangkan `NOWAIT` gagal `IC2003`. Deadlock dipetakan ke `IC2002`,
transaksi tidak aktif (termasuk transaksi yang melewati batas umur) ke
`IC2008`, dan pembatalan context ke `IC3013`.
Penguncian dilakukan setelah filter, urutan, dan proyeksi sehingga hanya baris
kandidat hasil query yang dikunci. Eksekusi SQL masih memakai store data
terpisah dari `internal/txn.Txn`; penguncian melindungi baris antar-session
yang berbagi lock manager, tetapi belum mengubah isolasi baca/tulis SQL.

## Checker isolasi dan history acak

`internal/txn/isolation.go` menyediakan checker history transaksi untuk
menguji implementasi di atas `Manager` sekaligus menjadi oracle pengujian
isolasi (ADR-0041):

- `HistoryEvent` merekam `Begin`, `Read` (nilai/tidak ditemukan), `Write`
  (nilai atau tombstone), `Scan` (rentang dan baris), `Commit`, serta `Abort`
  dalam satu total order. `CheckHistory(events, level)` memvalidasi struktur
  history dan mengembalikan daftar `Anomaly` deterministik; history bersih
  menghasilkan daftar kosong.
- Pemeriksaan baca membandingkan setiap `Get`/`Scan` dengan snapshot yang
  seharusnya terlihat: commit sebelum `Begin` untuk `RepeatableRead` dan
  `Serializable`, atau commit terbaru sebelum setiap operasi baca untuk
  `ReadCommitted`; tulisan lokal transaksi (read-your-writes) di-overlay pada
  snapshot dan rentang `Scan`. `CheckHistory` mendeteksi dirty read (nilai
  tulisan transaksi lain yang belum commit/abort), non-repeatable read,
  phantom read, read skew, dan pelanggaran first-committer-wins
  (`AnomalyWriteConflict`) pada semua level.
- Untuk `Serializable`, checker membangun graf ketergantungan serialisasi
  (write-read, write-write, dan read-write termasuk rentang `Scan`) atas
  transaksi yang commit lalu melaporkan `AnomalySerializationCycle` bila ada
  siklus; write skew dan anomali read-only tetap diizinkan pada
  `RepeatableRead` karena merupakan perilaku sah snapshot isolation.
- Uji `TestTxn_randomHistorySesuaiLevelIsolasi` menjalankan history acak
  deterministik ber-seed (`env.Sim`, `env.Rand`) dengan beberapa transaksi
  aktif, campuran `Get`/`Scan`/`Set`/`Delete`, commit/rollback/konflik, dan GC
  berkala untuk `ReadCommitted`, `RepeatableRead`, serta `Serializable`, lalu
  memastikan `CheckHistory` tidak menemukan anomali. Uji unit terpisah
  membuktikan setiap jenis anomali dan history tidak valid memang terdeteksi
  sehingga checker tidak sekadar selalu lulus.

### Snapshot per pernyataan dan commit SQL

Setiap `SELECT`, DML, dan `COPY` membaca data dan skema dari satu titik commit
engine lewat `TxnStore` (`internal/sql/txnstore.go`). Tulisan pernyataan
dikumpulkan di memori dan terlihat oleh pembacaan berikutnya pada `TxnStore`
yang sama. Bila pernyataan berhasil, `committer` (`internal/sql/commit.go`)
menulisnya sebagai satu batch; bila gagal, tidak ada yang ditulis.

Sebelum menulis, `committer` membandingkan write set dengan tabel commit
terbaru. Kunci yang di-commit penulis lain setelah snapshot ditolak `IC2001`
(`40001`). Tabel itu hanya memuat commit yang masih relevan bagi penulis aktif
dan dibatasi 100.000 kunci. Bila penuh, riwayatnya dibuang dan penulis dengan
snapshot lebih tua ditolak `IC2001`. Lihat [ADR-0050](DECISIONS.md).

### Kunci tulis, penjaga, dan kunci tabel SQL

Tahap 2 RFC 0005 menghapus semaphore `Catalog.writeSem` (ADR-0047) dan
menggantinya dengan kunci di `txn.LockManager`. `Catalog` memegang satu
`LockManager`, `committer`, dan `rowIDAllocator` yang dipakai bersama seluruh
`Session`. Ruang kunci SQL memakai prefix `0x03`: tabel (`'t'`), baris
(`'r'`), penjaga unik/FK (`'g'`), dan katalog (`'c'`). Urutan kunci:
`LockManager` → `commitMu` → mutex katalog → engine.

- DML dan `COPY FROM` mengambil kunci tabel shared untuk target beserta tabel
  induk/anak foreign key sebelum snapshot. DDL mengambil kunci katalog
  exclusive lalu kunci tabel exclusive terurut, termasuk tabel yang dirujuk
  atau merujuk FK.
- `INSERT`/`COPY` mengambil penjaga exclusive untuk PK, `UNIQUE`, dan indeks
  unik serta penjaga shared tuple induk FK sebelum membaca baris. `UPDATE`
  mengambil kunci baris exclusive dan penjaga unik/FK untuk nilai lama dan
  baru; `DELETE` mengambil kunci baris dan penjaga unik exclusive sebelum
  memeriksa tabel anak. Penjaga berupa kunci kanonik `(tabel, kolom terurut,
  tuple)` di memori dan dilewati untuk tuple ber-`NULL`.
- Bila kunci yang didapat bertabrakan dengan commit lain setelah snapshot,
  `READ COMMITTED` mengulang pernyataan dengan snapshot baru sambil
  memegang kunci (maksimal 1024 percobaan), sedangkan `REPEATABLE READ`
  gagal `IC2001`; deadlock `LockManager` menjadi `IC2002`. Penjaga shared
  dicatat di tabel commit terbaru agar delete induk melihat insert anak,
  tetapi pencocokan oleh pemegang shared hanya membandingkan commit
  exclusive sehingga banyak insert anak ke induk yang sama tidak saling
  konflik.
- `rowIDAllocator` (`internal/sql/rowid.go`) memesan blok 256 rowid durabel
  di luar transaksi lewat `RowIDKey`; rollback atau restart meninggalkan
  celah, tetapi ID tidak dipakai ulang.
- `SELECT ... FOR UPDATE/SHARE` mengambil kunci tabel shared lewat
  `LockManager` transaksi pada `Session`. Tahap 3 menyatukan ruang kunci ini
  dengan `Catalog.locks` dan DML lintas transaksi eksplisit (ADR-0052).

Kunci hanya berlaku untuk satu `Catalog` per store; pemanggil langsung
`KVMap` atau `Store.Apply` tidak terlindungi. DDL masih dijalankan di luar
transaksi eksplisit. Lihat [ADR-0051](DECISIONS.md) dan
[RFC 0005](rfcs/0005-sql-transactions.md).

### Transaksi SQL eksplisit dan implisit (tahap 3)

`Session` kini memiliki transaksi SQL sendiri (`sessionTxn`) di atas
`Catalog.locks`, `committer`, dan `TxnStore` yang sama dengan pernyataan
autocommit. `BEGIN`/`START TRANSACTION`, `COMMIT`/`END`, dan
`ROLLBACK`/`ABORT` mengubah status `I`/`T`/`E`; `SET TRANSACTION` mengatur
mode sebelum pernyataan pertama dan `SHOW transaction_isolation` melaporkan
mode aktif.

- `READ COMMITTED` mengambil snapshot baru per pernyataan sambil mempertahankan
  write set dan kunci; `REPEATABLE READ` dan `SERIALIZABLE` menahan satu
  snapshot sampai transaksi selesai. `READ UNCOMMITTED` dipetakan ke
  `READ COMMITTED`; `SERIALIZABLE` memakai SSI SQL tahap 6. `READ ONLY`
  menolak DML dan `COPY FROM` dengan `IC2006` serta menandai status `E`.
- DML, `COPY FROM`, dan `SELECT ... FOR UPDATE/SHARE` dalam transaksi memakai
  `writeLocks` milik transaksi dan memegang kunci sampai commit/rollback.
  Kunci baris, penjaga unik/FK, dan kunci tabel tetap memakai
  `Catalog.locks`; transaksi yang gagal dibersihkan sehingga kunci dan
  snapshot tidak bocor.
- Status `E` hanya menerima `ROLLBACK`, `ROLLBACK TO`, dan `COMMIT`;
  `COMMIT` pada status `E` melakukan rollback dengan tag `ROLLBACK`, perintah
  lain ditolak `IC2011` (`25P02`). `BEGIN` di dalam transaksi memberi
  peringatan `25001`; `COMMIT`/`ROLLBACK` di luar transaksi memberi peringatan
  `25P01` lewat `NoticeResponse` tanpa mengubah status.
- Simple Query multi-pernyataan dan rangkaian Extended Query sampai `Sync`
  menjadi satu transaksi implisit. Error di dalamnya me-rollback seluruh
  pernyataan dan mengembalikan status `I`; transaksi eksplisit yang gagal tetap
  `E`. `Sync` meng-commit transaksi implisit, menutup portal, sedangkan
  prepared statement tetap ada. `SET` di dalam transaksi dipulihkan oleh
  rollback dan lapisan wire mengirim ulang `ParameterStatus` yang berubah.
- DDL `CREATE`/`DROP TABLE` dan `CREATE`/`DROP INDEX` di dalam transaksi
  eksplisit maupun implisit kini ditulis ke write set transaksi bersama DML
  dan pemeliharaan indeks, lalu di-commit/rollback atomik. State katalog
  staged bersifat privat sampai commit; savepoint juga memulihkan state DDL.
- `Terminate`, EOF, pembatalan context, dan shutdown server memanggil
  `RollbackActive` untuk membuang write set, kunci, dan snapshot transaksi
  aktif. Lihat [ADR-0052](DECISIONS.md).

### SSI SQL untuk `SERIALIZABLE` (tahap 6)

`SERIALIZABLE` SQL memakai implementasi SSI native di `internal/sql/ssi.go`
dan `committer`, bukan `txn.Manager` in-memory:

- `TxnStore` mencatat read set melalui `Get`, `ScanPrefix`, dan `ScanRange`.
  Kunci yang dibaca termasuk pembacaan tidak ditemukan; rentang scan dicatat
  sebagai predikat. Pembacaan dari write set lokal tidak dicatat.
- Graf dependensi rw/wr/ww, deteksi siklus, dan pruning diport dari
  `internal/txn/ssi.go` dengan commit `seq` engine.
- Pemeriksaan siklus berjalan sebelum batch durable. Transaksi read-only
  juga divalidasi saat `COMMIT`; anomali read-only dapat menghasilkan
  `IC2001`/`40001`.
- Semua transaksi SQL yang commit menyimpan record write-only sehingga
  pembaca Serializable dapat mendeteksi penulis RC/RR yang mengubah predikat
  yang dibaca.
- Savepoint menyimpan dan memulihkan read set. Kunci baris yang sama tetap
  ditangani lock manager; SSI menambah deteksi anomali predikat/write skew.

### Batasan saat ini

Timestamp HLC belum diencode ke kunci/versi on-disk dan belum dipersistenkan
lintas restart; `Store` MVCC dan transaksi saat ini in-memory, belum terhubung
ke engine LSM/SQL, dan GC versi berjalan di memori sebagai compaction filter
`Store` (belum memakai `GC_WATERMARK` manifest). Savepoint internal dan
savepoint SQL sudah tersedia, sedangkan record SSI masih disimpan di memori
proses dan belum dipersistenkan. Batas umur/ukuran transaksi SQL sudah
diterapkan pada write set `TxnStore` dengan pemeriksaan lazy dan pengawas
idle/umur aktif di lapisan wire; batas total write set lintas koneksi dan
spill ke disk belum tersedia. `SELECT FOR UPDATE` belum mendukung JOIN,
subquery, `OF tabel`, atau multi-tabel, dan lock manager belum
dipersistenkan. Transaksi SQL eksplisit dan implisit
(`BEGIN`/`COMMIT`/`ROLLBACK`, savepoint, status `ReadyForQuery` dinamis)
sudah tersedia pada tahap 3–6, termasuk savepoint, DDL transaksional, dan
SSI `SERIALIZABLE`; `internal/txn`/`mvcc.Store` belum menjadi penyimpanan
transaksi SQL on-disk.
Lihat [ADR-0033](DECISIONS.md),
[ADR-0034](DECISIONS.md), [ADR-0035](DECISIONS.md), [ADR-0036](DECISIONS.md),
[ADR-0037](DECISIONS.md), [ADR-0038](DECISIONS.md), [ADR-0039](DECISIONS.md),
[ADR-0040](DECISIONS.md), [ADR-0041](DECISIONS.md),
[ADR-0042](DECISIONS.md), [ADR-0050](DECISIONS.md),
[ADR-0051](DECISIONS.md), [ADR-0052](DECISIONS.md),
[ADR-0053](DECISIONS.md), [ADR-0054](DECISIONS.md), dan
[ADR-0055](DECISIONS.md).
