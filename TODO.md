# TODO IcoriaDB

Legenda: `[x]` selesai, `[ ]` belum. Centang hanya jika **Definition of Done** di [AGENTS.md](AGENTS.md) terpenuhi. Urutan fase di [docs/ROADMAP.md](docs/ROADMAP.md).

## Fase 0: Fondasi

- [x] Dokumen perencanaan lengkap (README, AGENTS, docs/)
- [x] `go.mod` (`github.com/Olyssara/IcoriaDB`, Go 1.24+) dan stub `cmd/icoriadb`
- [ ] Push awal ke <https://github.com/Olyssara/IcoriaDB> dan aktifkan branch protection ([GIT_WORKFLOW](docs/GIT_WORKFLOW.md))
- [ ] Struktur direktori sesuai AGENTS.md
- [x] Makefile (build, test, fuzz, crash-test, bench, compat)
- [x] Kerangka CI (lint, vet, `-race`, govulncheck, fuzz singkat, CodeQL, gitleaks, cek commit)
- [ ] Verifikasi CI hijau pada push pertama (perbaiki langkah yang gagal)
- [x] Template PR/issue, CODEOWNERS, Dependabot, git hooks
- [ ] Aktifkan: private vulnerability reporting, secret scanning + push protection, CodeQL, signed commits, auto-delete branch
- [ ] Workflow rilis lengkap (SBOM, provenance, tanda tangan hybrid, image ghcr.io)
- [x] `internal/vfs`: abstraksi filesystem + fault injection (torn write, fsync gagal, bit-flip, disk penuh)
- [x] Logging terstruktur dan paket error standar
- [x] `internal/env`: abstraksi clock/rand/net + `env.Go`, SimEnv/RealEnv, Buggify

## Dokumentasi tambahan

- [x] ON_DISK_FORMAT, DATA_ENCODING, LIMITS, ERRORS, QUERY_PLANNER
- [x] QUICKSTART, SQL_REFERENCE, MIGRATION, TROUBLESHOOTING, RUNBOOK, TUNING, EMBEDDED_API
- [x] CONTRIBUTING, CODE_OF_CONDUCT, GOVERNANCE, LICENSE (placeholder), CHANGELOG, VERSIONING, GLOSSARY
- [x] EXTENSIONS, MULTI_TENANCY, COMPLIANCE, SLO, THREAT_MODEL, GIT_WORKFLOW
- [x] CONFIG_REFERENCE, CLI_REFERENCE, SYSTEM_CATALOG, ADMIN_API, CLIENT_COMPATIBILITY, SQL_DIALECT_DIFFERENCES
- [x] DEVELOPMENT, CONCURRENCY_MODEL, FORMAL_SPECS, SIMULATION_TESTING
- [x] KEY_MANAGEMENT, AUDIT_LOG, PQC_MIGRATION, SECURITY_HARDENING, SUPPLY_CHAIN, PRIVACY, ENCRYPTION
- [x] RELEASE_PROCESS, CAPACITY_PLANNING, DISASTER_RECOVERY, DATA_LIFECYCLE, APPLICATION_GUIDE
- [x] FAQ, VISION, SUPPORT, template RFC dan postmortem, `docs/README.md`, ringkasan Inggris `docs/en/`
- [ ] Tinjau konsistensi antar-dokumen setelah prototipe Fase 1 (format, batas, error)
- [ ] Terjemahan Inggris penuh (saat ini ringkasan: README, QUICKSTART, SECURITY_OVERVIEW)
- [ ] Spesifikasi `specs/` (TLA+): `WalDurability.tla` ditulis; validasi TLC/config pending, lalu versi set/compaction dan rotasi kunci
- [ ] OpenAPI `api/openapi.yaml` untuk Admin API
- [ ] `internal/env` + `internal/vfs` (abstraksi untuk simulasi) sebelum kode engine — **dasarnya sudah ada** (env.go, vfs.go); scheduler kooperatif DST dan sisa fault jaringan menyusul
- [ ] Profil AppArmor/SELinux contoh di `deploy/`
- [ ] Aktifkan GitHub Discussions untuk dukungan komunitas
- [ ] `docs/rfcs/` + template RFC
- [ ] Tinjauan threat model oleh pihak ketiga

## Fase 1: Engine inti

- [x] Antarmuka `Engine` (Get, Batch, Apply, Iterator, Snapshot, Checkpoint) dan paket publik `kv/` ([EMBEDDED_API](docs/EMBEDDED_API.md)) — `internal/engine/engine.go` (commit WAL-fsync-dahulu, Get memtable+SST L0 dengan tombstone menutup, snapshot rotasi+pin versi, Close flush sisa, recovery replay WAL) + `kv/` (sentinel ErrNotFound/ErrClosed/ErrLocked/ErrCorruption/ErrIO, LOCK satu-proses, Batch, Snapshot.Get/Iterator bounds + SeekGE; checkpoint menyusul Fase 2)
- [x] Encoding key order-preserving (`internal/codec`: int, uint, float, bool, bytes; varint LEB128 + zigzag) — NUMERIC/DATE/TIMESTAMP/dst. menyusul saat SQL butuh
- [x] WAL: format record (blok 32 KB, FULL/FIRST/MIDDLE/LAST/PADDING, CRC32C), rotasi segmen, group commit leader–follower, `Options.StartSeq` lanjut pasca-recovery (`internal/wal`, `internal/crc32c`)
- [x] WAL recovery: potong ekor rusak (TornBytes dilaporkan), korupsi tengah = error IC1001; fuzz decoder record logis
- [x] Memtable skiplist berbasis arena (`internal/memtable`: slab node tanpa pointer, arena chunk key/value, trailer ^ts → versi terbaru dulu; model-based test, race test konkurensi, benchmark 1.4 µs/insert sequential)
- [x] Format SSTable: data block (prefix-compressed + restart point, CRC32C per blok), index block, properties (`icoria.entries`, `icoria.raw_size`), metaindex, footer 64 B (`internal/sstable`; header/footer tervalidasi, iterasi + Seek + Get, fuzz decoder blok & footer) — filter & kompresi menyusul
- [x] Bloom filter (blocked): baris 64 B, 10 bit/key, 7 probe, hash FNV-1a+splitmix64; payload `icoria.filter` lewat metaindex, Get menyaring sebelum baca blok (`internal/sstable/bloom.go`; fuzz decoder filter) — opsi Ribbon menyusul
- [x] Manifest + version set + edit atomik (`internal/manifest`: VersionEdit tag 1–12, log gaya WAL, CURRENT atomik via rename+fsync, checkpoint saat >64 MB dan saat start, versi COW immutable; `refactor(wal)` ekstrak framing record fisik ke `RecordWriter`/`RecordReader` dipakai bersama)
- [x] Flush memtable → SSTable L0 (`internal/engine`: VersionSet ber-refcount + sweep file yatim, FlushSSTable kunci internal user_key‖^ts‖kind, SHA-384 file; uji recovery end-to-end WAL→memtable→flush→crash→replay == model referensi) — kontrak apply last-write-wins per kunci dalam satu batch tercatat di uji
- [x] Iterator gabungan (merge) dengan snapshot (`internal/engine/merge.go`: heap k-sumber memtable+SST versi, comparator user‖^ts‖kind; snapshot HLC — ts>snap tersembunyi versi lebih tua tetap bisa terlihat; tombstone menutup level bawah; entri disalin saat pancarkan, error sumber dilaporkan; model-based 60 batch random 8 flush + batas eksak + konkurensi race; First/SeekGE dapat dipanggil ulang lintas memtable/SST dengan batas setengah-terbuka)
- [x] Fuzz decoder manifest (`FuzzManifest_decodeEdit`) — SSTable & WAL decode selesai (`FuzzWal_decodeRecord`)

