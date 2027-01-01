# Catatan Keputusan Arsitektur (ADR)

Format: Konteks, Keputusan, Konsekuensi. Status: Diusulkan / Diterima / Digantikan.

## ADR-0001: Bahasa Go, tanpa cgo

**Diterima.** Satu binary statis, cross-compile mudah, goroutine murah. Konsekuensi: GC perlu dikelola (arena/slab), tidak boleh memakai liboqs/RocksDB.

## ADR-0002: Engine LSM buatan sendiri sebagai default

**Diterima.** Target "origin" dan write-heavy hemat RAM. Konsekuensi: risiko bug durabilitas lebih tinggi, ditutup dengan fault injection dan crash test. Antarmuka `Engine` memungkinkan B+Tree menyusul.

## ADR-0003: Dua protokol wire (PG dan MySQL)

**Diterima.** Adopsi tanpa adaptasi. Konsekuensi: dua dekoder, pemetaan error, dan dialek SQL.

## ADR-0004: MVCC dengan snapshot isolation, SSI untuk SERIALIZABLE

**Diterima.** GC di compaction, tanpa VACUUM.

## ADR-0005: Post-quantum hybrid dan crypto agility

**Diterima.** ML-KEM (FIPS 203), ML-DSA (FIPS 204), SLH-DSA (FIPS 205), simetris 256-bit. Hybrid dengan algoritma klasik pada masa transisi. Konsekuensi: ukuran handshake dan tanda tangan lebih besar.

## ADR-0006: Sertifikat server klasik secara default

**Diterima.** Ekosistem klien belum luas mendukung sertifikat PQC. Key exchange sudah PQC (ancaman *harvest now, decrypt later*). Sertifikat PQC dipakai internal cluster lebih dulu.

## ADR-0007: Default aman

**Diterima.** Listen loopback, TLS wajib untuk remote, password acak saat first-run.

## ADR-0008: Dependency allowlist

**Diterima.** `circl`, `klauspost/compress`, klien metrics. Lainnya butuh ADR baru.

## ADR-0009: Raft implementasi sendiri

**Diusulkan.** Konsisten dengan tujuan origin. Alternatif: pustaka Raft matang. Putuskan di awal Fase 9 setelah menilai beban uji.

## ADR-0010: Lisensi

**Diusulkan.** Apache-2.0 (terbuka penuh) atau BSL (melindungi dari penyedia cloud). Putuskan sebelum rilis publik pertama.

## ADR-0011: Format dan versi on-disk

**Diterima.** Semua file berheader magic + versi + checksum. Perubahan format membutuhkan jalur migrasi dan test kompatibilitas mundur.

## ADR-0012: Repositori, alur git, dan gerbang CI

**Diterima.** Repo <https://github.com/Olyssara/IcoriaDB>, `main` terlindungi, PR + review + CI wajib, commit bertanda tangan dengan DCO, squash merge. Rincian di [GIT_WORKFLOW.md](GIT_WORKFLOW.md).

## ADR-0013: Ekstensi memakai WASM, bukan plugin native

**Diusulkan.** Menjaga satu binary statis tanpa cgo dan memberi sandbox. Butuh ADR dependency untuk runtime WASM pure-Go. Lihat [EXTENSIONS.md](EXTENSIONS.md).

## ADR-0014: Format on-disk berheader seragam dan AEAD terikat posisi

**Diterima.** Header 64 byte, AAD mencakup file_id dan offset untuk mencegah penukaran blok. Lihat [ON_DISK_FORMAT.md](ON_DISK_FORMAT.md).

## ADR-0015: API publik engine di paket `kv/`

**Diusulkan.** `internal/` tidak dapat diimpor, sehingga API library embedded disediakan di paket publik terpisah dengan jaminan semver setelah 1.0. Lihat [EMBEDDED_API.md](EMBEDDED_API.md).

## ADR-0016: Enkripsi at-rest wajib secara default

**Diterima.** Semua data pengguna terenkripsi sejak start pertama (AES-256-GCM, kunci dibungkus dan diescrow dengan ML-KEM). Master Key disimpan di luar data dir. Mode tanpa enkripsi hanya lewat flag insecure dan ditolak pada profil `high`. Konsekuensi: butuh manajemen kunci sejak awal. Lihat [ENCRYPTION.md](ENCRYPTION.md).

## ADR-0017: Deterministic simulation testing dan abstraksi `env`

**Diterima.** Semua waktu, acak, jaringan, disk, dan goroutine di jalur inti lewat `internal/env`/`internal/vfs` agar seluruh sistem dapat disimulasikan secara deterministik. Konsekuensi: disiplin kode ketat sejak awal, biaya refaktor kecil dibanding nilai uji. Lihat [SIMULATION_TESTING.md](SIMULATION_TESTING.md).

## ADR-0018: Spesifikasi formal TLA+ untuk protokol kritis

**Diterima.** WAL/commit, compaction/version set, rotasi kunci, MVCC, DDL online, Raft, backup, replikasi dimodelkan dan diperiksa TLC. Lihat [FORMAL_SPECS.md](FORMAL_SPECS.md).

## ADR-0019: Hirarki kunci (lock ranking) dan aturan goroutine

**Diterima.** Kunci diambil dengan urutan rank naik, diverifikasi di build uji. Lihat [CONCURRENCY_MODEL.md](CONCURRENCY_MODEL.md).

## ADR-0020: Telemetri opt-in dan tanpa phone-home

**Diterima.** Mati default, payload dapat diperiksa (`telemetry show`), tanpa data pengguna. Lihat [PRIVACY.md](PRIVACY.md).

## ADR-0021: Tanda tangan rilis hybrid dan build reproducible

**Diterima.** Ed25519 + ML-DSA-65, root SLH-DSA, dua pembangun independen, SBOM + SLSA. Lihat [SUPPLY_CHAIN.md](SUPPLY_CHAIN.md).

## ADR-0022: Enkripsi blok SST v2

**Diterima.** SST terenkripsi memakai AES-256-GCM dengan DEK acak per file, dibungkus Keyring; nonce adalah `nonce_prefix‖block_offset`. AAD mengikat header 64 B, `file_id`, offset, dan byte compression. Byte compression tetap jelas untuk framing dan CRC, tetapi ikut terautentikasi sebagai AAD. Writer menaikkan versi SST ke v2; reader tetap menerima SST plaintext v1 tanpa migrasi otomatis. Batas offset nonce 32-bit membatasi SST terenkripsi di bawah 4 GiB. Keputusan ini hanya mengimplementasikan lapisan SST; bukan klaim bahwa WAL/manifest/blob telah terenkripsi atau enkripsi sudah wajib/default. Lihat [ON_DISK_FORMAT.md](ON_DISK_FORMAT.md) dan [ENCRYPTION.md](ENCRYPTION.md).

## ADR-0023: Kompresi blok LZ4 memakai `pierrec/lz4/v4`

**Diterima.** Menambahkan `github.com/pierrec/lz4/v4` ke allowlist dependency untuk kompresi blok SST (`compression=1`) agar opsi `CompressionByLevel` dapat memakai LZ4 selain zstd. Library murni Go, tanpa cgo, dan compatible dengan target binary statis. Payload blok LZ4 diawali varint/uint32 little-endian ukuran asli untuk alokasi tepat dan penegakan batas dekompresi 64 MiB; blok yang tidak mengecil tetap disimpan `compression=0`. Kompresi tetap dilakukan sebelum enkripsi dan nilai compression ikut AAD AEAD. Lihat [ON_DISK_FORMAT.md](ON_DISK_FORMAT.md) dan [ENCRYPTION.md](ENCRYPTION.md).

## ADR-0024: Value separation ke blob log opt-in

**Diterima.** Nilai dengan panjang >= `BlobThresholdBytes` ditulis ke file `blob/NNNNNN.blob` dengan record CRC32C dan pointer `kindBlobPtr` di SST; ambang default 0 (inline) sampai benchmark selesai. Setiap SST output memiliki satu blob sendiri agar kepemilikan file untuk GC jelas; compaction menulis ulang nilai hidup ke blob baru dan menghapus metadata blob lama dalam edit manifest atomik. GC berjalan otomatis saat tanpa snapshot atau lewat `GCBlobs`, menulis ulang record hidup bila `live_bytes/size < 50%`, dan menahan file lama sampai pin versi/snapshot dilepas. Blob memakai enkripsi opsional yang sama dengan SST (suite 1) bila Keyring aktif. Lihat [RFC 0004](rfcs/0004-blob-log-value-separation.md) dan [ON_DISK_FORMAT.md](ON_DISK_FORMAT.md).

## ADR-0025: Enkripsi at-rest penuh dan wajib default

**Diterima.** Seluruh jalur data inti (SST, WAL, manifest, blob, spill) memakai AES-256-GCM dengan DEK per file/segmen yang dibungkus Keyring (spill memakai DEK efemeral sesi di RAM). Header umum 64 byte + `wrapped_dek` + padding nol sampai 4096 dipakai WAL/manifest/blob/spill; WAL dan manifest menaikkan `format_ver` ke 2 dan reader tetap menerima file plaintext lama lewat jalur migrasi eksplisit. `kv.Open`/`engine.Open` mewajibkan `Keyring` secara default; `InsecureNoEncryption` hanya eksplisit dan ditolak pada profil `high`/non-loopback. Migrasi plaintext memakai `Engine.EncryptAtRest`/`icoriadb encrypt`, dan master key dikelola sebagai file 32 byte mode `0400` di luar data dir. Lihat [ON_DISK_FORMAT.md](ON_DISK_FORMAT.md), [ENCRYPTION.md](ENCRYPTION.md), dan [RFC 0003](rfcs/0003-full-at-rest-encryption.md).

## ADR-0026: Katalog SQL sebagai satu record berversi di KV

**Diterima.** State katalog SQL disimpan sebagai satu record berversi + CRC32C di key sistem `\x00icoria/sql/catalog` melalui antarmuka `Store` yang diadaptasi ke `kv.Batch`/`ApplyContext`; setiap `Catalog.ApplyDDL` memvalidasi CREATE/DROP TABLE pada salinan state lalu menulis tepat satu batch atomik sehingga DDL multi-pernyataan all-or-nothing dan durabel lewat WAL yang sama. Format record memakai magic `ICSQLCAT`, `format_ver`, versi katalog, ID tabel/indeks monoton, dan CRC32C; decoder menolak format lebih baru (`IC1006`), checksum/struktur rusak (`IC1002`/`IC1003`), serta invarian semantik yang dilanggar. Keputusan ini menghindari konsistensi multi-key untuk katalog awal; katalog besar dapat dipecah per objek di kemudian hari dengan migrasi format. Lihat [ON_DISK_FORMAT.md](ON_DISK_FORMAT.md).

## ADR-0027: Tata letak kunci dan payload SQL di KV

