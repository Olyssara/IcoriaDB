# Pengujian dan Kualitas

Database dinilai dari data yang tidak hilang. Pengujian adalah fitur utama, bukan tambahan.

## Piramida pengujian

| Lapisan | Alat | Cakupan |
|---|---|---|
| Unit | `go test -race` | Semua paket |
| Properti | `testing/quick`, rapid | Encoding key, MVCC, skiplist |
| Fuzz | Go native fuzz | Parser SQL, decoder protokol, blok SSTable, WAL, format kripto |
| Model-based | Bandingkan engine dengan map referensi | Operasi acak get/put/scan/snapshot |
| Crash | Loop `kill -9` + verifikasi | WAL, flush, compaction, manifest |
| Fault injection | `internal/vfs` | fsync gagal, torn write, bit-flip, disk penuh, rename gagal |
| Simulasi deterministik | Waktu dan jaringan tersimulasi | Raft, replikasi, transaksi terdistribusi |
| Isolasi | Checker bergaya Elle/Jepsen | Anomali SI/SSI |
| Kompatibilitas | sqllogictest, driver real, ORM | PG dan MySQL |
| Beban | sysbench, pgbench, YCSB, TPC-C/H (subset) | Performa dan stabilitas |
| Soak | 72 jam beban campuran | Kebocoran memori/goroutine, stall |
| Kripto | KAT/ACVP, interop OpenSSL, tamper | Lihat PQC.md |
| Enkripsi at-rest | Uji penanda (canary) memindai semua file mentah, entropi, tamper, nonce | Lihat ENCRYPTION.md bagian 10 |
| Keamanan | `govulncheck`, SAST, fuzz protokol, pen-test | Rilis |

## Sqllogictest dasar

`internal/sql/sqllogictest_test.go` menjalankan fixture `.slt` di
`internal/sql/testdata/sqllogictest/{postgres,mysql}` terhadap
`Session.ExecuteSQL` + KV memori, dengan dukungan `statement ok`/`error`,
`query` (tipe `I`/`R`/`T`, `nosort`/`rowsort`/`valuesort`), `query error`,
pelaporan baris mismatch, dan normalisasi `NULL`/bool/numerik. Cakupan direktif
dan batasannya ada di [SQLLOGICTEST.md](SQLLOGICTEST.md).

## Fuzz parser SQL

`FuzzParse` di `internal/sql/parser_test.go` mem-parse input acak pada kedua
dialek (PostgreSQL dan MySQL) dengan validasi berikut:

- kegagalan harus berupa `*ParseError` dengan pesan dan posisi baris/kolom/offset
  yang valid di dalam sumber;
- hasil sukses harus berupa AST yang utuh: tidak ada node `nil`, operator,
  tipe join, constraint, `PREPARE` body, dan daftar item/kolom/nilai sesuai
  bentuk yang didukung;
- parse harus deterministik (dua kali parse menghasilkan AST identik);
- pada dialek PostgreSQL setiap ekspresi harus melewati roundtrip `formatExpr`
  (dan `formatTypeName`) menjadi SQL yang dapat diparse ulang menjadi AST sama,
  termasuk identifier/tipe terkutip dan kata kunci. Invarian ini ditemukan oleh
  fuzzing saat `formatExpr` merender identifier terkutip tanpa kutip, yang akan
  merusak pemuatan ulang `DEFAULT`/`CHECK` dari katalog.

`TestParser_invariantAST` menjalankan pemeriksaan yang sama untuk kasus dasar,
termasuk input kosong, komentar, dan SQL rusak. Input dibatasi 4 KiB agar fuzz
tetap cepat; kegagalan yang ditemukan disimpan sebagai corpus regresi di
`testdata/fuzz/` sesuai [AGENTS.md](../AGENTS.md).

## Checker isolasi

`internal/txn/isolation.go` menyediakan `CheckHistory(events, level)` untuk
memeriksa history transaksi (`begin`/`read`/`write`/`scan`/`commit`/`abort`)
terhadap aturan `ReadCommitted`, `RepeatableRead`, dan `Serializable`.
Checker mendeteksi dirty read, non-repeatable read, phantom read, read skew,
pelanggaran first-committer-wins, dan siklus ketergantungan serialisasi
(write skew/anomali read-only) untuk `Serializable`, serta anomali history
tidak valid. Uji `TestTxn_randomHistorySesuaiLevelIsolasi` menghasilkan history
acak deterministik ber-seed dengan beberapa transaksi aktif, tulisan lokal,
rollback/konflik, dan GC berkala, lalu memastikan tidak ada anomali pada ketiga
level. Rincian ada di [TRANSACTIONS_MVCC.md](TRANSACTIONS_MVCC.md).