## Fase 2: Ketahanan dan efisiensi

- [x] Compaction leveled + L0 tiered + subcompaction — `internal/engine/compaction.go` + `specs/Compaction.tla` (L0 tiered: ambang file → seluruh L0 + rentang L1 tumpang tindih; leveled: skor ukuran 10/100/1000 MB + round-robin compact pointer; output terbagi per TargetFileSize; SATU edit manifest atomik hapus-input+pasang-output, semua jalur gagal non-ambigu sebelum edit (builder/finish/hash/iterator/append) = versi lama tetap + seluruh output dibuang, kegagalan fsync/rotasi manifest ambigu mempertahankan output agar reopen dapat memulihkan edit yang mungkin merujuknya, append sukses tidak menghapus output yang dirujuk; tombstone dibuang hanya di level terbawah; snapshot pinjam versi menunda compaction; uji: tiered, leveled, bottom/non-bottom tombstone, target kecil memecah file, gagal finish paruh jalan, gagal-append non-ambigu, gagal-sync manifest + reopen, model end-to-end 400 commit + reopen) — **sisa: subcompaction paralel + worker latar**
- [x] Worker flush latar berbatas — default aktif: satu worker flush + debt logis active + immutable dibatasi `MaxFlushBytes` default `2*MemTableSize`; validasi menolak nilai negatif di semua mode; backpressure sebelum WAL; drain Close; fault matrix create/write/sync SST dan append/sync manifest serta recovery WAL diuji, termasuk pembersihan SST saat append manifest gagal non-ambigu dan retensi saat fsync/rotasi manifest ambigu. Compaction latar juga aktif default (`engine.Open` dengan `Env` non-nil; `kv.Open` selalu menyediakan `Env`), dapat dimatikan lewat `DisableBackgroundFlush`/`DisableBackgroundCompaction` (field lama `BackgroundFlush`/`BackgroundCompaction` dipertahankan), migrasi enkripsi memaksa jalur sinkron, dan API context write stall, timeout/observabilitas stall, serta limiter flush tersedia. Batas RSS/overhead allocator dan fault directory/rename belum diklaim; subcompaction paralel dan limiter compaction menyusul
- [x] Rate limiter byte write SST flush latar (opt-in; `FlushRateBytesPerSecond` + `FlushBurstBytes`; token dibayar sebelum tiap chunk; clock virtual, fault, drain diuji) — limiter compaction menyusul
- [x] Pembatasan memori kerja compaction — opt-in `CompactionMemoryBytes` (default 0 = perilaku lama; negatif IC2004): accounting byte logis deterministik (input+cursor, cadangan builder/manifest, metadata output), selector L0 prefix/leveled fit, error terukur `IC6002` untuk job oversize tanpa mutasi manifest/versi, output dibersihkan pada fault/oversize, uji model/reopen/snapshot/tombstone/race + benchmark & profil alokasi; RFC [0002](docs/rfcs/0002-compaction-memory-budget.md) diterima dan `specs/Compaction.tla` diperbarui (#19) — promosi default/background compaction menunggu benchmark
- [x] Cache reader SST ber-refcount (`internal/engine/readercache.go`): `Get`, iterator snapshot, dan `MergeIter` berbagi `sstable.Reader` per `FileID` lewat block cache yang sudah terpasang; eviksi LRU idle berbatas 64, refcount menunda penutupan reader aktif, `Engine.Close` melepas idle tanpa memutus pembaca aktif; uji reuse/eviksi/kegagalan open/konkurensi+race — benchmark pasca-cache dan evaluasi overhead block cache tercatat di `bench/README.md` (GetSST ~28x, ScanSeek ~5.6x)
- [x] Block cache W-TinyLFU (terintegrasi ke Get, iterator, dan input compaction melalui `BlockCacheBytes`; anggaran membatasi payload, bukan overhead map/sketch) — evaluasi heap `runtime.MemStats` pada anggaran 16 MiB: overhead ~22.8% untuk blok 512 B, ~2.9% untuk 4 KiB, ~0.8% untuk 16 KiB; kebijakan default tetap opt-in (`0`), sedangkan `AutoMemoryProfile` mengisi anggaran cache dari profil S/M/L; metodologi di `bench/README.md`
- [x] Value separation (blob log) + GC blob — opt-in `BlobThresholdBytes` (default 0 = inline; engine/kv): file `blob/NNNNNN.blob` record CRC32C + pointer `kindBlobPtr` (`file_id|offset|length`), satu blob per SST output, resolusi di `Get`/`MergeIter`/snapshot dengan validasi batas/CRC/AEAD, enkripsi AES-256-GCM per file bila `Keyring` aktif, `NEW_BLOB`/`DELETED_BLOB` atomik bersama edit SST, `GCBlobs` engine/kv + GC otomatis tanpa snapshot untuk `live_bytes/size < 50%`, retensi file lama lintas pin versi/snapshot, fault matrix + korupsi + fuzz + race test
- [x] Kompresi LZ4/zstd per level (zstd dan LZ4 opt-in wired via `kv.Options.CompressionByLevel` / `engine.Options.CompressionByLevel`; ADR-0023 untuk `pierrec/lz4/v4`; validasi level, fallback none, payload rusak ditolak, batas dekompresi 64 MiB, uji roundtrip + enkripsi + fuzz)
- [x] Backpressure dan write stall terkontrol (cakupan antrean flush prototipe berbasis byte; timeout opt-in `WriteStallTimeout` mengembalikan `IC6003`/`kv.ErrWriteStall` dan dapat diulang, `Stats` engine/kv memuat hitungan/durasi/timeout/batal write stall serta buffered bytes dan status flush; `CommitContext`/`ApplyContext`/`PutContext`/`DeleteContext` tersedia; kebijakan default timeout 0 (tanpa batas) + flush/compaction latar default agar throughput baik, opt-out `DisableBackgroundFlush`/`DisableBackgroundCompaction`, dan batas per operasi lewat context; metrik eksternal Prometheus menyusul di Fase 8)
- [x] Anggaran memori + auto-profil S/M/L + `GOMEMLIMIT` (paket `internal/config`: deteksi RAM sadar cgroup v1/v2, profil S/M/L, dan helper `ApplyGOMEMLIMIT`; wiring opt-in di `kv.Open` lewat `AutoMemoryProfile`/`TotalRAMBytes` mengisi `MemTableSize` dan `BlockCacheBytes` yang nol, menerapkan `GOMEMLIMIT` setelah engine terbuka, mengekspos `DB.MemoryProfile`/`DB.MemoryLimitBytes`; nilai eksplisit nonzero menang dan konfigurasi tidak valid ditolak `IC2004`/`IC6002` — startup CLI server menyusul saat server tersedia)
- [x] Crash test `kill -9` (≥ 10.000 iterasi) + verifikasi — smoke harness WAL replay/flush/manifest/compaction; `go test ./internal/engine -run '^TestCrashSIGKILL_acknowledgedCommitsSurvive$' -count=10000 -timeout=30m` lulus (367 detik).
- [x] Enkripsi at-rest **wajib default**: SST v2/WAL/manifest/blob terenkripsi AES-256-GCM dengan Keyring/DEK, spill memakai DEK efemeral sesi, `kv.Open`/`engine.Open` menolak tanpa keyring (`IC7002`), master key file 32 byte mode `0400` di luar data dir (`icoriadb keys init`), kebijakan `StartPolicy` + migrasi `Engine.EncryptAtRest`/`icoriadb encrypt`; reader tetap menerima plaintext lama pada jalur migrasi eksplisit — passphrase/HSM/KMS dan rotasi KEK menyusul Fase 7
- [x] Enkripsi manifest, blob log, dan file spill (kunci efemeral) — `internal/manifest` v2 header+DEK per manifest, `internal/blob` per record, `internal/spill` DEK sesi RAM zeroize saat `Close`; test tamper/canary/rotasi di `internal/wal/encrypt_test.go`, `internal/manifest/encrypt_test.go`, `internal/spill/spill_test.go`
- [x] Mode `--insecure-no-encryption` + penolakan pada profil `high`/non-loopback — `config.StartPolicy.Validate` menolak `IC7002` (profil `high`/listener non-loopback) dan memberi peringatan di loopback; CLI `start` + `TestCLI_startPolicy` dan `internal/config/encryption_test.go`
- [x] Uji kebocoran plaintext (canary scan semua file mentah) di CI — `TestCLI_encryptStatusCheck_danCanaryScan` memindai seluruh file mentah setelah migrasi inline+blob, dijalankan `go test ./...` di CI; canary test level paket untuk WAL/manifest/spill/blob
- [x] `icoriadb encrypt`, `encryption status`, `check --verify-encryption` — `cmd/icoriadb` dengan loader master key (`--key-file`/`ICORIADB_MASTER_KEY_FILE`, 0400, di luar data dir, bukan symlink), `keys init`, verifikasi read-only `engine.Verify`/`manifest.Verify`/`blob.VerifyAll` (replay manifest/WAL, iterasi SST/blob, SHA-384, tag AEAD) + test CLI
- [x] Benchmark mikro + baseline YCSB — paket `bench/` (API publik `kv/`: `BenchmarkMicro_*` dan `BenchmarkYCSB_WorkloadA–F`, workload scan memakai `SeekGE`, override env, `make bench-ycsb`, baseline terdokumentasi di `bench/README.md`; baseline throughput non-durable + `PutSyncAlways`, bukan klaim RSS/SLA)
- [x] **Rilis 0.1** (engine KV embedded) — changelog `0.1.0`, status README, dan tag/release `v0.1.0` setelah PR di-merge

## Fase 3: SQL dasar

- [x] Lexer dan parser (dialek pg dan mysql) — `internal/sql` (`token.go`, `lexer.go`, `ast.go`, `parser.go`): posisi token, kata kunci, identifier terkutip (`"..."` PG, backtick MySQL), string/escape (`''`, backslash MySQL, `E'...'` PG), komentar (`--`, `#` MySQL, blok bersarang PG), parameter (`$n` PG, `?` MySQL), angka desimal/ilmiah/hex MySQL, operator multi-karakter dan token error; parser rekursif-turunan dengan AST untuk SELECT (DISTINCT, JOIN ON/USING, WHERE, GROUP BY, HAVING, ORDER BY, LIMIT/OFFSET), INSERT/UPDATE/DELETE (RETURNING), CREATE/DROP TABLE (constraint kolom/tabel, tipe dasar), ekspresi (precedence OR/AND/NOT, perbandingan, IS, BETWEEN, IN, LIKE/ILIKE, aritmetika, CAST/`::`, fungsi, parameter, literal); error sintaks berposisi; uji table-driven + `FuzzLexer` + `FuzzParse` (1,1 juta eksekusi)
- [x] AST, katalog skema berversi, DDL transaksional — `internal/sql` (`ast.go`, `parser.go`, `catalog.go`, `catalog_codec.go`, `format.go`, `kvstore.go`): AST SELECT/INSERT/UPDATE/DELETE/CREATE/DROP TABLE + ekspresi; katalog satu record berversi (magic `ICSQLCAT`, versi format, versi katalog, ID tabel/indeks monoton, CRC32C) di key sistem `\x00icoria/sql/catalog`, decoder menolak checksum/versi lebih baru/invarian semantik rusak; `Catalog.ApplyDDL` atomik untuk CREATE/DROP TABLE (`IF NOT EXISTS`/`IF EXISTS`, multi-drop, PK/UNIQUE/NOT NULL/DEFAULT/CHECK/FK) dengan rollback saat error validasi atau kegagalan store; adapter `KVStore` atas `kv.Batch`/`ApplyContext`; `formatExpr` merender DEFAULT/CHECK yang dapat diparse ulang; uji table-driven, fault injection, integrasi KV reopen, race, `FuzzCatalogDecode`; CREATE/DROP INDEX ditambahkan pada item indeks sekunder, ALTER TABLE menyusul di fase berikutnya
- [x] Pemetaan tabel/indeks → KV — `internal/sql` (`mapping.go`, `rowcodec.go`): prefix kunci sistem `0x00`, baris `0x01` (locator primary key ter-cluster atau hidden rowid `0x02`), indeks sekunder `0x02`, penghitung rowid per tabel di key sistem `\x00icoria/sql/rowid/` yang dialokasikan durabel dan monoton, payload baris berversi + bitmap NULL, tuple kunci memcomparable (NULL paling kecil, angka bertanda, numerik kanan-kiri, teks/bytea escape), `KVMap` (`AllocateRowID`, `PutRow`/`GetRow`/`DeleteRow`, `PutIndexEntry`/`DeleteIndexEntry`), validasi kunci terhadap skema (`ParseRowKeyForTable`, `ParseIndexEntryKey`), uji table-driven, race, integrasi KV reopen, dan `FuzzRowDecode`
- [x] Tipe data dasar (INT, TEXT, BOOL, TIMESTAMP, NUMERIC, BYTEA, UUID) — `internal/sql/value.go`: normalisasi `TypeName` ke `DataType` (alias integer/boolean/text/bytea/timestamp/numeric/UUID, batas panjang/presisi/skala), `Value` bertipe, `Decimal` eksak dengan aritmetika/perbandingan/pembulatan, parsing dan cast (`ParseInt/ParseBool/ParseTimestamp/ParseUUID/ParseBytes`, `CastValue`), validasi tipe saat DDL (`IC3012` tipe belum didukung, `IC3011` di luar rentang), uji table-driven; alias tipe MySQL dan `AUTO_INCREMENT` menyusul di Fase 6
- [x] Executor: scan, filter, project, sort, limit, agregasi, join (nested loop, hash) — `internal/sql` (`executor.go`, `query.go`, `expr.go`, `kvstore.go`): `Session` dengan `Execute`/`ExecuteSQL`, scan prefix via `KVStore.ScanPrefix` berbasis snapshot dengan validasi kunci/payload, filter tiga-nilai, proyeksi `*`/alias, `DISTINCT`, `ORDER BY` (alias/ordinal, default NULLS LAST ASC/NULLS FIRST DESC), `LIMIT`/`OFFSET`, agregasi `COUNT`/`SUM`/`AVG`/`MIN`/`MAX` + `GROUP BY`/`HAVING`, join `INNER`/`LEFT`/`RIGHT`/`FULL`/`CROSS` dengan hash join ekuivalensi + residual/nested loop, `USING` dan `ON`, evaluator aritmetika INT/NUMERIC dengan overflow/div-nol, `CAST`, `BETWEEN`/`IN`/`LIKE`/`ILIKE`/`IS`, fungsi skalar, parameter `$n`; uji table-driven, integrasi KV, race, error; prepared statement ditambahkan pada item berikutnya
- [x] INSERT/UPDATE/DELETE/SELECT + constraint (PK, UNIQUE, NOT NULL, CHECK, FK) — `internal/sql` (`dml.go`, `executor.go`, `mapping.go`): `INSERT ... VALUES` multi-baris dengan daftar kolom/`DEFAULT`, `UPDATE ... SET`/`WHERE`/alias/`DEFAULT`, `DELETE ... WHERE`/alias, `RETURNING` dengan validasi kolom statis dan penolakan agregat, `Result.RowsAffected`; nilai di-cast ke tipe kolom, constraint ditegakkan terhadap final state per pernyataan (PK, UNIQUE tunggal/komposit dengan NULL, NOT NULL, CHECK, FK lokal/referensi/komposit/self-reference termasuk rujukan maju dalam satu batch), perubahan induk memvalidasi tabel anak (RESTRICT), seluruh baris + entri indeks ditulis dalam satu `Store.Apply` atomik dengan dedupe put/delete untuk update/swap kunci, alokasi hidden rowid setelah validasi, ekspresi DEFAULT/CHECK katalog korup dilaporkan `IC1003`, error constraint `IC3005`–`IC3008`; payload entri indeks memakai satu byte versi `0x01` agar tidak dianggap tombstone engine KV; uji table-driven, fault store, katalog korup, integrasi KV reopen, dan race
- [x] Indeks sekunder + planner awal (aturan) — `internal/sql` (`ast.go`, `parser.go`, `catalog.go`, `catalog_codec.go`, `planner.go`, `executor.go`, `query.go`, `kvstore.go`): AST/parser `CREATE [UNIQUE] INDEX [IF NOT EXISTS]` dan `DROP INDEX [IF EXISTS] ... [ON ...]` (seed `FuzzParse`), katalog memvalidasi nama/kolom/duplikat (`IC3001`/`IC3002`/`IC3003`/`IC3004`), ID indeks monoton, decoder menolak nama/ID duplikat (`IC1003`), backfill entri untuk baris lama dengan validasi UNIQUE non-NULL (`IC3005`), pembersihan entri pada `DROP INDEX`/`DROP TABLE`, serta katalog+entri ditulis atomik dalam satu `Store.Apply`; planner aturan memilih indeks sekunder untuk konjungsi sargable (`=`, `<`/`<=`/`>`/`>=`, `BETWEEN`, `IN`) pada satu tabel dasar, awalan kesamaan + satu rentang kolom komposit, persamaan bertentangan menjadi rencana kosong, range scan via `KVStore.ScanRange` dengan batas tuple memcomparable, validasi payload/kunci/locator (`IC1003`), urutan hasil clustered, dan `WHERE` penuh tetap dievaluasi ulang dengan fallback scan penuh untuk join/predikat residual; DML memelihara indeks; uji parser, backfill/unique/drop/reopen/fault injection, planner (termasuk NUMERIC/NULL/rowid/korupsi), race, serta `docs/QUERY_PLANNER.md` dan ADR-0030
- [x] Prepared statement — `internal/sql` (`prepared.go`, `executor.go`, `query.go`, `dml.go`, `planner.go`, `parser.go`, `ast.go`): API `Session.Prepare(src, dialect)` → `*PreparedStatement` immutable (`SQL`, `Dialect`, `ParameterCount`, `ParameterTypes`, `Execute(ctx, params...)`), AST/parser `PREPARE nama [(tipe, ...)] AS pernyataan` / `EXECUTE nama [(argumen, ...)]` / `DEALLOCATE [PREPARE] nama|ALL` (seed `FuzzParse` ditambah) dengan peta per `Session` bermutex; hanya `SELECT`/`INSERT`/`UPDATE`/`DELETE`; placeholder `?` MySQL dinomori ulang menjadi `$1..$n` sesuai urutan kemunculan dan campuran `$n`/`?` ditolak `IC3001`; validasi jumlah parameter (`IC3010`) dan cast tipe deklarasi lewat `CastValue` (`IC3010`/`IC3011`); parameter terikat diteruskan ke `WHERE`, `JOIN ON`, kunci join, `GROUP BY`, `HAVING`, proyeksi, `ORDER BY`, `LIMIT`/`OFFSET`, DML `VALUES`/`SET`/`WHERE`/`RETURNING`, sedangkan ekspresi katalog `DEFAULT`/`CHECK` tidak membaca parameter pernyataan; planner aturan memakai parameter terikat sebagai konstanta sargable sehingga range scan indeks terpilih dengan fallback semantik asli; error nama ganda `IC3004`, nama tidak ada `IC3002`; uji parser, lifecycle SQL-level, tipe/cast/error, DML atomik+RETURNING, join/agregasi, planner+indeks, race, serta `docs/PREPARED_STATEMENTS.md` dan ADR-0031
- [x] sqllogictest dasar — `internal/sql` (`sqllogictest_test.go`, `testdata/sqllogictest/{postgres,mysql}/*.slt`): harness test internal sqllogictest subset (komentar `#`, pemisah record baris kosong, `statement ok`, `statement error [pola]`, `query <tipe I/R/T> [nosort/rowsort/valuesort] [label]` dengan hasil satu nilai per baris setelah `----`, dan ekstensi `query error [pola]`), eksekusi via `Session.ExecuteSQL` di atas katalog + store KV memori, normalisasi tipe (`INT`/`BOOL` 1/0, `NUMERIC`, `TEXT`/`UUID`/`TIMESTAMP`, `NULL`), perbandingan `nosort`/`rowsort`/`valuesort`, pelaporan mismatch dengan baris+SQL+nilai, penolakan direktif lanjutan sebagai error parsing, fixture dasar PostgreSQL/MySQL (DDL, indeks, DML, SELECT/agregasi, constraint, prepared statement), uji parser/runner/error, serta `docs/SQLLOGICTEST.md`, ADR-0032, dan pembaruan `docs/TESTING_QUALITY.md`
- [x] Fuzz parser — `internal/sql` (`parser_test.go`, `format.go`): `FuzzParse` memvalidasi invarian AST seluruh pernyataan/ekspresi (node tidak `nil`, operator/join/constraint/`PREPARE` body/daftar valid), posisi `*ParseError`, determinisme parse kedua dialek, dan roundtrip `formatExpr`/`formatTypeName` PostgreSQL ke AST sama; seed diperluas untuk DDL/DML/indeks/prepared, identifier/tipe terkutip, komentar, angka, dan input rusak; `TestParser_invariantAST` serta kasus `TestFormatExpr_dapatDiparseUlang` ditambah; perbaikan kutip identifier/tipe pada `formatExpr`/`formatTypeName` (ditemukan fuzz) diuji lewat DML `DEFAULT`/`CHECK`; `docs/TESTING_QUALITY.md` dan `CHANGELOG.md` diperbarui

## Fase 4: Transaksi dan MVCC

- [x] HLC timestamp — `internal/mvcc` (`hlc.go`): `Timestamp` 64-bit (48 bit milidetik Unix + 16 bit counter logis) dengan urutan numerik = urutan HLC, `MakeTimestamp`/`Physical`/`Logical`/`WallTime`/`String`; `Clock` thread-safe memakai `env.Clock` dengan `Now()` dan `Receive(remote)` aturan HLC standar, overflow logis menaikkan fisik, overflow total `ErrClockOverflow` tanpa mutasi, batas maju jam remote default 5 dtk (`ErrRemoteTooFarAhead`, state tidak berubah) dan `NewClockWithMaxOffset`; uji monotonisitas jam diam/mundur, penggabungan remote, penolakan offset, overflow, model acak deterministik, konkurensi `-race`, serta `docs/TRANSACTIONS_MVCC.md` dan ADR-0033
- [x] Versi MVCC + snapshot — `internal/mvcc` (`store.go`): `Store` in-memory thread-safe dengan `Commit(ts, mutations)` atomik pada timestamp HLC global yang naik ketat (`ErrTimestampOrder`), validasi kunci kosong sebelum mutasi (`ErrEmptyKey`), mutasi kunci duplikat dalam batch terakhir menang, riwayat `Version{Timestamp, Value, Deleted}` termasuk tombstone dengan salinan defensif, `LatestTimestamp`/`History`; `Snapshot()` dan `SnapshotAt(ts)` (timestamp masa depan ditolak `ErrSnapshotFuture`) memberi tampilan konsisten tanpa terpengaruh commit berikutnya, `Get` memilih versi terbaru `<= ts` dan tombstone sebagai `ErrNotFound`, `Scan` atas rentang setengah-terbuka `[lower, upper)` terurut kunci; uji unit, salinan defensif, model acak deterministik dengan HLC, konkurensi `-race`, serta `docs/TRANSACTIONS_MVCC.md` dan ADR-0034
- [x] Snapshot isolation + deteksi write-write — `internal/txn` (`txn.go`): `Manager` atas `mvcc.Store` + `mvcc.Clock` dengan commit terserialisasi dan `Begin()` snapshot; read-your-writes pada `Get`/`Scan` (gabungan snapshot + tulisan lokal), buffer `Set`/`Delete` dengan mutasi terakhir menang, `Rollback`, `ErrTxnClosed`/`ErrEmptyKey`, `Commit()` first-committer-wins yang memeriksa seluruh kunci tulis terhadap versi terbaru (`ErrWriteConflict` tanpa menulis sebagian bila ada commit setelah snapshot, termasuk tombstone), transaksi tanpa tulisan tidak mengalokasikan timestamp; uji snapshot, konflik, rollback, salinan defensif, write skew yang masih diizinkan SI, dan konkurensi increment `-race`, serta `docs/TRANSACTIONS_MVCC.md` dan ADR-0035
- [x] Read committed dan repeatable read (pemetaan protokol) — `internal/txn` (`txn.go`): `IsolationLevel` + `ParseIsolationLevel`/`String` case-insensitive (`READ COMMITTED`/`READ UNCOMMITTED` → `ReadCommitted`, `REPEATABLE READ`/`SNAPSHOT ISOLATION` → `RepeatableRead`, `SERIALIZABLE` dikenali dan dipetakan ke `Serializable`, dengan dukungan SSI ditambahkan pada item berikutnya), `Manager.BeginWithIsolation` dengan validasi `ErrInvalidIsolation`, `Txn.IsolationLevel`; READ COMMITTED mengambil snapshot commit terbaru per `Get`/`Scan` dengan read-your-writes dan konflik tulis tetap terhadap snapshot awal transaksi, REPEATABLE READ memakai satu snapshot seluruh transaksi, `Begin()` default tetap `RepeatableRead`; uji parsing/validasi level, snapshot per operasi, stabilitas snapshot, dan konflik tulis READ COMMITTED, serta `docs/TRANSACTIONS_MVCC.md` dan ADR-0036
- [x] Lock manager + `SELECT FOR UPDATE/SKIP LOCKED/NOWAIT` + deadlock detection — `internal/txn` (`lock.go`, `txn.go`): `LockManager` shared/exclusive per key dengan `WaitBlock`/`WaitNoWait`/`WaitSkipLocked`, antrean waiter, upgrade shared→exclusive, pelepasan otomatis pada commit/rollback/abort, validasi argumen, dan deteksi deadlock graf tunggu termasuk tiga transaksi/upgrade (korban dilepas dan transaksi di-abort); `Manager.LockManager`/ID transaksi dan `Txn.Lock`. `internal/sql` (`token.go`, `ast.go`, `parser.go`, `query.go`, `executor.go`, `lock.go`): `LockClause` `FOR UPDATE`/`FOR SHARE` dengan `NOWAIT`/`SKIP LOCKED`, seed fuzz dan invarian AST, `Session` dengan transaksi (`NewSessionWithTransaction`) mengunci baris satu tabel dengan error `IC2002`/`IC2003`/`IC2008`/`IC3013` dan `SKIP LOCKED` sebelum `LIMIT`/`OFFSET`; uji parser/executor/deadlock/prepared/race `-race`, serta `docs/TRANSACTIONS_MVCC.md` dan ADR-0037
- [x] SSI untuk SERIALIZABLE — `internal/txn` (`ssi.go`, `txn.go`): `BeginWithIsolation(Serializable)` kini didukung dengan snapshot `RepeatableRead`, pelacakan read set key (termasuk `ErrNotFound`) dan rentang `Scan` setengah-terbuka bersalin defensif, record commit immutable per transaksi `Serializable`, serta validasi graf ketergantungan serialisasi (wr/ww/rw) sebelum `mvcc.Store.Commit`; siklus dibatalkan dengan `ErrSerializationFailure` tanpa menulis sebagian, transaksi di-abort dan registry/kunci dilepas, transaksi hanya-baca divalidasi tanpa timestamp, first-committer-wins tetap berlaku, dan record lama dipangkas berdasarkan reachability dari snapshot transaksi aktif; uji unit/konkurensi `-race` untuk write skew kedua urutan commit, range scan/kunci absen, anomali read-only, skenario valid, rollback/deadlock cleanup, dan increment konkuren, serta `docs/TRANSACTIONS_MVCC.md` dan ADR-0038
- [x] Savepoint — `internal/txn` (`savepoint.go`, `txn.go`): `Txn.Savepoint`, `Txn.RollbackToSavepoint`, dan `Txn.ReleaseSavepoint` dengan nama ganda semantik LIFO, stack savepoint aktif, pemulihan salinan buffer tulisan (`writes`/`order`) dan read set SSI (`readKeys`/`readRanges`), validasi `ErrEmptySavepointName`/`ErrSavepointNotFound`/`ErrTxnClosed`, pembersihan stack pada commit/rollback/abort, dan kunci tetap dipegang sampai transaksi selesai; uji rollback dasar/berulang, savepoint bersarang, release, nama duplikat, pemulihan read set SSI, pembatalan tulisan SSI, pembersihan saat selesai, kunci tetap, dan konkurensi `-race`, serta `docs/TRANSACTIONS_MVCC.md` dan ADR-0039
- [x] GC via compaction filter + watermark — `internal/mvcc` (`gc.go`, `store.go`) dan `internal/txn` (`txn.go`): pin snapshot idempoten (`Pin`, `SnapshotPinned`, `SnapshotAtPinned`), `Watermark`/`GCWatermark`, `GC`/`GCTo` dengan validasi `ErrSnapshotTooOld`/`ErrWatermarkRewind`/`ErrWatermarkFuture`/`ErrWatermarkPinned`, compaction filter per kunci yang mempertahankan versi basis `<= watermark` dan seluruh transisi di atasnya, membuang tombstone basis/beruntun yang tidak menutupi nilai hidup serta kunci kosong, serta `GCStats`; `Manager` memin snapshot awal transaksi aktif dan melepasnya pada commit/rollback/abort (termasuk konflik tulis, SSI, deadlock) sehingga `Manager.GC()`/`GCWatermark()` aman terhadap transaksi berjalan; uji filter, validasi watermark/pin, snapshot historis, model acak, konkurensi `-race`, dan pelepasan pin seluruh jalur akhir transaksi, serta `docs/TRANSACTIONS_MVCC.md` dan ADR-0040
- [x] Checker isolasi (anomali, history acak) — `internal/txn` (`isolation.go`, `isolation_test.go`): `HistoryEvent` (`Begin`/`Read`/`Write`/`Scan`/`Commit`/`Abort`), `Anomaly`/`AnomalyKind`, dan `CheckHistory(events, level)` yang memvalidasi struktur history, mencocokkan `Get`/`Scan` dengan snapshot/commit per level (termasuk overlay tulisan lokal), serta mendeteksi dirty read, non-repeatable read, phantom read, read skew, pelanggaran first-committer-wins (`AnomalyWriteConflict`), dan anomali history tidak valid; untuk `Serializable` graf ketergantungan wr/ww/rw (termasuk rentang `Scan`/kunci absen) diperiksa siklusnya (`AnomalySerializationCycle`), sedangkan write skew tetap diizinkan pada `RepeatableRead`; uji history sintetis setiap anomali, scan+tulisan lokal, history tidak valid, dan history acak deterministik ber-seed untuk ketiga level dengan beberapa transaksi aktif, campuran operasi, commit/rollback/konflik, serta GC berkala; `docs/TRANSACTIONS_MVCC.md`, `docs/TESTING_QUALITY.md`, dan ADR-0041
- [x] Batas umur dan ukuran transaksi — `internal/txn` (`limits.go`, `txn.go`, `savepoint.go`, `ssi.go`) dan `internal/sql` (`lock.go`): `TransactionLimits{MaxAge, MaxWrites, MaxBytes}` dengan nilai nol tanpa batas dan validasi negatif `ErrInvalidLimits`; default `NewManager` (`MaxAge` 5 menit, `MaxWrites` 100000 kunci, `MaxBytes` 64 MiB), `NewManagerWithOptions`/`NewManagerWithLimits` dengan `ManagerOptions.Clock` (default `env.RealClock`, deterministik dengan `env.Sim`) dan `Manager.Limits()`; umur diukur sejak `Begin` dan diperiksa secara lazy pada semua operasi (`Get`/`Set`/`Delete`/`Scan`/`Lock` sebelum dan sesudah menunggu/`Savepoint`/`RollbackToSavepoint`/`ReleaseSavepoint`) serta commit, transaksi kedaluwarsa di-abort dengan `ErrTxnExpired` sambil melepas buffer, kunci, pin GC, dan registry SSI (rollback tetap bekerja); batas jumlah kunci dan total byte `len(key)+len(value)` buffer tulisan menolak `Set`/`Delete` dengan `ErrTxnTooLarge` tanpa mengubah buffer/state, menimpa kunci menghitung ulang ukuran, dan savepoint menyimpan/memulihkan `writeBytes`; transaksi kedaluwarsa pada SQL `SELECT ... FOR UPDATE/SHARE` dipetakan ke `IC2008`; uji deterministik limit/savepoint/expiry semua operasi+commit termasuk `Serializable`, pelepasan resource/GC, SQL, dan `-race`, serta `docs/TRANSACTIONS_MVCC.md`, `docs/TESTING_QUALITY.md`, dan ADR-0042

## Fase 5: Protokol PostgreSQL

- [x] Startup, SSLRequest, SCRAM-SHA-256 (+PLUS) — `internal/wire/pg` (`protocol.go`, `startup.go`, `server.go`): framing StartupMessage 3.0 dengan validasi batas/parameter/UTF-8/duplikat, loop negosiasi SSLRequest (`N`/`S` + hook `TLSUpgradeFunc` dengan hash `tls-server-end-point`), GSSENCRequest (`N`), CancelRequest (`ErrCancelRequest`), ErrorResponse FATAL tanpa detail internal (`IC4001`/`IC4002`/`IC5001`/`IC5002`), `Server.Accept(env.Conn)` yang mengirim `AuthenticationSASL`/`SASLContinue`/`SASLFinal`/`AuthenticationOk`, dan `Conn` baca/tulis pesan; `internal/auth` SCRAM-SHA-256/SCRAM-SHA-256-PLUS sisi server+klien (verifier tanpa plaintext, salt/iterasi/nonce/escape tervalidasi, penolakan downgrade `y`, dummy verifier pengguna tak dikenal) di atas `internal/crypto/scram.go` (SHA-256, HMAC, PBKDF2, constant-time, hash sertifikat); uji KAT RFC 7677, roundtrip non-PLUS/PLUS, seluruh jalur gagal, negosiasi/batas, `-race`, fuzz `FuzzAuth_scramServer`/`FuzzWireDecoder`, serta `docs/POSTGRES_PROTOCOL.md`, `docs/TESTING_QUALITY.md`, `docs/ENCRYPTION.md`, dan ADR-0043; TLS PQC/hybrid dan `tls.require_pq` tetap item berikutnya
- [x] Simple dan Extended Query, pipelining — `internal/wire/pg` (`query.go`, `types.go`, `handler.go`) dan `internal/sql` (`describe.go`): `(*pg.Conn).Serve(ctx, *sql.Session)` mengirim `ParameterStatus`/`BackendKeyData`/`ReadyForQuery` awal lalu memproses Simple Query multi-statement (RowDescription/DataRow/CommandComplete, EmptyQueryResponse, PREPARE/EXECUTE/DEALLOCATE, pemulihan error severity ERROR), Extended Query Parse/Bind/Describe/Execute/Close/Sync/Flush/Terminate dengan batas decoder (query 1 MiB, nama 128 B, nilai parameter 16 MiB), peta statement/portal, ParameterDescription, NoData, MaxRows/PortalSuspended/resume, Execute ulang memakai tag tersimpan, fallback DDL tanpa parameter, dan skip pesan sampai Sync; pipelining memakai `bufio.Writer` 64 KiB sehingga batch pipelined tidak deadlock; pemetaan OID PostgreSQL dan format parameter/hasil teks+biner (bool, int2/4/8, float, numeric biner base-10000, bytea, text/varchar/json, timestamp/timestamptz mikrodetik epoch 2000, UUID); metadata kolom lewat `ResultColumn`, `PreparedStatement.Describe`/`DescribeWithParameterTypes`/`InferParameterTypes`, `Session.Describe` dengan fallback tipe runtime; command tag PostgreSQL dan ErrorResponse severity ERROR/FATAL tanpa detail internal; uji in-memory untuk seluruh alur/tipe/error/pipelining/validasi argumen/payload rusak, `-race`, `internal/sql/describe_test.go`, fuzz `FuzzQueryDecoder`, serta `docs/POSTGRES_PROTOCOL.md`, `docs/PREPARED_STATEMENTS.md`, `docs/TESTING_QUALITY.md`, ADR-0044; COPY, CancelRequest nyata, cursor DECLARE/FETCH, dan TLS PQC tetap item berikutnya
- [ ] COPY IN/OUT
- [ ] Pemetaan SQLSTATE
- [ ] TLS 1.3 hybrid X25519MLKEM768, `tls.require_pq`
- [ ] Sertifikat self-signed otomatis saat first-run
- [ ] `pg_catalog`/`information_schema` subset untuk psql dan ORM
- [ ] Uji: psql, pgx, psycopg3, node-postgres, JDBC, pgbench, DBeaver
- [ ] **Rilis 0.5**

## Fase 6: Protokol MySQL

- [ ] Handshake v10, caching_sha2_password
- [ ] COM_QUERY, COM_STMT_*, kompresi
- [ ] Pemetaan errno, `SHOW ...`, `information_schema` MySQL
- [ ] Alias tipe MySQL, `ON DUPLICATE KEY UPDATE`, `AUTO_INCREMENT`
- [ ] Uji: mysql CLI, go-sql-driver, mysql-connector, Connector/J, sysbench

## Fase 7: Keamanan penuh

- [ ] `internal/crypto`: suites, KEM, signature, AEAD, KDF, zeroize, mlock
- [ ] ML-KEM-768/1024 untuk pembungkusan kunci dan escrow
- [ ] ML-DSA-65/87 (stdlib atau circl), SLH-DSA untuk root of trust
- [ ] Keyring: passphrase (Argon2id), file, PKCS#11/HSM, KMS
- [ ] Rotasi KEK/DEK, `keys rewrap`
- [ ] RBAC, GRANT/REVOKE, peran bawaan, quota per role
- [ ] Row-Level Security
- [ ] Audit log berantai-hash + tanda tangan ML-DSA, `audit verify`
- [ ] Rate limit login dan koneksi
- [ ] Profil `standard/high/compat`, `icoria_pqc_status()`
- [ ] KAT/ACVP lulus, interop OpenSSL 3.5+
- [ ] Mode FIPS 140-3 (GOFIPS140)
- [ ] Threat model review internal

## Fase 8: Operasional

- [ ] Checkpoint, backup full/inkremental, restore, dump logis
- [ ] Arsip WAL + PITR + restore point
- [ ] Manifest backup bertanda tangan, enkripsi ke penerima ML-KEM
- [ ] `backup verify`, `restore --dry-run`
- [ ] Metrics Prometheus, `icoria_stat_*`, slow query log
- [ ] Health endpoint, OpenTelemetry
- [ ] `icoriadb shell` (riwayat, autocomplete, meta-command)
- [ ] Dashboard web embedded (read-only, opsional)
- [ ] `icoriadb check` dan `repair`
- [ ] Paket: deb/rpm, Docker (distroless), Homebrew, Helm
- [ ] **Rilis 0.8**

## Fase 9: Replikasi dan HA

- [ ] Log shipping asinkron + replica read-only
- [ ] Semi-sinkron dan kuorum
- [ ] Raft: election, replication, snapshot, membership change, pre-vote
- [ ] Identitas node ML-DSA + mTLS cluster
- [ ] Failover otomatis, `cluster` CLI
- [ ] Simulasi deterministik + uji Jepsen-style
- [ ] Rolling upgrade

## Fase 10: SQL lanjut dan performa

- [ ] CTE (termasuk rekursif), window function, UPSERT, RETURNING
- [ ] Planner berbasis biaya + statistik otomatis
- [ ] Hash/merge join, executor vectorized
- [ ] JSON/JSONB, ARRAY, VECTOR + indeks
- [ ] View, materialized view, trigger, fungsi
- [ ] Full-text search, partial/expression/covering index, partisi
- [ ] Engine B+Tree untuk tabel read-heavy
- [ ] Uji ORM: GORM, SQLAlchemy, Prisma, Hibernate, Laravel

## Fase 11: Hardening 1.0

- [ ] Soak test 72 jam
- [ ] Benchmark publik vs PostgreSQL dan MariaDB (profil S/M/L)
- [ ] Audit keamanan eksternal (kripto, auth, parser protokol)
- [ ] Dokumentasi pengguna final dan panduan migrasi dari PG/MySQL
- [ ] Rilis ditandatangani (Ed25519 + ML-DSA-65), SBOM, provenance
- [ ] **Rilis 1.0**

## Backlog

- [ ] Protokol native "icoria"
- [ ] Skala horizontal (range + Raft per range)
- [ ] Autentikasi OIDC/JWT, MFA admin
- [ ] Replikasi logis, LISTEN/NOTIFY
- [ ] Stored procedure Lua/WASM
- [ ] Temporal query (`AS OF`)
- [ ] Hak hapus subjek data (GDPR)