**Diterima.** Data pengguna SQL memakai prefix `0x01` (baris) dan `0x02` (indeks) agar terpisah dari kunci sistem `0x00`. Baris ber-PK di-cluster berdasarkan tuple PK ter-encode memcomparable; tabel tanpa PK memakai hidden rowid monoton yang disimpan di `0x00 icoria/sql/rowid/<table_id>` dan dialokasikan dalam batch sendiri sebelum insert (celah boleh, tidak ada pemakaian ulang). Payload baris memakai format berversi + bitmap NULL dan tuple kunci memakai encoding order-preserving (NULL paling kecil) sehingga scan rentang dan indeks sekunder dapat dibangun langsung di atas urutan KV. Alternatif menyimpan semua baris dengan rowid dan menjadikan PK sebagai indeks ditolak untuk fondasi awal karena lookup PK dan FK menjadi dua langkah serta menambah entri indeks wajib; bila kebutuhan MVCC/UPDATE PK berubah, format dapat dinaikkan versinya dengan migrasi. Lihat [ON_DISK_FORMAT.md](ON_DISK_FORMAT.md) §16.

## ADR-0028: Eksekutor query SQL prototipe Fase 3

**Diterima.** Executor SELECT di `internal/sql` membentuk hasil FROM dengan memindai seluruh baris tabel per prefix KV melalui snapshot iterator (`KVStore.ScanPrefix`), lalu menjalankan pipeline WHERE → GROUP BY/agregasi → HAVING → proyeksi → ORDER BY → DISTINCT → LIMIT/OFFSET di memori. Baris di-decode dengan skema katalog dan kunci divalidasi terhadap locator PK/rowid agar data bergeser terdeteksi. Join ekuivalensi (`ON a=b` atau `USING`) memakai hash join dengan kunci kanonik yang menyelaraskan INT/NUMERIC; kondisi residual dan join non-ekuivalensi dievaluasi atas kandidat, dan join tanpa kunci memakai nested loop. Prototipe ini sengaja materialisasi hasil scan ke memori agar semantik SQL (outer join, agregasi, urutan NULL) mudah diuji sebelum planner/streaming executor dan MVCC; batas memori/streaming dan pushdown predikat akan ditambahkan saat planner dan transaksi Fase 4.

## ADR-0029: DML atomik per pernyataan dan penegakan constraint final-state

**Diterima.** `INSERT`/`UPDATE`/`DELETE` di `internal/sql/dml.go` mengevaluasi nilai terhadap baris lama (untuk `WHERE`/`SET`) lalu menegakkan seluruh constraint terhadap **final state** tabel target dan tabel yang mereferensikannya sebelum menulis apa pun. Nilai di-cast ke tipe kolom, `DEFAULT`/`CHECK` katalog di-parse ulang (error katalog `IC1003`), dan pelanggaran dilaporkan sebagai `IC3005` (PK/UNIQUE, termasuk indeks unik), `IC3006` (FK lokal/referensi/self-reference, semantik RESTRICT tanpa cascade), `IC3007` (NOT NULL), atau `IC3008` (CHECK). `RETURNING` divalidasi kolomnya secara statis dan dievaluasi sebelum penulisan sehingga ekspresi yang gagal tidak meninggalkan perubahan; `Result.RowsAffected` melaporkan jumlah baris tertulis. Semua kunci baris dan entri indeks sekunder dikumpulkan dalam `mutationBatch` dan ditulis dalam satu `Store.Apply`; delete yang kuncinya juga di-put dibuang agar update in-place dan swap PK/indeks benar, dan operasi tanpa perubahan tidak menyentuh WAL. Alokasi hidden rowid dilakukan setelah validasi sehingga kegagalan constraint tidak menghabiskan ID; kegagalan `Apply` boleh meninggalkan celah rowid tetapi tidak menulis sebagian. Entri indeks sekunder memakai payload satu byte versi `0x01` karena engine KV memperlakukan nilai kosong sebagai tombstone. Konsekuensi: implementasi prototipe memuat seluruh baris tabel terkait ke memori dan memindai ulang untuk validasi FK/UNIQUE; deferrable constraint, cascade, MVCC/rollback lintas pernyataan, dan pemanfaatan indeks untuk lookup menyusul di Fase 4/planner. Lihat [ON_DISK_FORMAT.md](ON_DISK_FORMAT.md) §16.

## ADR-0030: Indeks sekunder transaksional dan planner aturan awal

**Diterima.** DDL `CREATE [UNIQUE] INDEX [IF NOT EXISTS] nama ON tabel (kolom...)` dan `DROP INDEX [IF EXISTS] nama [ON tabel]` ditambahkan ke parser, AST, dan katalog. Nama indeks unik per schema (satu bagian mengikuti schema tabel) dan memakai `next_index_id` monoton; decoder katalog menolak ID/nama duplikat atau kolom tidak valid (`IC1003`). `Catalog.ApplyDDL` membackfill entri indeks untuk baris lama saat CREATE (memvalidasi duplikat non-NULL untuk UNIQUE dengan `IC3005`) dan menghapus seluruh entri saat DROP INDEX atau DROP TABLE; record katalog, entri baru, dan tombstone dikirim dalam satu `Store.Apply` atomik sehingga kegagalan validasi/store tidak meninggalkan perubahan sebagian. Entri indeks tetap berpayload satu byte versi `0x01` dan DML yang sudah ada memelihara seluruh indeks katalog.

Planner awal di `internal/sql/planner.go` berbasis aturan tanpa statistik: untuk FROM satu tabel dasar tanpa join, konjungsi WHERE sargable (`kolom op konstanta` dengan `=`/`<`/`<=`/`>`/`>=`, `BETWEEN`, dan `IN` yang diperlakukan sebagai kesamaan tunggal atau envelope min..max) dianalisis terhadap setiap indeks. Indeks dipilih berdasarkan jumlah kolom awalan dengan kesamaan, lalu adanya batas rentang pada kolom berikutnya, lalu ID terkecil; persamaan yang bertentangan menghasilkan rencana kosong. Batas rentang memakai encoding tuple memcomparable dan `KVStore.ScanRange` (`[lower, upper)`), dengan entri NULL dilewati untuk predikat perbandingan non-NULL. Scan indeks memvalidasi payload/kunci/locator dan kecocokan dengan baris (error korupsi `IC1003`), lalu mengembalikan baris dalam urutan clustered tabel. `WHERE` penuh tetap dievaluasi ulang sehingga semantik tiga-nilai, predikat residual, OR, LIKE, cast, dan error evaluasi tidak berubah. Bila tidak ada indeks yang cocok, store tidak mendukung range scan, atau query memakai join, executor fallback ke scan penuh. Konsekuensi: belum ada statistik/biaya, indeks covering, pemanfaatan urutan indeks untuk ORDER BY, pemisahan disjoint untuk IN, indeks parsial/ekspresi, maupun pemakaian indeks oleh DML; rencana dengan beberapa pernyataan tetap materialisasi di memori dan transaksi/MVCC menyusul Fase 4. Lihat [ON_DISK_FORMAT.md](ON_DISK_FORMAT.md) §15–§16 dan [QUERY_PLANNER.md](QUERY_PLANNER.md).

## ADR-0031: Prepared statement di atas AST dan evaluator yang ada

**Diterima.** Prepared statement Fase 3 disediakan dalam dua bentuk: API Go `Session.Prepare(src, dialect)` yang mengembalikan `*PreparedStatement` immutable (`SQL`, `Dialect`, `ParameterCount`, `ParameterTypes`, `Execute(ctx, params...)`), dan pernyataan SQL `PREPARE nama [(tipe, ...)] AS pernyataan`, `EXECUTE nama [(argumen, ...)]`, serta `DEALLOCATE [PREPARE] nama|ALL` yang disimpan per `Session` di balik mutex. Hanya `SELECT`/`INSERT`/`UPDATE`/`DELETE` yang dapat dipersiapkan. Placeholder `?` dialek MySQL dinomori ulang menjadi `$1..$n` sesuai urutan tekstual AST saat prepare sehingga evaluator tetap memakai resolusi `$n`; pencampuran `$n` dan `?` ditolak `IC3001`. Jumlah parameter wajib sama dengan nomor terbesar yang dirujuk (`IC3010`), tipe deklarasi opsional dikonversi lewat `CastValue` (`IC3010`/`IC3011`), dan parameter disalin sebelum evaluasi. Parameter terikat diteruskan ke seluruh klausa `SELECT` dan DML termasuk `RETURNING`, tetapi ekspresi katalog `DEFAULT`/`CHECK` selalu dievaluasi tanpa parameter pernyataan. Planner aturan boleh memakai parameter terikat sebagai konstanta sargable; parameter yang tidak tersedia atau gagal dievaluasi dilewati sehingga fallback scan penuh mempertahankan error aslinya. Nama ganda SQL-level ditolak `IC3004`, nama tidak ada `IC3002`, dan prepared statement API-level tidak terpengaruh `DEALLOCATE`. Keputusan ini sengaja tidak mengubah format KV; rencana modern memakai ulang AST/evaluator yang ada tanpa cache rencana atau statistik, dan integrasi Extended Query wire protocol menyusul di Fase 5. Lihat [PREPARED_STATEMENTS.md](PREPARED_STATEMENTS.md).

## ADR-0032: Sqllogictest dasar sebagai harness test internal

**Diterima.** Kompatibilitas SQL Fase 3 diuji dengan runner sqllogictest ringan di dalam paket `internal/sql` (`sqllogictest_test.go`) yang memakai fixture `.slt` di `internal/sql/testdata/sqllogictest/{postgres,mysql}` dan mengeksekusi setiap record lewat `Session.ExecuteSQL` di atas katalog + store KV memori. Runner sengaja ditempatkan sebagai test harness (bukan kode produksi/CLI) dan mendukung subset: baris kosong sebagai pemisah record, komentar `#`, `statement ok`, `statement error [substring]`, `query <tipe> [nosort|rowsort|valuesort] [label]` dengan hasil satu nilai per baris setelah `----`, serta ekstensi `query error [substring]`. Normalisasi hasil memakai tipe kolom sqllogictest (`I`: INT/BOOL 1/0, `R`: NUMERIC, `T`: TEXT/UUID/TIMESTAMP, `NULL` tetap `NULL`), `rowsort` mengurutkan baris berdasarkan teks gabungan spasi, dan `valuesort` mengurutkan nilai datar. Direktif lanjutan (`onlyif`/`skipif`/`halt`/`hash-threshold`) ditolak sebagai error parsing agar tidak memberi rasa aman palsu. Setiap kegagalan menyertakan nomor baris, SQL, dan nilai aktual/harapan. Keputusan ini tidak mengubah format on-disk, tidak menambah dependency, dan tidak membuat target fuzz baru; integrasi driver/CLI sqllogictest menyusul di Fase 5/6. Lihat [SQLLOGICTEST.md](SQLLOGICTEST.md) dan [TESTING_QUALITY.md](TESTING_QUALITY.md).
## ADR-0033: Timestamp HLC 48/16 bit di `internal/mvcc`