## Batas transaksi

`internal/txn/limits_test.go` menguji `TransactionLimits` secara deterministik
dengan `env.Sim`: validasi/nilai default batas, penolakan `Set`/`Delete` yang
melampaui `MaxWrites`/`MaxBytes` tanpa mengubah buffer, pemulihan kuota lewat
savepoint/rollback, serta kedaluwarsa `MaxAge` pada seluruh operasi transaksi
dan commit (termasuk transaksi `Serializable`) yang meng-abort transaksi dan
melepas kunci, pin GC, serta registry SSI. `internal/sql/lock_test.go` menguji
pemetaan transaksi kedaluwarsa pada `SELECT ... FOR UPDATE` ke `IC2008`.

## Savepoint dan batas transaksi SQL

RFC 0005 tahap 4 diuji di `internal/sql/stage4_test.go` dan
`internal/wire/pg/transaction_test.go`:

- Savepoint dasar, bersarang, nama ganda LIFO, `RELEASE` membuang savepoint
  setelahnya, `ROLLBACK TO` memulihkan write set dan pengaturan sesi, status
  `E`→`T`, penolakan DDL implisit setelah savepoint, serta penolakan di luar
  transaksi (`IC2009`/`25P01`) dan pada status `E` (`IC2011`/`25P02`).
- Savepoint tidak dikenal mengembalikan `IC2012`/`3B001`; rollback savepoint
  mengembalikan kuota `MaxWrites`/`MaxBytes` sehingga tulisan setelah rollback
  dapat kembali masuk dalam batas.
- `TxnStore.Apply` menolak `MaxWrites`/`MaxBytes` sebelum mutasi, kapasitas
  batch engine (`BatchCapProvider`) menjadi batas byte efektif, dan konfigurasi
  negatif ditolak `IC2004`.
- Jam palsu menguji idle timeout (`IC4003`/`25P03`) dan `max_txn_age`
  (`IC2005`/`25006`), termasuk pelepasan kunci untuk sesi kedua, fatal error
  yang dikonsumsi sekali, dan aktivitas pernyataan yang tidak dihitung sebagai
  idle.
- Uji wire menjalankan savepoint lewat Simple Query dan memverifikasi
  `CommandComplete`, `ReadyForQuery`, `ParameterStatus` hasil rollback SET,
  serta `FATAL 25P03` dari pengawas aktif. Pengawas memakai `env.Go` dan
  `WaitGroup`; `RealEnv.WaitTimeout` memastikan tidak ada goroutine bocor.

Parser savepoint tidak menambah bentuk sintaks baru pada tahap ini karena
AST/parser dan seed `FuzzParse` sudah ada sejak tahap parser; perubahan
eksekusi tidak memerlukan fuzz decoder baru.

## DDL transaksional

Tahap 5 RFC 0005 diuji di `internal/sql/stage5_test.go`,
`internal/sql/crash_stage5_test.go`, dan
`internal/wire/pg/transaction_test.go`:

- `CREATE`/`DROP TABLE` dan `CREATE`/`DROP INDEX` commit/rollback dalam
  transaksi eksplisit, termasuk visibilitas sesi kedua dan reopen KV.
- DDL+DML dalam kedua urutan; backfill indeks memuat baris yang ditulis
  transaksi; DML setelah DDL memakai overlay katalog.
- Savepoint mengembalikan katalog, write set, dan status transaksi ke titik
  yang benar.
- DDL duplikat/gagal menandai transaksi `E`, tidak menaikkan versi katalog
  setelah rollback, dan tidak meninggalkan objek.
- `REPEATABLE READ` dengan DML lalu DDL, batas `MaxBytes`, dan Describe
  objek staged.
- Uji crash Linux menjalankan subprocess test binary, commit batch
  DDL+DML+indeks, membunuh dengan SIGKILL, menghapus LOCK yatim, reopen
  `kv.DB`, lalu memeriksa baris dan katalog/indeks tetap ada. Batch katalog
  memakai jalur WAL yang sama dengan DML; crash test engine yang ada tetap
  menjadi jaminan atomisitas WAL tingkat rendah.