**Diterima.** Timestamp hibrida disimpan sebagai `uint64` dengan 48 bit milidetik Unix diikuti 16 bit counter logis sehingga urutan numerik sama dengan urutan HLC. `Clock` memakai `env.Clock` agar deterministik di simulasi, menyediakan `Now()` untuk event lokal dan `Receive(remote)` mengikuti algoritma HLC standar, serta aman dipakai bersamaan lewat mutex. `NewClock` memakai batas maju jam remote default 5 detik; remote yang terlalu maju ditolak `ErrRemoteTooFarAhead` tanpa mengubah state, dan batas dapat dinonaktifkan lewat `NewClockWithMaxOffset(..., 0)`. Overflow counter logis menaikkan komponen fisik 1 ms; overflow total mengembalikan `ErrClockOverflow` tanpa mutasi. Timestamp belum diencode ke kunci/versi on-disk maupun dipersistenkan; MVCC, snapshot, dan isolasi berikutnya akan membangun di atas primitif ini. Lihat [TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md).

## ADR-0034: Store versi MVCC in-memory dan snapshot berbasis timestamp

**Diterima.** Lapisan versi MVCC pertama di `internal/mvcc/store.go` adalah `Store` in-memory yang thread-safe dan belum mengubah format on-disk. Setiap commit memakai satu `Timestamp` HLC global yang wajib naik ketat; seluruh mutasi batch diterapkan atomik setelah validasi (`ErrEmptyKey`, `ErrTimestampOrder`) sehingga kegagalan tidak mengubah state, dan kunci duplikat dalam satu batch diselesaikan dengan mutasi terakhir menang. Setiap kunci menyimpan riwayat `Version{Timestamp, Value, Deleted}` beserta tombstone; nilai disalin defensif saat masuk dan keluar store. Snapshot adalah tampilan pada satu timestamp (commit terakhir atau historis lewat `SnapshotAt`, timestamp masa depan ditolak `ErrSnapshotFuture`); `Get` memilih versi terbaru `<= ts` dan menampilkan tombstone sebagai `ErrNotFound`, sedangkan `Scan` membaca rentang setengah-terbuka terurut kunci. Karena riwayat belum dimusnahkan, snapshot lama tetap konsisten tanpa pin eksplisit. Keputusan ini tidak memakai ulang trailer sequence engine LSM dan tidak menambah encoding/decoder baru; persistensi timestamp, integrasi engine/SQL, pin/watermark GC, deteksi write-write, dan aturan isolasi transaksi menjadi item Fase 4 berikutnya. Lihat [TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md).

## ADR-0035: Snapshot isolation dengan first-committer-wins di `internal/txn`

**Diterima.** Transaksi snapshot isolation dibangun di `internal/txn` (`Manager`, `Txn`) di atas `mvcc.Store` dan `mvcc.Clock`. `Begin()` mengambil snapshot pada commit terakhir; baca melihat snapshot ditambah tulisan sendiri (read-your-writes) dan `Scan` menggabungkan tulisan lokal pada rentang setengah-terbuka. `Set`/`Delete` hanya menyangga mutasi, `Rollback` membuangnya, dan transaksi yang sudah selesai menolak operasi dengan `ErrTxnClosed`. Semua commit diserialisasi oleh mutex manager; sebelum menulis, setiap kunci yang ditulis diperiksa terhadap versi terbaru store, dan versi dengan timestamp melebihi snapshot menyebabkan `ErrWriteConflict` tanpa menulis sebagian (first-committer-wins). Transaksi tanpa tulisan tidak mengalokasikan timestamp. Keputusan ini sengaja belum melacak read set sehingga write skew masih diizinkan; pemetaan level isolasi, lock manager, SSI, savepoint, dan persistensi/GC menyusul pada item Fase 4 berikutnya. Tidak ada perubahan format on-disk maupun decoder baru. Uji mencakup snapshot/read-your-writes, konflik tulis termasuk tombstone, transaksi tanpa tulis, rollback/salinan defensif, write skew, dan konkurensi increment `-race`. Lihat [TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md).

## ADR-0036: Pemetaan level isolasi READ COMMITTED/REPEATABLE READ di `internal/txn`

**Diterima.** `IsolationLevel` dan `ParseIsolationLevel` memetakan nama SQL/protokol case-insensitive ke perilaku transaksi: `READ COMMITTED` dan alias `READ UNCOMMITTED` menjadi `ReadCommitted` (snapshot baru pada setiap `Get`/`Scan`, read-your-writes tetap menimpa snapshot, konflik tulis tetap diperiksa terhadap snapshot awal transaksi agar lost update tidak lolos), `REPEATABLE READ` dan alias `SNAPSHOT ISOLATION` menjadi `RepeatableRead` (satu snapshot seluruh transaksi, snapshot isolation/first-committer-wins), dan `SERIALIZABLE` dikenali tetapi ditolak `ErrUnsupportedIsolation` sampai SSI tersedia. `Manager.BeginWithIsolation` memvalidasi level (`ErrInvalidIsolation` untuk nilai tak dikenal), `Txn.IsolationLevel()` mengekspos level aktif, dan `Manager.Begin()` tetap memakai `RepeatableRead` agar perilaku sebelumnya tidak berubah. Pemetaan error ke SQLSTATE (`ErrWriteConflict` → `40001`) dan pernyataan `SET TRANSACTION` menjadi tanggung jawab lapisan wire/SQL berikutnya; tidak ada perubahan format on-disk maupun decoder. Uji mencakup parsing/validasi level, snapshot per operasi READ COMMITTED, stabilitas snapshot REPEATABLE READ, dan konflik tulis READ COMMITTED. Lihat [TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md).


## ADR-0037: Lock manager dan klausa penguncian SELECT di `internal/txn`/`internal/sql`

**Diterima.** `LockManager` di `internal/txn/lock.go` mengelola kunci shared/exclusive per key milik transaksi dengan antrean waiter, kebijakan `WaitBlock`/`WaitNoWait`/`WaitSkipLocked`, dan deteksi deadlock lewat graf tunggu sebelum menunggu; peminta yang membentuk siklus menjadi korban, seluruh kuncinya dilepas, transaksinya di-abort, dan error `ErrDeadlock` dikembalikan. `Manager` membuat lock manager otomatis dan memberi ID transaksi monoton; `Txn.Lock` memetakan request ke kepemilikan transaksi, dan seluruh kunci dilepas otomatis pada commit, rollback, abort konflik tulis, atau abort deadlock. `Txn` bukan API goroutine-safe sehingga pemanggilan `Lock` diasumsikan terserialisasi per transaksi.

Parser SQL menambahkan `LockClause` pada `SelectStmt` untuk `FOR UPDATE`/`FOR SHARE` dengan `NOWAIT` atau `SKIP LOCKED` setelah `LIMIT`/`OFFSET`; keyword `FOR`, `SHARE`, `SKIP`, `LOCKED`, dan `NOWAIT` dikenali, invarian AST dan seed fuzz diperluas. Executor mengikat `Session` ke `*txn.Txn` lewat `NewSessionWithTransaction` (Session biasa tetap kompatibel dan menolak klausa lock dengan `IC3012`), memvalidasi bentuk query (hanya satu tabel tanpa JOIN/DISTINCT/GROUP BY/agregat), memetakan `FOR UPDATE`→exclusive dan `FOR SHARE`→shared, serta memetakan error ke `IC2002` (deadlock), `IC2003` (NOWAIT), `IC2008` (transaksi tidak aktif), dan `IC3013` (query dibatalkan). `SKIP LOCKED` melewati baris yang gagal dikunci sebelum menghitung `LIMIT`/`OFFSET`; `LIMIT 0` tidak mengunci baris. Eksekusi SQL masih memakai store data terpisah dari transaksi MVCC sehingga lock melindungi baris antar-session tetapi bukan integrasi MVCC SQL penuh. Keputusan ini tidak mengubah format on-disk maupun decoder dan tidak menambah dependency. Lihat [TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md).

## ADR-0038: SSI untuk `SERIALIZABLE` di `internal/txn`

**Diterima.** `Serializable` kini dapat dimulai lewat `Manager.BeginWithIsolation` dan memakai snapshot `RepeatableRead` ditambah pelacakan read set dan validasi graf ketergantungan serialisasi saat commit; bagian ADR-0036 yang menolak `SERIALIZABLE` dengan `ErrUnsupportedIsolation` digantikan keputusan ini. `Get` mencatat kunci yang dibaca (termasuk hasil `ErrNotFound`), `Scan` mencatat rentang setengah-terbuka dengan batas yang disalin defensif, dan pembacaan dari tulisan lokal tidak menambah read set. Setiap commit `Serializable` membentuk record immutable (`startTS`, `commitTS`, read key/range, write set) di bawah `ssiMu`; graf konflik berisi tepi write-read, write-write, dan read-write diperiksa siklusnya sebelum `mvcc.Store.Commit`, sehingga kegagalan mengembalikan `ErrSerializationFailure` tanpa menulis sebagian, meng-abort transaksi, melepas kunci, dan menghapusnya dari registry. Transaksi read-only (commitTS nol) ikut divalidasi tetapi tidak mengalokasikan timestamp. First-committer-wins tetap diperiksa lebih dulu untuk konflik tulis kunci sama (`ErrWriteConflict`), dan record lama dipangkas berdasarkan reachability dari penulis yang commit setelah snapshot transaksi `Serializable` aktif. Keputusan ini membatasi deteksi pada interaksi antar-transaksi `Serializable`; transaksi level lain tidak masuk graf dan integrasi store SQL/MVCC penuh tetap menyusul. Tidak ada perubahan format on-disk maupun decoder baru. Uji mencakup write skew pada kedua urutan commit, read set rentang `Scan`/kunci absen, anomali read-only, skenario valid yang tetap commit, rollback/abort deadlock membersihkan registry, konkurensi increment `-race`, serta dokumentasi [TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md).

## ADR-0039: Savepoint bernama di `internal/txn`

**Diterima.** `Txn` menyediakan API savepoint `Savepoint(name)`, `RollbackToSavepoint(name)`, dan `ReleaseSavepoint(name)` pada transaksi aktif. Setiap savepoint menyimpan salinan buffer tulisan (`writes`/`order`) dan read set SSI (`readKeys`/`readRanges`) dengan peta/slice baru sehingga perubahan berikutnya dan rollback berulang tidak saling memengaruhi; nama kosong ditolak `ErrEmptySavepointName`, nama yang tidak ada ditolak `ErrSavepointNotFound`, dan transaksi yang sudah selesai menolak seluruh operasi dengan `ErrTxnClosed`. Nama ganda diizinkan dengan semantik LIFO: operasi merujuk savepoint terbaru bernama sama; `RollbackToSavepoint` memulihkan state ke titik tersebut, mempertahankan savepoint itu sendiri, dan membuang savepoint setelahnya; `ReleaseSavepoint` menghapus savepoint bernama beserta yang setelahnya tanpa membatalkan tulisan. Commit, rollback, dan abort (termasuk gagal SSI/konflik tulis/deadlock) membersihkan stack savepoint. Kunci baris yang sudah diperoleh tidak dilepas oleh rollback savepoint dan tetap dipegang sampai transaksi selesai karena `LockManager` belum memiliki subtransaksi/refcount kunci; keputusan ini konservatif dan aman terhadap isolasi. Tidak ada perubahan format on-disk maupun decoder baru; pernyataan SQL `SAVEPOINT`/`ROLLBACK TO`/`RELEASE` menjadi tanggung jawab lapisan SQL berikutnya. Uji mencakup rollback dasar/berulang, validasi nama, savepoint bersarang, release dan nama duplikat, pemulihan read set SSI serta pembatalan tulisan SSI, pembersihan saat transaksi selesai, kunci yang tetap dipegang, dan konkurensi `-race`. Lihat [TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md).

## ADR-0040: GC versi MVCC dengan compaction filter dan watermark di `internal/mvcc`

**Diterima.** `Store` MVCC kini memiliki pin snapshot, watermark, dan garbage collection versi di memori (`gc.go`). `Pin(ts)` mengembalikan fungsi release idempoten untuk menahan versi yang dibutuhkan snapshot pada `ts`; `SnapshotPinned`/`SnapshotAtPinned` melakukan pemotongan dan peminaan secara atomik; `Watermark()` melaporkan timestamp pin minimum atau commit terakhir bila tidak ada pin. `GC()` memadatkan sampai watermark aman, sedangkan `GCTo(watermark)` menerima target eksplisit dan menolak watermark mundur (`ErrWatermarkRewind`), melewati commit terakhir (`ErrWatermarkFuture`), atau melewati pin aktif (`ErrWatermarkPinned`). Compaction filter per kunci mempertahankan versi basis terbaru `<= watermark` bila berupa nilai beserta seluruh transisi di atas watermark; tombstone basis dan tombstone beruntun di depan state kosong dibuang, sedangkan tombstone di atas watermark yang menutupi nilai hidup dipertahankan. Kunci tanpa versi tersisa dihapus, `History` hanya memuat versi yang dipertahankan, dan `SnapshotAt`/`Pin` di bawah watermark ditolak `ErrSnapshotTooOld` (timestamp yang sudah dipadatkan tidak lagi dapat dibaca). `GCStats` melaporkan watermark, versi yang dibuang, serta kunci yang dipadatkan/dihapus; GC pada watermark sama idempoten. `Manager` memin snapshot awal setiap transaksi aktif dan melepasnya pada commit (termasuk hanya-baca), rollback, abort konflik tulis, abort SSI, dan abort deadlock sehingga `Manager.GC()` tidak membuang versi yang masih dibutuhkan transaksi berjalan; snapshot di luar transaksi wajib dipin sendiri sebelum melewati GC. Keputusan ini tidak mengubah format on-disk maupun decoder dan belum menghubungkan GC ke compaction engine LSM atau `GC_WATERMARK` manifest karena MVCC saat ini masih in-memory. Uji mencakup filter tombstone/nilai, validasi watermark/pin, snapshot historis terpin, model acak dengan pin dan GC, konkurensi `-race`, serta pelepasan pin pada seluruh jalur akhir transaksi. Lihat [TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md).


## ADR-0041: Checker isolasi berbasis history di `internal/txn`

**Diterima.** `internal/txn/isolation.go` menambahkan checker history transaksi (`HistoryEvent`, `Anomaly`, `CheckHistory`) untuk menguji `Manager`/`Txn` dan menjadi landasan uji isolasi Fase 4. History adalah total order kejadian `Begin`, `Read`, `Write`, `Scan`, `Commit`, dan `Abort`; `CheckHistory(events, level)` memvalidasi struktur history lalu memeriksa kesesuaian setiap pembacaan dengan snapshot/commit yang seharusnya terlihat, termasuk overlay tulisan lokal (read-your-writes). Aturan snapshot dibedakan per level: `RepeatableRead`/`Serializable` memakai commit sebelum `Begin`, `ReadCommitted` memakai commit terbaru sebelum operasi baca. Checker mendeteksi dirty read (nilai tulisan transaksi lain yang belum commit atau abort), non-repeatable read, phantom read, read skew, pelanggaran first-committer-wins (`AnomalyWriteConflict`), dan anomali history tidak valid. Untuk `Serializable`, graf ketergantungan serialisasi wr/ww/rw (termasuk rentang `Scan` dan kunci absen) diperiksa siklusnya dan dilaporkan sebagai `AnomalySerializationCycle`; write skew tidak dianggap anomali pada `RepeatableRead` karena sah menurut snapshot isolation. Checker hanya alat pengujian/verifikasi dan tidak mengubah format on-disk, decoder, atau perilaku transaksi. Uji mencakup deteksi setiap jenis anomali pada history sintetis, history tidak valid, scan dengan tulisan lokal, serta history acak deterministik ber-seed untuk ketiga level dengan beberapa transaksi aktif, campuran operasi, commit/rollback/konflik, dan GC berkala. Lihat [TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md) dan [TESTING_QUALITY.md](TESTING_QUALITY.md).

## ADR-0042: Batas umur dan ukuran transaksi di `internal/txn`

**Diterima.** `TransactionLimits{MaxAge, MaxWrites, MaxBytes}` membatasi umur serta buffer tulisan transaksi; field nol berarti tanpa batas dan nilai negatif ditolak `ErrInvalidLimits`. `NewManager` memakai default konservatif (`MaxAge` 5 menit, `MaxWrites` 100000 kunci berbeda, `MaxBytes` 64 MiB), sedangkan `NewManagerWithOptions`/`NewManagerWithLimits` menerima batas eksplisit dan `ManagerOptions.Clock` untuk pengukuran umur (default `env.RealClock`, deterministik dengan `env.Sim`), dan `Manager.Limits()` mengekspos konfigurasi. Umur diukur sejak `Begin` dan diperiksa secara lazy pada setiap operasi transaksi sebelum/sesudah penantian kunci serta sebelum commit; transaksi yang mencapai `MaxAge` di-abort, melepas buffer, kunci, pin GC, dan registry SSI, lalu mengembalikan `ErrTxnExpired`, sedangkan `Rollback` tetap melepas resource. `MaxWrites` menghitung kunci berbeda dan `MaxBytes` menghitung total `len(key)+len(value)` di buffer (tombstone hanya kunci); menimpa kunci yang sama menghitung ulang ukuran, `Delete` tetap memakai slot kunci sampai commit, dan `Set`/`Delete` yang melampaui batas ditolak `ErrTxnTooLarge` tanpa mengubah buffer/state. Savepoint ikut menyimpan `writeBytes` sehingga rollback savepoint memulihkan kuota. Pemeriksaan lazy dipilih agar tidak menambah goroutine pengawas dan tetap deterministik pada jam simulasi; batas umur tidak memotong `Lock` yang sedang menunggu di luar context pemanggil. Lapisan SQL memetakan transaksi kedaluwarsa pada klausa `FOR UPDATE/SHARE` ke `IC2008`. Keputusan ini tidak mengubah format on-disk maupun decoder. Uji mencakup validasi/default batas, batas jumlah kunci dan byte termasuk timpa/hapus/savepoint/rollback, kedaluwarsa pada semua operasi dan commit, pelepasan kunci/pin/SSI serta GC, pemetaan SQL, dan konkurensi `-race`. Lihat [TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md).

## ADR-0043: Handshake PostgreSQL v3 dan SCRAM-SHA-256 (+PLUS)

**Diterima.** Handshake PostgreSQL v3 diimplementasikan di `internal/wire/pg`
dengan decoder/encoder framing yang dibatasi (`MaxStartupPacketSize` 10000
byte mengikuti libpq, parameter startup maksimum 128 dengan validasi
NUL/UTF-8/duplikat, pesan auth maksimum 16 KiB, payload pesan umum default
16 MiB) dan `Server.Accept(env.Conn)` yang menangani loop negosiasi
SSLRequest/GSSENCRequest/CancelRequest sebelum StartupMessage 3.0. SSLRequest
dijawab `N` tanpa hook atau `S` lalu memanggil `TLSUpgradeFunc` yang
mengembalikan koneksi terbungkus TLS beserta hash `tls-server-end-point`
untuk SCRAM-PLUS; GSS selalu `N`; CancelRequest mengembalikan
`pg.ErrCancelRequest` tanpa respons. Autentikasi memakai mesin SCRAM di
`internal/auth` (RFC 5802/7677) di atas primitif `internal/crypto/scram.go`
(SHA-256, HMAC-SHA-256, PBKDF2-HMAC-SHA-256, constant-time compare XOR, hash
sertifikat), dengan verifier tanpa password plaintext, dummy verifier acak
untuk pengguna tak dikenal, penolakan downgrade channel binding `y`, serta
ErrorResponse FATAL yang hanya memuat SQLSTATE/pesan aman (IC4001 08P01,
IC4002 08006, IC5001 28P01, IC5002 28000). `TLSUpgradeFunc` dipisahkan agar
TLS PQC 1.3/hybrid dan `tls.require_pq` dapat ditambahkan pada item Fase 5
berikutnya tanpa mengubah framing/auth; ReadyForQuery, ParameterStatus, dan
BackendKeyData dikirim bersama lapisan query. Keputusan ini tidak mengubah
format on-disk dan tidak menambah dependency. Uji mencakup KAT RFC 7677,
roundtrip non-PLUS/PLUS, penolakan format/downgrade/kredensial, negosiasi dan
batas, `-race`, serta fuzz `FuzzAuth_scramServer`/`FuzzWireDecoder`. Lihat
[POSTGRES_PROTOCOL.md](POSTGRES_PROTOCOL.md) dan
[TESTING_QUALITY.md](TESTING_QUALITY.md).

## ADR-0044: Simple/Extended Query dan pipelining di `internal/wire/pg`

**Diterima.** Lapisan query PostgreSQL v3 ditambahkan di `internal/wire/pg`
(`query.go`, `types.go`, `handler.go`) dan dijalankan lewat
`(*pg.Conn).Serve(ctx, *sql.Session)`. Setelah handshake, `Serve` mengirim
`ParameterStatus` (versi server `16.0 (IcoriaDB)`, encoding UTF-8, `TimeZone`
UTC, `integer_datetimes`, `standard_conforming_strings`, `application_name`),
`BackendKeyData` acak dari `env.NewCryptoRand`, dan `ReadyForQuery` status `I`.
Pesan query di-decode dengan batas eksplisit (query 1 MiB, nama statement/
portal 128 byte, nilai parameter 16 MiB, 32767 kode format) dan seluruh field
string wajib NUL-terminated serta UTF-8 valid.