- Uji wire memperbarui skenario Simple Query multi-pernyataan dan Extended
  pipeline dari penolakan `0A000` menjadi commit atomik.

## SSI `SERIALIZABLE`

Tahap 6 RFC 0005 diuji di `internal/sql/stage6_ssi_test.go` dan
`internal/wire/pg/transaction_test.go`:

- Write skew dua sesi dengan dua urutan commit; transaksi kedua gagal
  `IC2001`/`40001` dan rollback.
- Anomali read-only dengan dua penulis; transaksi read-only gagal saat
  `COMMIT`, bukan saat `SELECT`.
- Transaksi Serializable read-only tanpa tulis dan `SELECT 1` berhasil.
- Savepoint mengosongkan/memulihkan read set SSI.
- Unit graf memastikan siklus dua arah terdeteksi dan pasangan tanpa overlap
  tidak salah.
- Empat sesi konkurensi melakukan increment Serializable dengan retry
  `IC2001`; dijalankan dalam paket `-race`.
- Wire test memastikan `BEGIN ... SERIALIZABLE` dan `COMMIT` diterima.

## COPY SQL dan protokol PostgreSQL

`internal/sql/parser_test.go` mencakup parsing `COPY` modern/legacy, arah
table/query, default opsi, penolakan input rusak, serta invarian AST/fuzz
`FuzzParse`. `internal/sql/copy_test.go` menguji `DescribeCopy`,
`CopyFrom`/`CopyTo`, validasi opsi dan error, COPY text/CSV/binary lintas
tipe (NULL, escape/quote, header, bytea, numeric biner, timestamp, UUID,
default kolom), atomisitas kegagalan batching/constraint, batas 64 MiB, serta
`FuzzCopyData` untuk parser data dan decoder nilai text/CSV/binary.
`internal/wire/pg/copy_test.go` menguji alur COPY IN/OUT lewat `pipePair`
untuk ketiga format, `CopyFail`, data rusak, pesan tak terduga fatal, batas
64 MiB, multi-statement/pipelining, penolakan COPY Extended, serialisasi dan
codec pesan (`EncodeCopyData`/`EncodeCopyDone`/`EncodeCopyFail`,
`DecodeCopy*`, chunking `writeCopyData`), serta perluasan `FuzzQueryDecoder`
untuk payload CopyData/CopyFail/CopyDone.

## Kunci, penjaga, dan commit SQL

Tahap 2 RFC 0005 diuji di `internal/sql/stage2_test.go`:

- `TestWriteLocks_*` memakai pembungkus `KVStore` yang memblokir scan sampai
  snapshot terbuka untuk menyisipkan commit lain sebelum kunci baris diambil.
  `READ COMMITTED` harus mengulang dengan snapshot baru lalu sukses,
  `REPEATABLE READ` gagal `IC2001` tanpa membocorkan kunci. Deadlock
  `LockManager` menjadi `IC2002`, dan DDL menunggu kunci tabel shared,
  kunci tabel FK, serta kunci katalog exclusive.
- `TestStage2_*` menjalankan penulis konkuren untuk indeks unik, update vs
  insert, induk FK vs insert anak, dan banyak insert anak shared ke induk yang
  sama; tepat satu pihak yang menang pada kasus konflik dan semua insert anak
  sukses.
- `TestRowIDAllocator_*` memeriksa blok durabel 256 ID, celah setelah restart,
  konkurensi ID unik, serta error tabel nol/korup/habis/gagal tulis/context.
- `TestSelectLock_tableSharedMenghalangiExclusive` memeriksa kunci tabel shared
  dari `SELECT ... FOR UPDATE` terhadap kunci exclusive.
- `TestStage2_diferensialHistoryDenganTxnManager` menghasilkan jadwal acak
  ber-seed untuk `internal/txn` di atas `mvcc.Store` dan jalur commit SQL di
  atas `KVStore`, memeriksa keduanya dengan `txn.CheckHistory`, lalu
  membandingkan history-nya.

`specs/TxnCommit.tla` (konfigurasi `specs/TxnCommit.cfg`) dimodelkan untuk
`LockManager` → `commitMu` → pencatatan tabel commit terbaru; TLC memeriksa
invarian atomisitas write set, batas `seq`, penolakan konflik tanpa tulisan,
pencatatan sebelum ack, no-write-conflict, tidak ada ack setelah append ambigu,
dan pelepasan `commitMu` saat gagal. Jalankan dengan `tla2tools.jar`:

```sh
java -cp tla2tools.jar tlc2.TLC -config specs/TxnCommit.cfg specs/TxnCommit.tla
```

## Transaksi SQL tahap 3

Tahap 3 RFC 0005 diuji di `internal/sql/transaction_test.go` dan
`internal/wire/pg/transaction_test.go`, dengan seed sintaks transaksi
ditambahkan ke `FuzzParse` (`internal/sql/parser_test.go`):

- `TestTransaction_*` menguji parser level isolasi/`READ ONLY`/`READ WRITE`,
  `BEGIN`/`START TRANSACTION`/`COMMIT`/`ROLLBACK`, peringatan status, status
  `E` dan `25P02`/`IC2011`, `READ COMMITTED` vs `REPEATABLE READ` beserta
  konflik `IC2001`, kunci baris dan `SELECT ... FOR UPDATE/SHARE NOWAIT`,
  `SET` yang dibatalkan rollback, DDL eksplisit ditolak `0A000`, DDL implisit
  ditunda sampai commit, `COPY FROM` dalam transaksi dan read-only, serta API
  `BeginImplicit`/`FinishImplicit`/`AbortImplicit` untuk commit, rollback,
  dan status gagal.
- `TestQuery_transaksi*` menguji alur protokol in-memory: `ReadyForQuery`
  `I`/`T`/`E`, `NoticeResponse` `25001`/`25P01` pada Simple dan Extended,
  status `E` termasuk portal selesai yang ditolak `25P02` dan `COMMIT` yang
  menjadi `ROLLBACK`, Simple Query multi-pernyataan atomik (DML gagal dan DDL
  `0A000`), Extended Query implisit sampai `Sync` yang commit/rollback dan DDL
  tunggal yang ditunda, transaksi eksplisit lewat Extended, penutupan portal
  saat transaksi selesai dengan prepared statement tetap ada, `SET` yang
  dipulihkan rollback beserta `ParameterStatus`, `COPY FROM` yang di-rollback,
  serta rollback saat `Terminate` dan EOF.
- Kegagalan DDL di dalam transaksi implisit diuji agar tidak meninggalkan
  tabel atau data parsial; DDL satu pernyataan tetap berhasil setelah `Sync`
  meng-commit transaksi implisit.

## Gerbang CI (wajib lulus)

1. `go vet`, `staticcheck`, `golangci-lint`
2. Unit + `-race` (Linux amd64/arm64)
3. Fuzz singkat (30 dtk per target)
4. `make crash-test` menjalankan subprocess `SIGKILL` setelah commit ter-ack; memverifikasi WAL replay, flush/manifest, dan compaction. Jumlah pengulangan dapat dinaikkan dengan `CRASH_ITERATIONS=N`.
5. Regresi benchmark < 5%
6. Cakupan kode minimal: 80% paket inti, 90% `wal/sstable/mvcc/crypto`
7. Build reproducible + SBOM

## Nightly

Fuzz panjang, `make crash-test CRASH_ITERATIONS=10000`, simulasi deterministik dengan seed acak (seed gagal disimpan sebagai regresi), soak test.

## Kriteria rilis

- Nol bug korupsi/kehilangan data yang diketahui.
- Seluruh crash dan chaos suite lulus pada 3 kali berturut-turut.
- Matriks kompatibilitas driver hijau.
- Audit keamanan eksternal untuk kripto, auth, dan parser protokol (sebelum 1.0).

## Penanganan bug

Setiap bug korupsi/durabilitas wajib disertai test regresi deterministik sebelum diperbaiki, dan dianalisis akar masalahnya di `docs/postmortems/`.

## Protokol PostgreSQL dan SCRAM