Simple Query menerima banyak pernyataan, mengirim `RowDescription`/`DataRow`/
`CommandComplete`, `EmptyQueryResponse` untuk query kosong, dan memulihkan
koneksi setelah `ErrorResponse` severity `ERROR` dengan `ReadyForQuery`.
Extended Query mengimplementasikan Parse/Bind/Describe/Execute/Close/Sync/
Flush/Terminate: `Session.Prepare` dipakai untuk `SELECT`/`INSERT`/`UPDATE`/
`DELETE`, sedangkan DDL dan `PREPARE`/`EXECUTE`/`DEALLOCATE` memakai fallback
`Session.ExecuteSQL` tanpa parameter; `Describe` statement mengirim
`ParameterDescription` + `RowDescription`/`NoData`; `Execute` mendukung
`MaxRows`/`PortalSuspended`/resume dan tag yang sama untuk Execute ulang;
error extended diabaikan sampai `Sync` berikutnya. Metadata kolom berasal dari
`internal/sql/describe.go` (`ResultColumn`, `Describe`,
`DescribeWithParameterTypes`, `InferParameterTypes`, `Session.Describe`)
dengan tipe tak diketahui dipetakan ke `TEXT`. Parameter dan hasil mendukung
format teks dan biner untuk `BOOL`, integer 2/4/8 byte, float, `NUMERIC`
(base 10000 biner), `BYTEA`, `TEXT`/`VARCHAR`/`JSON`, `TIMESTAMP`/
`TIMESTAMPTZ` (mikrodetik sejak 2000-01-01 UTC), dan `UUID`, dengan pemetaan
OID PostgreSQL yang didokumentasikan di
[POSTGRES_PROTOCOL.md](POSTGRES_PROTOCOL.md).

Supaya pipelining tidak deadlock pada pipe tak ber-buffer, keluaran memakai
`bufio.Writer` 64 KiB, `Sync`/`Flush`/`Terminate` dan respons Simple Query
mem-flush, sedangkan `ErrorResponse` extended baru di-flush pada `Sync`/
`Flush`; pesan antara setelah error dilewati. Kesalahan framing, pesan
frontend tak dikenal, dan payload `Terminate` non-kosong tetap fatal
(`FATAL`, `IC4001`). Tidak ada perubahan format on-disk maupun dependency
baru. Keputusan ini belum mencakup COPY, pembatalan query nyata, cursor
`DECLARE`/`FETCH`, transaksi SQL, `pg_catalog`, dan TLS PQC. Uji mencakup
seluruh alur query, tipe/format, error recovery, pipelining, `-race`, fuzz
`FuzzQueryDecoder`, serta metadata `internal/sql/describe_test.go`. Lihat
[POSTGRES_PROTOCOL.md](POSTGRES_PROTOCOL.md),
[PREPARED_STATEMENTS.md](PREPARED_STATEMENTS.md), dan
[TESTING_QUALITY.md](TESTING_QUALITY.md).

## ADR-0045: COPY IN/OUT di `internal/sql` dan `internal/wire/pg`

**Diterima.** `internal/sql` menambahkan pernyataan `COPY` (`CopyStmt`,
`CopyDirection`, serta flag opsi internal) pada lexer/parser/AST dengan
sintaks `COPY table [(kolom)] FROM STDIN`, `COPY table [(kolom)] TO STDOUT`,
dan `COPY (SELECT ...) TO STDOUT`, baik opsi modern `WITH (...)` maupun legacy
`BINARY/CSV/TEXT/HEADER/DELIMITER/NULL/QUOTE/ESCAPE/ENCODING [AS]`. Parser
menerapkan default dan menolak `WITH` tanpa opsi. API publik baru:
`Session.DescribeCopy`, `Session.CopyFrom`, `Session.CopyTo`,
`ResolveCopyOptions`, `CopyOptions`, `CopyOutResult`, dan
`MaxCopyDataSize` (64 MiB). `ResolveCopyOptions` memvalidasi format
`text`/`csv`/`binary`, delimiter/quote/escape satu byte bukan CR/LF/NUL,
larangan opsi yang tidak berlaku per format, delimiter != quote untuk CSV,
serta `NULL` yang tidak dapat direpresentasikan (`NULL ''` pada text, atau
mengandung delimiter/CR/LF pada CSV) dengan `IC3012`; target/kolom tidak ada
memakai `IC3002`/`IC3003` dan data tidak valid `IC3010`/`IC3011`.

COPY FROM memakai ulang jalur `INSERT` lewat `prepareInsertRows` (refactor
`execInsert`) sehingga kolom yang tidak disebut dievaluasi `DEFAULT`-nya,
seluruh constraint/PK/indeks divalidasi atas state final, dan seluruh batch
diterapkan atomik; kegagalan satu baris tidak menulis baris lain. Parser data
di `internal/sql/copy.go` mendukung text (baris LF/CRLF, delimiter, penanda
NULL, escape backslash/oktal, terminator `\.`), CSV (record multi-baris,
quote/escape, `HEADER`, NULL hanya field tanpa kutip), dan binary
(`PGCOPY\n\xff\r\n\0`, flag nol, area ekstensi, tuple, trailer `-1`). Nilai
dikonversi ke tipe kolom lalu tetap melalui `CastValue`; bytea teks memakai
`ParseBytes`, numeric biner base-10000 dan timestamp epoch PostgreSQL
`2000-01-01` di-decode dengan validasi panjang/rentang. `Session.Execute` biasa
menolak `*CopyStmt` dengan `IC3012`.

`internal/wire/pg` menambahkan pesan `CopyInResponse` (`G`),
`CopyOutResponse` (`H`), `CopyData` (`d`), `CopyDone` (`c`), `CopyFail` (`f`),
encoder/decoder beserta batas payload, writer `writeCopyData` yang memecah
data >1 MiB, dan serialisasi COPY TO text/CSV/binary (escape nilai yang sama
dengan penanda NULL, quoting CSV, header, binary header/tuple/trailer).
COPY hanya dilayani pada Simple Query; `Parse` untuk `*sql.CopyStmt` ditolak
`IC3012` (`0A000`) agar Extended Query tidak memulai COPY. COPY IN memvalidasi
target/opsi sebelum `CopyInResponse`, mem-flush respons, mengakumulasi
`CopyData` dengan batas 64 MiB (`IC6002`/`53200` sambil drain sampai
`CopyDone`/`CopyFail`), membalas `CopyFail` dengan `IC3013` (`57014`), dan
menganggap pesan lain selama COPY IN sebagai pelanggaran protokol fatal
`IC4001` (`08P01`). COPY OUT mengumpulkan dan membatasi hasil sebelum
mengirim `CopyOutResponse`, lalu `CopyData` berpotongan, `CopyDone`, dan
`CommandComplete` `COPY n`. Kedua arah memakai pemulihan `ErrorResponse`
Simple Query sehingga koneksi tetap hidup setelah error yang dapat dilaporkan.

Keputusan ini tidak mengubah format on-disk dan tidak menambah dependency.
Uji mencakup parser/invarian AST, COPY SQL text/CSV/binary termasuk NULL,
escape/quote, header, bytea/numeric/timestamp/UUID, default kolom, atomisitas,
validasi opsi/batas/error, COPY TO tabel/query, fuzz `FuzzCopyData`, uji wire
COPY IN/OUT, CopyFail/data rusak/pesan fatal, multi-statement/pipelining,
penolakan Extended, codec pesan/chunking, perluasan `FuzzQueryDecoder`, dan
`-race`. Lihat [POSTGRES_PROTOCOL.md](POSTGRES_PROTOCOL.md) dan
[TESTING_QUALITY.md](TESTING_QUALITY.md).

## ADR-0046: Normalisasi error dan pemetaan SQLSTATE di `internal/sql` dan `internal/wire/pg`

**Diterima.** Semua error yang keluar dari batas API publik SQL dinormalisasi
oleh `sql.NormalizeError`/`sql.NormalizeErrorWithSource`
(`internal/sql/errors.go`) menjadi `*errs.Error` dengan kode `ICxxxx` dan
SQLSTATE yang stabil. Entry point yang dinormalisasi adalah `Session`
(`ExecuteSQL`, `Execute`, `Prepare`, `PreparedStatement.Execute`, `Describe`,
`DescribeCopy`, `CopyFrom`, `CopyTo`) serta `Catalog` (`OpenCatalog`,
`ApplyDDL`). `*errs.Error` yang sudah ada (langsung atau dalam rantai `%w`)
dipertahankan apa adanya; `Cause` selalu dipertahankan sehingga
`errors.Is`/`errs.Is` tetap menjangkau error asli, termasuk kegagalan injeksi
store dan `context.Canceled`.

`*sql.ParseError` dipetakan ke `IC3001` (`42601`) dengan `Hint` dan
`Position` karakter 1-based di dalam sumber SQL (`utf8.RuneCountInString`
atas prefix sampai offset, fallback offset+1 bila sumber kosong).
`context.Canceled`/`DeadlineExceeded` dipetakan ke `IC3013`/`IC3014`
(`57014`). Sentinel `internal/txn` dipetakan ke `IC2001` (`40001`) untuk
konflik tulis/serialisasi, `IC2002` (`40P01`) deadlock, `IC2003` (`55P03`)
kunci tidak tersedia/dilewati, `IC2004` (`54000`) transaksi terlalu besar,
`IC2005` (`25006`) transaksi kedaluwarsa, `IC2008` (`25000`) transaksi
tertutup, `IC3010` (`22P02`) isolasi tidak dikenal, `IC3012` (`0A000`)
isolasi belum didukung, `IC3002` (`42P01`) savepoint/key tidak ditemukan,
serta `IC3001` (`42601`) untuk argumen tidak valid. Jalur penguncian SQL
(`mapSelectLockError`) tetap memetakan transaksi kedaluwarsa pada
`SELECT ... FOR UPDATE/SHARE` ke `IC2008` sesuai ADR-0042. Sentinel `kv`
dipetakan ke `IC1001` (`XX001`) korupsi, `IC1004` (`53100`) I/O,
`IC4002` (`08006`) tertutup/terkunci, dan `IC6003` (`53400`) write stall;
bila rantai error membawa `*errs.Error` rinci (mis. `IC1002`/`IC1003`), kode
rinci itu yang dipertahankan. Error non-katalog yang tidak dikenali
dipetakan ke kode baru `IC1000` (`XX000`, pesan "kesalahan internal") tanpa
membocorkan pesan aslinya; fallback `IC3001` pada `normalizeQueryError`
dihapus. `normalizeQueryError` di wire menjadi delegasi ke
`sql.NormalizeError`.

`ErrorResponse` (`internal/wire/pg/protocol.go`) kini mengirim field
opsional `H` (`errs.Error.Hint`) dan `P` (`errs.Error.Position`) selain
`S`/`V`/`C`/`M`; `Detail` dan `Cause` tetap tidak pernah dikirim dan field
`D` tidak dipakai. Parse error Simple Query memakai
`NormalizeErrorWithSource(err, query)`, sedangkan Extended Query `Parse`
memakai sumber pesan Parse sehingga posisi `P` dihitung dalam karakter, bukan
byte, dan konsisten untuk sumber UTF-8 multibyte.

Keputusan ini tidak mengubah format on-disk maupun dependency. Uji mencakup
table-driven seluruh sentinel `txn`/`kv`/`mvcc`/context, `ParseError` dengan
karakter multibyte dan fallback posisi, preservasi kode `*errs.Error` dan
rantai `Cause`, fallback `IC1000` yang aman, normalisasi entry point
`Session`/`Catalog`, field `H`/`P` tanpa `D`/detail internal, pemetaan wire
end-to-end untuk parse/constraint/txn-lock/COPY/store tertutup, serta
koneksi yang tetap hidup setelah error. Lihat
[POSTGRES_PROTOCOL.md](POSTGRES_PROTOCOL.md) dan
[TESTING_QUALITY.md](TESTING_QUALITY.md).

## ADR-0047: Serialisasi penulis SQL antar-sesi

**Diterima (sementara).** Eksekusi DML membaca seluruh baris tabel, memvalidasi
constraint, lalu menulis satu batch. Server memberi tiap koneksi `Session`
sendiri tanpa koordinasi, sehingga penulis konkuren kehilangan update dan dapat
melanggar primary key tanpa error. `Catalog`, yang dibagi seluruh sesi, kini
memegang semaphore tulis: DML, `ApplyDDL`, dan `COPY FROM` mengambilnya sebelum
membaca skema dan melepasnya setelah batch diterapkan. Semaphore berupa kanal
agar tunggu dapat dibatalkan context. Urutan kunci: semaphore tulis, lalu
mutex katalog.

Alternatif kunci per tabel ditolak untuk saat ini karena foreign key dan DDL
menyentuh beberapa tabel dan memerlukan urutan kunci tersendiri. Menghubungkan
`internal/txn` ditunda karena `mvcc.Store` masih in-memory dan pilihan
integrasinya memerlukan RFC.

Konsekuensi: throughput tulis SQL setara satu penulis; `SELECT` tidak antre.
Keputusan ini tidak mengubah format on-disk dan digantikan saat transaksi SQL
terhubung ke engine. Lihat [TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md).