`internal/auth` dan `internal/wire/pg` menguji handshake PostgreSQL v3:
vektor uji RFC 7677 untuk SCRAM-SHA-256, roundtrip SCRAM-SHA-256 dan
SCRAM-SHA-256-PLUS (channel binding `tls-server-end-point`), username escape,
pengguna tak dikenal dengan verifier tiruan, password/nonce/server-signature
salah, penolakan downgrade `y` dan atribut wajib tak dikenal, serta validasi
kredensial/iterasi/salt. `internal/wire/pg` menguji framing StartupMessage
3.0 dan batas panjang/jumlah parameter, SSLRequest menjawab `N`/`S` (hook TLS
tiruan), GSSENCRequest, CancelRequest, ErrorResponse FATAL tanpa detail
internal, urutan negosiasi berlebih, pesan klien salah, dan koneksi yang
ditutup di tengah autentikasi. Fuzz target ditambahkan:
`FuzzAuth_scramServer` (pemroses pesan SCRAM tidak panic dan hanya menerima
pesan valid), `FuzzWireDecoder` (decoder startup/message/SASL tidak panic
dan error selalu `IC4001`), serta `FuzzQueryDecoder` (decoder Simple/Extended
Query/COPY tidak panic dengan error `IC4001` dan roundtrip numeric biner
stabil dengan error `IC3010`). Lapisan query diuji lewat koneksi in-memory
`pipePair`: startup `ParameterStatus`/`BackendKeyData`/`ReadyForQuery`, Simple
Query multi-statement dan tipe/NULL/query kosong/pemulihan error, `PREPARE`/
`EXECUTE`/`DEALLOCATE`, Extended Query Parse/Bind/Describe/Execute/Close/
Sync/Flush, format teks/biner seluruh tipe, `MaxRows`/`PortalSuspended`/
resume, DML `RETURNING` dan `NoData`, DDL fallback, error skip sampai `Sync`,
pipelining, `SHOW`/`SET` pada Simple dan Extended Query, transaksi SQL
(`BEGIN`/`COMMIT`/`ROLLBACK`, status `ReadyForQuery`, `NoticeResponse`,
transaksi implisit atomik, rollback koneksi putus), Terminate, validasi argumen `Serve`, payload decoder rusak,
serta COPY IN/OUT text/CSV/binary dan batas/error terkait. Metadata hasil
(`Describe`, `DescribeWithParameterTypes`, `InferParameterTypes`,
`Session.Describe`) diuji di `internal/sql/describe_test.go`. Rewrite katalog
`psql` diuji lewat `TestRewritePSQLTableList_variasiRelkind` (klasifikasi
relkind) dan `TestQuery_psqlMetaCatalogLuas` (daftar relasi/indeks, detail
primary key/UNIQUE/indeks sekunder, schema, role, tablespace, dan
`pg_catalog.pg_indexes`) serta `TestQuery_psqlMetaConstraints` dan
`TestRewritePSQLQuery_constraint` (CHECK, foreign key lokal/referensi balik,
nama default PostgreSQL, trigger kosong, dan fallback query tanpa tabel),
ditambah verifikasi manual psql 15.20. Rincian
protokol ada di [POSTGRES_PROTOCOL.md](POSTGRES_PROTOCOL.md).

## Pemetaan SQLSTATE

`internal/errs/errs_test.go` memverifikasi katalog `ICxxxx` termasuk kode
internal umum `IC1000` (`XX000`) dan fallback kode tak dikenal.
`internal/sql/errors_test.go` menguji `NormalizeError`/
`NormalizeErrorWithSource` secara table-driven untuk seluruh sentinel
`internal/txn`, `kv`, `mvcc`, `context.Canceled`/`DeadlineExceeded`, serta
`*sql.ParseError`: kode/SQLSTATE, posisi karakter 1-based dengan sumber UTF-8
multibyte dan fallback offset byte, `Hint`, preservasi kode `*errs.Error`
langsung/terbungkus maupun kode rinci dalam rantai error `kv`, fallback
`IC1000` yang tidak membocorkan pesan/cause, dan normalisasi entry point
`Session` (`ExecuteSQL` pada context batal, kegagalan store, dan parse error).
`internal/wire/pg/protocol_test.go` menguji field `H`/`P` pada
`ErrorResponse`, tidak adanya field `D`/detail internal, serta pemetaan
`WriteQueryError` untuk context, konflik tulis/serialisasi, deadlock, kunci,
transaksi kedaluwarsa/tertutup/terlalu besar, store tertutup, write stall,
dan error tak dikenal. `internal/wire/pg/query_test.go` menguji pemetaan
SQLSTATE end-to-end lewat koneksi in-memory untuk parse (`42601` dengan `P`/`H`
termasuk UTF-8 multibyte pada Simple dan Extended Query), tabel/kolom tidak
ada (`42P01`/`42703`), pelanggaran constraint (`23505`), pembagian nol
(`22012`), cast tidak valid (`22P02`), overflow (`22003`), fitur belum
didukung (`0A000`), serta store tertutup (`08006`) dengan pemulihan koneksi
setelah seluruh error. Rincian ada di
[POSTGRES_PROTOCOL.md](POSTGRES_PROTOCOL.md).