Digantikan oleh [ADR-0051](#adr-0051-kunci-baris-penjaga-dan-kunci-tabel-sql).

## ADR-0048: Urutan kunci internal SST menurut user key (format v3)

**Diterima.** SST membandingkan kunci internal `user_key‖ts_inv‖kind` sebagai
satu deret byte, sedangkan memtable dan merge membandingkan user key lalu
versi. Bila satu user key adalah awalan user key lain (`k1` dan `k10`), kedua
urutan berbeda: `ts_inv` milik `k1` diawali `0xFF` sehingga terurut setelah
`k10`. Builder menolak entri itu, flush gagal, dan engine menolak tulisan
berikutnya. v0.1.0 terdampak. Data yang sudah di-ack tetap ada di WAL.

SST kini memakai urutan yang sama dengan memtable. Layout byte tidak berubah,
tetapi `format_ver` naik ke 3 karena pencarian biner binary lama dapat salah
pada file dengan urutan baru. File v1/v2 tetap dibaca tanpa migrasi: builder
lama hanya menerima entri yang naik menurut kedua urutan.

Alternatif yang ditolak: encoding user key dengan terminator (mengubah semua
file dan memperbesar kunci) serta menolak kunci berawalan di API (membatasi
pola kunci yang umum).

Konsekuensi: DB yang macet pulih saat dibuka karena WAL di-replay lalu
dituang. Downgrade tidak didukung setelah ada file v3; binary lama menolak
membacanya. Lihat [ON_DISK_FORMAT.md](ON_DISK_FORMAT.md).

## ADR-0049: Compaction berjalan saat ada snapshot aktif

**Diterima.** Compaction dulu tidak dimulai selama ada versi yang dipinjam,
termasuk oleh `Get` yang sedang berjalan. Transaksi panjang (RFC 0005) akan
menumpuk file L0 tanpa batas dan memperlambat setiap pembacaan.

Penundaan itu dihapus karena tidak diperlukan. Snapshot mem-pin versinya, dan
sweep hanya menghapus file yang tidak dirujuk versi current, versi yang dipin,
atau output yang belum tercatat di manifest. Snapshot baru selalu memakai `seq`
terbaru, jadi output compaction cukup memuat versi terbaru per kunci.

Bukti: `specs/Compaction.tla` diperiksa menyeluruh dengan TLC, termasuk crash
dan append manifest yang ambigu; uji model acak dengan snapshot yang ditahan;
dan crash test `SIGKILL` saat flush, compaction, dan snapshot berjalan
bersamaan. Menghapus perlindungan pin atau output dari model maupun kode
membuat pemeriksaannya gagal.

Konsekuensi: file lama tetap memakai disk sampai snapshot terakhir yang
merujuknya dilepas, jadi umur snapshot perlu dibatasi (RFC 0005 bagian 4.10).
`EncryptAtRest` tetap menolak berjalan saat ada snapshot karena wajib menghapus
file plaintext lama. Format on-disk tidak berubah.

## ADR-0050: Satu snapshot per pernyataan dan commit tervalidasi

**Diterima.** Tahap 0 dan 1 dari [RFC 0005](rfcs/0005-sql-transactions.md).
Sebelumnya setiap scan membuat snapshot sendiri dan lookup baris dari indeks
membaca data terbaru. `SELECT` lewat indeks yang bersamaan dengan `UPDATE`
karena itu dapat gagal `IC1003` ("korup") pada data yang sehat, dan `JOIN`
dapat membaca dua titik waktu.

Setiap `SELECT`, DML, dan `COPY` kini membaca lewat satu `TxnStore`, yaitu
snapshot engine ditambah tulisan lokal. Katalog dibekukan pada titik yang sama.
Tulisan dikumpulkan, lalu di-commit sebagai satu batch oleh `committer`. Dengan
`commitMu` dipegang, ia memeriksa apakah kunci sudah di-commit penulis lain
setelah snapshot (`IC2001`), lalu menulis. Nomor commit berasal dari `seq`
engine, yang diekspos lewat `kv.Batch.Seq` dan `kv.Snapshot.Seq`.

Semaphore ADR-0047 masih ada, jadi konflik belum bisa muncul lewat SQL.
Validasi dipasang lebih dulu agar penghapusan semaphore pada tahap 2 tidak
sekaligus mengubah jalur commit. Validasi per kunci saja tidak melindungi
`UNIQUE` dan foreign key; kunci penjaga pada tahap 2 yang melakukannya.

Konsekuensi: snapshot ditahan selama pernyataan berjalan. Alokasi rowid tetap
ditulis langsung di luar pernyataan. `Store` tanpa `ViewOpener` dibaca tanpa
isolasi snapshot; hanya double uji yang demikian. Format on-disk tidak berubah.

## ADR-0051: Kunci baris, penjaga, dan kunci tabel SQL

**Diterima.** Tahap 2 dari [RFC 0005](rfcs/0005-sql-transactions.md),
menggantikan semaphore ADR-0047. Semua penulis SQL tetap berbagi satu
`Catalog`, tetapi serialisasi kini per tabel, per baris, dan per tuple
constraint sehingga penulis pada baris berbeda dapat berjalan bersamaan.

`Catalog` memegang `txn.LockManager` in-memory beserta `committer` dan
`rowIDAllocator` tingkat database. Ruang kunci SQL memakai prefix `0x03`:
kunci tabel (`'t'`), baris (`'r'`), penjaga unik/FK (`'g'`), dan katalog
(`'c'`). Urutan kunci global: `LockManager` → `commitMu` → mutex katalog →
engine; kunci tidak pernah ditunggu sambil memegang `commitMu` atau mutex
katalog.

- DML dan `COPY FROM` mengambil kunci tabel shared untuk target beserta
  tabel induk/anak foreign key sebelum snapshot. DDL mengambil kunci katalog
  exclusive lalu kunci tabel exclusive terurut untuk seluruh tabel yang
  disentuh dan dirujuk FK.
- `INSERT`/`COPY` mengambil penjaga PK, `UNIQUE`, dan indeks unik exclusive
  serta penjaga tuple induk FK shared sebelum membaca baris. `UPDATE`
  mengambil kunci baris exclusive dan penjaga unik/FK untuk nilai lama dan
  baru. `DELETE` mengambil kunci baris dan penjaga unik exclusive sebelum
  memeriksa tabel anak. Tuple dengan `NULL` tidak memerlukan penjaga.
- Setelah kunci didapat, penulis memeriksa commit terbaru pada kunci itu
  setelah snapshot-nya. `READ COMMITTED` mengulang pernyataan dengan snapshot
  baru sambil memegang kunci (dibatasi 1024 percobaan); `REPEATABLE READ`
  gagal `IC2001`; deadlock `LockManager` menjadi `IC2002`. Tabel commit
  terbaru mencatat penjaga shared agar delete induk mendeteksi insert anak,
  tetapi validasi penjaga shared hanya membandingkan commit exclusive sehingga
  insert anak bersamaan ke induk yang sama tidak saling konflik.
- `rowIDAllocator` memesan ID per blok 256 secara durabel di luar transaksi
  lewat `RowIDKey`; rollback atau restart meninggalkan celah, tetapi ID tidak
  pernah dipakai ulang dan fsync per baris hilang.
- `SELECT ... FOR UPDATE/SHARE` mengambil kunci tabel shared lewat
  `LockManager` transaksi pada `Session`; penyatuan penuh dengan
  `Catalog.locks` dan DML transaksi eksplisit diselesaikan pada tahap 3
  (ADR-0052).

Bukti: `specs/TxnCommit.tla` diperiksa dengan TLC untuk urutan validasi,
append, pencatatan, ack, dan append ambigu (tanpa pelanggaran invarian);
uji konkurensi deterministik dan acak untuk retry `READ COMMITTED`, `IC2001`
`REPEATABLE READ`, deadlock `IC2002`, kunci tabel/katalog DDL, penjaga unik
termasuk indeks unik, penjaga FK shared/exclusive, serta alokator rowid;
dan uji diferensial yang menjalankan jadwal acak ber-seed yang sama pada
`internal/txn`/`mvcc.Store` dan jalur commit SQL di atas `KVStore` lalu
memeriksa `CheckHistory` serta membandingkan history keduanya.

Konsekuensi: semaphore ADR-0047 dihapus; kunci dan tabel commit terbaru
hanya ada di memori, dan setelah restart tidak ada transaksi aktif yang
bertahan sehingga map kosong tetap benar. Format on-disk tidak berubah.
`SELECT` biasa tetap tanpa kunci. Lihat [TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md)
dan [TESTING_QUALITY.md](TESTING_QUALITY.md).


## ADR-0052: Transaksi SQL eksplisit dan implisit tahap 3

**Diterima.** Tahap 3 dari [RFC 0005](rfcs/0005-sql-transactions.md) di atas
`Catalog.locks`, `committer`, dan `TxnStore` tahap 1–2. `Session` menyimpan
state `sessionTxn` (status `I`/`T`/`E`, level isolasi, read-only, penanda
implisit, pemilik kunci, write set, salinan pengaturan sesi, kunci tulis,
dan DDL tertunda) sehingga `BEGIN`/`START TRANSACTION`, `COMMIT`/`END`,
`ROLLBACK`/`ABORT`, `SET TRANSACTION`, dan `SHOW transaction_isolation`
bekerja lintas pernyataan tanpa mengubah format on-disk.

- `READ COMMITTED` membuka snapshot baru per pernyataan sambil mempertahankan
  write set dan kunci; `REPEATABLE READ` menahan snapshot pertama sampai
  transaksi selesai. `READ UNCOMMITTED` dipetakan ke `READ COMMITTED`;
  `SERIALIZABLE` ditolak `IC3012` (`0A000`) sampai tahap 6. `SET TRANSACTION`
  hanya boleh mengubah mode sebelum pernyataan pertama. DML, `COPY FROM`, dan
  `SELECT ... FOR UPDATE/SHARE` dalam transaksi memakai `writeLocks` milik
  transaksi dan memegang kunci sampai commit/rollback.
- Status `E` hanya menerima `ROLLBACK`, `ROLLBACK TO`, dan `COMMIT`; `COMMIT`
  pada status `E` melakukan rollback dengan tag `ROLLBACK`, perintah lain
  ditolak `IC2011` (`25P02`). `BEGIN` di dalam transaksi memberi
  `NoticeResponse` peringatan `25001`; `COMMIT`/`ROLLBACK` di luar transaksi
  memberi peringatan `25P01` tanpa mengubah status.
- Simple Query multi-pernyataan dan rangkaian Extended Query sampai `Sync`
  menjadi satu transaksi implisit. Error di dalamnya me-rollback seluruh
  rangkaian dan mengirim `ReadyForQuery` `I`; transaksi eksplisit yang gagal
  tetap `E`. `Sync` meng-commit transaksi implisit, menutup portal, dan
  mempertahankan prepared statement. `SET` di dalam transaksi dipulihkan oleh
  rollback dan wire mengirim ulang `ParameterStatus` untuk nilai yang berubah.
- DDL implisit satu pernyataan ditunda sampai commit implisit; DDL di dalam
  transaksi implisit multi-pernyataan atau setelah pernyataan lain sebelum
  `Sync` ditolak `IC3012` (`0A000`) agar tidak ada perubahan skema parsial.
  DDL di dalam transaksi eksplisit tetap ditolak `0A000` sampai tahap 5.
- `Terminate`, EOF, pembatalan context `Serve`, dan shutdown server
  memanggil `RollbackActive` untuk melepas write set, kunci, dan snapshot
  transaksi aktif.

Bukti: `internal/sql/transaction_test.go` dan
`internal/wire/pg/transaction_test.go` menguji parser, status `I`/`T`/`E`,
peringatan `25001`/`25P01` lewat `NoticeResponse`, isolasi `READ COMMITTED`
vs `REPEATABLE READ`, kunci lintas transaksi, `SET` rollback, DDL
implisit/eksplisit, COPY dalam transaksi, transaksi implisit Simple/Extended
atomik, portal/prepared statement, serta rollback saat `Terminate`/EOF; seed
sintaks transaksi ditambahkan ke `FuzzParse`. Tidak ada perubahan
WAL/SSTable/manifest.

Konsekuensi: perilaku Simple Query multi-pernyataan berubah menjadi atomik
sesuai PostgreSQL, dan `ReadyForQuery` tidak lagi selalu `I`. Savepoint SQL
(tahap 4), DDL transaksional (tahap 5), `SERIALIZABLE` (tahap 6), serta
pengawas batas umur/ukuran transaksi SQL belum tersedia. Lihat
[TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md),
[POSTGRES_PROTOCOL.md](POSTGRES_PROTOCOL.md), dan
[TESTING_QUALITY.md](TESTING_QUALITY.md).

## ADR-0053: Savepoint SQL, batas transaksi, dan pengawas timeout tahap 4

**Diterima.** Tahap 4 RFC 0005 menambahkan savepoint SQL, batas sumber daya
transaksi SQL, dan pengawas timeout aktif tanpa mengubah format on-disk.

Savepoint SQL diimplementasikan di `sessionTxn`, bukan dengan subtransaksi
LockManager. Setiap `SAVEPOINT` menyalin write set `TxnStore`
(`map[string]localWrite` dan total `writeBytes`), salinan
`runtime.settings`, serta `writeLocks.recorded`. `ROLLBACK TO SAVEPOINT`
memulihkan ketiganya, membuang savepoint setelah titik tujuan, mempertahankan
savepoint tujuan, dan mengubah status transaksi `E` kembali ke `T`;
`RELEASE SAVEPOINT` membuang savepoint tujuan beserta savepoint setelahnya.
Nama ganda memakai pencarian LIFO. Kunci `LockManager` tidak dilepas saat
rollback ke savepoint karena LockManager belum memiliki referensi/subtransaksi;
kunci tetap dipegang owner transaksi sampai commit/rollback. Ini konservatif
dan aman, tetapi dapat menahan konkurensi lebih lama dibanding PostgreSQL.
Savepoint di luar transaksi memakai `IC2009` (`25P01`); `SAVEPOINT`/`RELEASE`
pada status `E` memakai `IC2011` (`25P02`); nama savepoint yang tidak ada
memakai kode baru `IC2012` dengan SQLSTATE PostgreSQL `3B001`. Sentinel
`txn.ErrSavepointNotFound` pada lapisan `internal/txn` tetap dipetakan ke
`IC3002` untuk kompatibilitas ADR-0046; hanya perintah SQL savepoint yang
memakai `IC2012`.

Batas write set memakai `txn.TransactionLimits{MaxWrites, MaxBytes}`.
`TxnStore.Apply` menghitung jumlah kunci unik dan estimasi byte
`len(key)+len(value)+40`, lalu memeriksa batas sebelum mutasi sehingga
pelanggaran tidak meninggalkan write set setengah terisi. Batas byte efektif
adalah minimum konfigurasi `txn-max-bytes` dan kapasitas batch engine
`MaxFlushBytes` yang diekspos melalui antarmuka opsional
`BatchCapProvider`; dengan demikian transaksi gagal pada pernyataan, bukan
saat commit atau saat engine menolak batch. Default SQL yang dipilih adalah
`MaxAge=1h`, `IdleTimeout=5m`, `MaxWrites=100000`, dan `MaxBytes=64MiB`.
Default idle 5 menit adalah penyimpangan disengaja dari PostgreSQL (yang
menonaktifkannya) sesuai keputusan maintainer pada RFC 0005; operator dapat
menonaktifkannya dengan `--idle-in-transaction-timeout=0`. CLI `start`
menyediakan `--max-txn-age`, `--idle-in-transaction-timeout`,
`--txn-max-writes`, dan `--txn-max-bytes`; nilai nol menonaktifkan batas
terkait dan nilai negatif ditolak `IC2004`.

Pemeriksaan lazy tetap ada di awal dan akhir pernyataan SQL/COPY. Pengawas
aktif di `internal/wire/pg` memakai `env.Go`, context cancel, dan
`sync.WaitGroup`; intervalnya seperempat batas terpendek dan dibatasi
10 ms–1 dtk. Pengawas hanya memanggil `Session.ExpireTransactionIfTimedOut`,
yang mengambil `Session.mu`, memeriksa `startedAt`/`lastActivity`,
me-rollback transaksi, melepas snapshot/kunci, dan menyimpan fatal error.
Error fatal dikirim sebagai `FATAL` pada pesan klien berikutnya; pengawas
tidak menulis socket secara langsung agar tidak bersaing dengan loop protokol.
`Session.mu` melindungi seluruh state transaksi dari pengawas. Penanda
`wireActive` mencegah pengawas membatalkan transaksi saat handler sedang
memproses pesan atau menulis respons; `lastActivity` diperbarui setelah
pernyataan dan saat penanda pesan selesai sehingga waktu eksekusi/respons
tidak dihitung sebagai idle. Pemeriksaan ulang `max_txn_age` setelah
pernyataan memastikan transaksi yang melewati umur selama eksekusi ditolak
sebelum hasil sukses dikirim.

Alternatif yang ditolak: (1) hanya pemeriksaan lazy tanpa pengawas, karena
klien diam tetap menahan kunci/snapshot; (2) pengawas menulis `FATAL` dan
menutup socket sendiri, karena balapan dengan `bufio.Writer` dan loop baca;
(3) melepas kunci per savepoint, karena membutuhkan refcount/subtransaksi
LockManager dan dapat melepas kunci yang masih diperlukan transaksi;
(4) memakai `IC3002/42P01` untuk savepoint SQL yang tidak ada, karena kurang
kompatibel dengan SQLSTATE `3B001` PostgreSQL. Tidak ada dependency baru,
tidak ada perubahan format on-disk, dan tidak ada perubahan protokol di luar
perintah/error/parameter yang sudah dirancang.

Bukti: `internal/sql/stage4_test.go` mencakup savepoint dasar/bersarang/LIFO,
status `E`→`T`, pemulihan SET/write set, `IC2012`, batas kunci/byte,
kapasitas batch, idle/max-age dengan jam palsu, pelepasan kunci, dan
konfigurasi negatif. `internal/wire/pg/transaction_test.go` mencakup alur
savepoint Simple Query, `ParameterStatus` rollback, pengawas idle dengan
`env.RealEnv` + jam virtual, `FATAL 25P03`, dan tidak ada goroutine bocor.
Uji `-race` untuk paket SQL/wire/errs/CLI lulus; `BenchmarkTxnStoreApply`
mencatat overhead akuntansi batas secara mikro. Parser savepoint dan seed
`FuzzParse` sudah ada; tidak ada parser/decoder baru. Pekerjaan ini belum
mencakup DDL transaksional, `SERIALIZABLE` SQL, atau integrasi
`internal/txn`/`mvcc.Store` ke penyimpanan on-disk. Lihat
[TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md),
[POSTGRES_PROTOCOL.md](POSTGRES_PROTOCOL.md),
[TESTING_QUALITY.md](TESTING_QUALITY.md), dan
[RFC 0005](rfcs/0005-sql-transactions.md).

## ADR-0054: DDL transaksional tahap 5

**Diterima.** DDL `CREATE`/`DROP TABLE` dan `CREATE`/`DROP INDEX` di dalam
transaksi SQL diperlakukan sebagai bagian dari write set transaksi, bukan
operasi katalog terpisah yang langsung ter-commit. `sessionTxn` menyimpan
`ddlState` (salinan `catalogState` hasil DDL), `ddlBaseVer`, `ddlKeys`, dan
`baseCatalog`. `stageTxnDDL` memakai mutator katalog murni yang sama dengan
`Catalog.ApplyDDL` (`applyCatalogStatement`), menjalankan
`collectIndexMaintenance` terhadap snapshot terbaru yang digabung dengan
write set transaksi, lalu menulis record katalog dan entri indeks ke
`TxnStore.Apply`. Tidak ada perubahan format on-disk: record katalog yang
sama dan kunci indeks yang sama masuk ke satu `kv.Batch`/WAL bersama DML.

Kunci katalog `0x03 'c'` dan kunci tabel target/induk FK diakuisisi dengan
owner transaksi lewat `writeLocks`, sehingga kunci tersebut bertahan sampai
commit/rollback. Urutan kunci tetap katalog eksklusif lalu tabel eksklusif
terurut; inversi terhadap kunci shared DML dalam transaksi yang sama
diserahkan ke deteksi deadlock yang sudah ada. State katalog shared tidak
dimutasi sebelum commit. `openTxnStatementView` memasang overlay
`ddlState` ke catalog view pernyataan berikutnya, termasuk pada
`READ COMMITTED` yang membuka snapshot baru; `REPEATABLE READ` tetap memakai
snapshot data lama tetapi DDL memindai state terbaru + write set karena
kunci tabel eksklusif membuat target stabil.

Saat commit, `commitWithLocksExempt` melewati validasi `readSeq` untuk
`ddlKeys` (kunci katalog dan pemeliharaan indeks). Pengecualian ini aman
karena kunci tersebut dilindungi kunci katalog/tabel eksklusif dan
pemeliharaan indeks dipindai dari state terbaru; kunci DML biasa tetap
divalidasi. Setelah `commitWithLocks` berhasil,
`Catalog.installTxnState` memasang state katalog baru sebelum
`finishSessionTxn` melepas kunci. Bila commit gagal, state privat dibuang
dan katalog shared tetap pada versi lama. Savepoint menyimpan pointer
state katalog immutable dan salinan `ddlKeys`; `ROLLBACK TO` memulihkan
write set, katalog overlay, dan pengecualian kunci ke titik savepoint.

Jalur DDL implisit tahap 3 (`ddlStmt`/`ddlApplied`/`protectDDL`) dihapus.
Simple Query multi-pernyataan dan Extended pipeline kini mengizinkan
DDL+DML dalam satu transaksi implisit yang atomik; DDL autocommit di luar
transaksi tetap memakai `Catalog.ApplyDDL`. Describe protokol memakai
overlay katalog transaksi agar Parse/Bind Extended dapat mendeskripsikan
objek yang baru dibuat dalam transaksi sama.

Alternatif yang ditolak: (1) menunda DDL sampai commit seperti tahap 3,
karena DML setelah DDL dalam transaksi yang sama tidak dapat melihat skema
baru dan alat migrasi tetap terbatas; (2) memutasi `Catalog.state` sebelum
commit, karena rollback tidak dapat mengembalikan katalog shared;
(3) melepas/mereferensikan kunci DDL per savepoint, karena LockManager belum
memiliki subtransaksi/refcount; savepoint tetap mempertahankan seluruh
kunci sampai transaksi selesai. Uji mencakup commit/rollback, DDL+DML,
backfill indeks, savepoint, kegagalan, reopen, RR, batas byte, Describe,
wire, `-race`, dan crash SIGKILL setelah batch DDL+DML. Lihat
[RFC 0005](rfcs/0005-sql-transactions.md),
[TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md),
[POSTGRES_PROTOCOL.md](POSTGRES_PROTOCOL.md), dan
[TESTING_QUALITY.md](TESTING_QUALITY.md).

## ADR-0055: SSI SQL native untuk `SERIALIZABLE` tahap 6

**Diterima.** `SERIALIZABLE` SQL diaktifkan dengan graf *Serializable Snapshot Isolation* native pada lapisan SQL, bukan dengan menjalankan `txn.Manager` produksi. `txn.Manager` tetap menjadi implementasi referensi yang terikat `mvcc.Store` in-memory; jalur SQL produksi memakai `TxnStore`, `committer`, `LockManager`, dan batch `kv.DB` yang sudah durable. Menyatukan keduanya akan membuat dua sumber kebenaran dan membutuhkan refactor commit yang lebih besar.

Read set dikumpulkan melalui satu titik masuk, yaitu `TxnStore`: `Get` mencatat kunci snapshot yang dibaca (termasuk kunci tidak ditemukan), dan `ScanPrefix`/`ScanRange` mencatat rentang predikat. Pembacaan dari write set lokal tidak dicatat. `sessionTxn` memiliki `ssiReadSet`; transaksi Serializable memakai snapshot tetap seperti Repeatable Read. Savepoint menyimpan dan memulihkan salinan read set sehingga `ROLLBACK TO SAVEPOINT` juga membatalkan dependensi yang berasal dari pembacaan setelah savepoint.

Graf SSI disimpan di `committer` dan dilindungi `committer.mu`, sehingga pemeriksaan siklus, validasi konflik, apply batch, dan pencatatan record SSI berada dalam urutan kunci yang sama dengan commit SQL. Algoritma `readsKey`, overlap, tepi rw/wr/ww, DFS siklus, dan pruning diport dari `internal/txn/ssi.go` dengan `mvcc.Timestamp` diganti `uint64` commit seq engine. Commit seq asli baru diketahui setelah `ApplySeq`; untuk pemeriksaan sebelum apply, kandidat transaksi tulis memakai seq sentinel maksimum. Nilai ini ekuivalen dengan seq baru yang monoton lebih besar dari seluruh seq lama untuk semua predikat tepi. Setelah apply, record immutable memakai seq asli. Transaksi read-only memakai commit seq 0 dan tetap divalidasi karena anomali read-only dapat membentuk siklus.

Keputusan cakupan: record write-only ditambahkan untuk seluruh transaksi SQL yang commit, termasuk Read Committed/Repeatable Read. Read set hanya dikumpulkan untuk transaksi Serializable, tetapi write set semua isolasi dicatat di graf. Dengan demikian pembaca Serializable dapat mendeteksi dependensi rw terhadap penulis RC/RR tanpa mengubah perilaku isolasi penulis tersebut. Ini sedikit memperbesar graf; pruning berbasis transaksi aktif dan reset saat tidak ada transaksi aktif menjaga memori tetap terbatas.

Error siklus membungkus `txn.ErrSerializationFailure` dan dipetakan ke `IC2001` (`40001`) yang sudah dipakai jalur konflik SQL. Tidak ada perubahan format on-disk, WAL, manifest, dependency, atau protokol wire; SQLSTATE sudah benar. Record SSI bersifat advisory di memori dan hilang saat restart, sama seperti tabel commit terbaru.

Bukti: `internal/sql/stage6_ssi_test.go` mencakup write skew dua urutan commit, anomali read-only, read-only tanpa tulis, pemulihan read set savepoint, unit graf, dan konkurensi increment dengan `-race`; `internal/wire/pg/transaction_test.go` mencakup penerimaan `BEGIN ... SERIALIZABLE`. Uji `internal/txn` yang sudah ada tetap menjadi referensi algoritma. Lihat [RFC 0005](rfcs/0005-sql-transactions.md), [TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md), [POSTGRES_PROTOCOL.md](POSTGRES_PROTOCOL.md), dan [TESTING_QUALITY.md](TESTING_QUALITY.md).

## ADR-0056: Katalog virtual dan rewrite meta-command `psql`

**Diterima.** Kompatibilitas `psql` untuk `\d`/`\d+`, `\dt`, `\di`, `\l`,
`\du`, `\dn`, `\db`, dan daftar objek lain dipertahankan sebagai rewrite
query terukur di `internal/wire/pg`, bukan implementasi katalog PostgreSQL
internal. Sumber data tetap katalog SQL nyata; `Session` mengekspos tiga tabel
virtual baca-saja tambahan, `pg_catalog.pg_indexes` (bentuk standar:
`schemaname, tablename, indexname, tablespace, indexdef`),
`pg_catalog.icoria_index_detail` (kolom metadata yang dibutuhkan query
penjelasan `psql`: primary key, constraint `UNIQUE`, dan indeks sekunder), dan
`pg_catalog.icoria_constraint_detail` (`schemaname, tablename, conname,
contype, condef, onschema, ontable`) untuk constraint `CHECK` dan foreign key
beserta referensi balik. Baris primary key, `UNIQUE`, `CHECK`, dan foreign key
disintesiskan dari katalog tabel dengan nama default PostgreSQL
(`<tabel>_pkey`, `<tabel>_<kolom>_key`, `<tabel>_check`,
`<tabel>_<kolom>_fkey`) bila constraint tidak menyimpan nama; indeksdef memakai
format `CREATE [UNIQUE] INDEX ... ON schema.tabel USING btree (...)`. Query
trigger `psql` ditulis ulang menjadi hasil kosong karena IcoriaDB belum
memiliki trigger; `relhastriggers` dilaporkan aktif agar `psql` menjalankan
query foreign key.

Keputusan cakupan: objek yang belum didukung (sequence, view, fungsi, tipe,
bahasa, operator, trigger) ditulis ulang menjadi hasil kosong berkolom sesuai
harapan `psql` supaya meta-command tidak gagal, bukan dipalsukan seolah ada.
Kata kunci tabel virtual khusus memakai prefix `icoria_` sesuai aturan
kompatibilitas. Tidak ada perubahan format on-disk, cara kerja transaksi, atau
protokol wire.

Alternatif yang ditolak: (1) menambahkan parser/subquery/fungsi katalog
PostgreSQL lengkap ke SQL engine, karena pekerjaan jauh lebih besar dan
tidak diperlukan untuk perintah meta yang ditargetkan; (2) mengembalikan
baris palsu untuk objek yang tidak ada, karena menyesatkan pengguna;
(3) membiarkan query asli gagal, karena membuat `psql` tidak dapat dipakai
untuk inspeksi dasar. Uji: `TestRewritePSQLTableList_variasiRelkind`,
`TestQuery_psqlMetaDescriptions`, `TestQuery_psqlMetaCatalogLuas`,
`TestQuery_psqlMetaConstraints`, dan `TestRewritePSQLQuery_constraint`, serta
verifikasi manual psql 15.20. Lihat [POSTGRES_PROTOCOL.md](POSTGRES_PROTOCOL.md),
[SYSTEM_CATALOG.md](SYSTEM_CATALOG.md), dan
[CLIENT_COMPATIBILITY.md](CLIENT_COMPATIBILITY.md).
