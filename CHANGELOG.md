# Changelog

Format mengikuti [Keep a Changelog](https://keepachangelog.com/id-ID/1.1.0/) dan [Semantic Versioning](https://semver.org/lang/id/).
Kategori: **Added, Changed, Deprecated, Removed, Fixed, Security, Format** (perubahan on-disk), **Migration** (langkah operator).

## [Unreleased]

### Added

- Parser SQL `internal/sql` (`ast.go`, `parser.go`) untuk dialek PostgreSQL dan MySQL dengan AST pernyataan SELECT/INSERT/UPDATE/DELETE/CREATE TABLE/DROP TABLE, ekspresi berpresedensi (OR/AND/NOT, perbandingan, IS, BETWEEN, IN, LIKE/ILIKE, aritmetika, CAST/`::`, fungsi, parameter, `DEFAULT`), constraint kolom/tabel (PK, UNIQUE, NOT NULL, CHECK, FOREIGN KEY/REFERENCES), tipe dasar, serta `ParseError` berposisi; uji table-driven dan fuzz `FuzzParse`.
- Lexer SQL `internal/sql` untuk dialek PostgreSQL dan MySQL: token dengan posisi byte/baris/kolom, kata kunci case-insensitive, identifier terkutip (`"..."` dan backtick MySQL dengan escape ganda), literal string (`''`, backslash MySQL, `E'...'` PostgreSQL), komentar (`--` dengan aturan whitespace MySQL, `#` MySQL, blok bersarang PostgreSQL), parameter (`$n` PostgreSQL, `?` MySQL), angka desimal/ilmiah/hex MySQL, operator multi-karakter, serta token error untuk input tak valid; uji table-driven dan fuzz `FuzzLexer`.

## [0.1.0] - 2026-12-23

### Added

- Enkripsi at-rest wajib default untuk semua jalur data: WAL dan manifest (`format_ver=2`) memakai header umum 64 B + `wrapped_dek` + padding nol 4 KB dan record fisik AEAD dengan AAD `header‖file_id‖offset`; blob log dan SST tetap terenkripsi per record/blok; paket baru `internal/spill` menyediakan file spill sementara terenkripsi dengan DEK efemeral sesi di RAM (`kek_ver=0`, zeroize saat `Close`). `kv.Open`/`engine.Open` menolak database tanpa `Keyring` (`IC7002`); mode plaintext hanya lewat `InsecureNoEncryption` eksplisit dan ditolak bila digabung `MasterKey` (`IC2004`).
- Migrasi database plaintext lama: `engine.Options.AllowPlaintextMigration`/`kv.Options.AllowPlaintextMigration` + `Engine.EncryptAtRest`/`kv.DB.EncryptAtRest` merotasi manifest ke format terenkripsi saat Open, mem-flush memtable, menulis ulang seluruh SST/blob lewat compaction, dan menghapus segmen WAL lama setelah manifest mencakup sequence-nya; idempoten dan menolak bila ada snapshot/`BackgroundCompaction`.
- Kebijakan start `internal/config/encryption.go` (`StartPolicy`, `LoopbackListen`, `Validate`): mode tanpa enkripsi memberi peringatan di loopback dan ditolak `IC7002` pada profil `high` atau listener non-loopback; profil asing `IC2004`.
- CLI `cmd/icoriadb`: `keys init` (master key 32 byte mode `0400` di luar data dir), `encrypt` (migrasi plaintext), `encryption status [--json]`, `check --verify-encryption` (read-only: replay manifest/WAL, iterasi SST/blob, SHA-384, tag AEAD, deteksi plaintext), dan validasi `start --insecure-no-encryption`; master key lewat `--key-file` atau env `ICORIADB_MASTER_KEY_FILE` (file regular, bukan symlink, izin tepat `0400`).
- Verifikasi read-only `manifest.Verify`, `blob.Reader.VerifyAll`, `engine.Verify`, dan `engine.InspectEncryption`, plus opsi strict `RejectTorn`/`Strict` agar ekor WAL/manifest yang rusak dilaporkan sebagai error pada verifikasi.
- Uji enkripsi WAL/manifest tingkat rendah (roundtrip, rotasi segmen/checkpoint, canary scan, tamper header/padding/payload/ekor, kunci salah/hilang, plaintext legacy) dan uji CLI end-to-end dengan canary scan semua file mentah setelah migrasi inline+blob.
- Compaction latar opt-in melalui `Engine.Options.BackgroundCompaction`/`kv.Options.BackgroundCompaction`: satu worker menjalankan job compaction tanpa menahan `Engine.mu`, memvalidasi input masih dirujuk versi current sebelum append manifest, membuang output yatim pada jalur gagal/inaktif, dan `Close` drain pekerjaan sebelum menutup WAL/manifest; `Stats` mengekspos `CompactionInProgress` dan `CompactionJobs`, error worker dilaporkan pada commit/`Close`, dan `BackgroundCompaction` di `kv.Options` memerlukan `BackgroundFlush` (`IC2004`).
- Value separation (blob log) opt-in melalui `BlobThresholdBytes` (engine dan `kv.Options`, default 0 = inline): flush/compaction menulis nilai >= ambang ke `blob/NNNNNN.blob` (record CRC32C, pointer `kindBlobPtr` di SST, satu blob per SST output), `Get`/iterator/snapshot meresolusi pointer dengan validasi batas/CRC/AEAD, blob terenkripsi AES-256-GCM bila `Keyring` aktif, serta `GCBlobs` (engine/kv) dan GC otomatis saat tanpa snapshot untuk menulis ulang record hidup pada blob ber-rasio `live_bytes/size < 50%`, mengganti pointer lewat satu edit manifest atomik (`NEW_BLOB`/`DELETED_BLOB`), dan menahan file lama sampai pin versi/snapshot dilepas; uji roundtrip, overwrite/tombstone, reopen, enkripsi+canary, korupsi, GC+snapshot, fault create/write/sync/append manifest (termasuk ambigu), dan fuzz pointer/record.
- Wiring auto-profil memori di `kv.Open`: opsi `AutoMemoryProfile` mendeteksi RAM sadar cgroup (atau memakai `TotalRAMBytes`), memilih profil S/M/L, mengisi `MemTableSize`/`BlockCacheBytes` yang nol, dan menerapkan `GOMEMLIMIT` ~85% RAM setelah engine berhasil dibuka; nilai eksplisit nonzero menang, `DB.MemoryProfile`/`DB.MemoryLimitBytes` mengekspos hasil, serta `TotalRAMBytes` tanpa profil atau RAM tidak valid ditolak `IC2004`/`IC6002`.
- Cache reader SST ber-refcount di engine: `Get`, iterator `Snapshot.NewIterator`, dan `MergeIter` meminjam `sstable.Reader` yang sama per `FileID` sehingga tidak membuka file dan memvalidasi CRC seluruh isi pada setiap operasi; reader idle dibatasi LRU (64 entri) sementara reader aktif ditahan sampai release terakhir, block cache dipasang sekali saat reader dibuka, dan `Engine.Close` menutup reader idle tanpa memutus iterator/snapshot aktif. Uji reuse, eviksi berbatas, kegagalan open, konkurensi Get/snapshot/compaction, dan race ditambahkan.
- Observabilitas dan timeout write stall opt-in: `WriteStallTimeout` (engine dan `kv.Options`) membatasi tunggu commit saat antrean flush latar penuh dan mengembalikan `IC6003` (`kv.ErrWriteStall`, aman diulang tanpa menandai engine gagal); `Engine.Stats`/`kv.DB.Stats` mengekspos jumlah/durasi/timeout write stall serta buffered bytes dan status flush berjalan. Nilai negatif atau timeout positif tanpa background flush ditolak `IC2004`.
- API context untuk commit/write stall: `Engine.CommitContext`, `kv.DB.ApplyContext`, `kv.DB.PutContext`, dan `kv.DB.DeleteContext` menghentikan tunggu kapasitas flush saat context dibatalkan/deadline tanpa menandai engine gagal; operasi dapat diulang. `WriteStallCanceled` ditambahkan ke statistik, sedangkan kebijakan default mempertahankan timeout global 0 (tanpa batas) dan `BackgroundFlush` opt-in agar kompatibel; pemanggil memakai context untuk batas per operasi.
- Baseline benchmark mikro dan YCSB (`bench/`): `BenchmarkMicro_*` untuk Put/Get memtable & SST, scan `SeekGE`, batch, dan fsync; `BenchmarkYCSB_WorkloadA–F` untuk beban campur pada API publik `kv/`; target `make bench-ycsb` dan catatan metodologi/hasil di `bench/README.md`.
- `Iterator.SeekGE` pada API embedded dan `MergeIter.SeekGE` di engine: seek batas bawah lintas memtable/SST, versi tersembunyi snapshot, serta batas setengah-terbuka; `First`/`SeekGE` dapat dipanggil ulang dan iterator berhenti saat melewati batas atas.
- Anggaran memori kerja compaction opt-in melalui `CompactionMemoryBytes` (engine dan `kv.Options`): accounting byte logis deterministik per job (input reader/cursor, cadangan builder/manifest, metadata output), selector L0 prefix terlama yang muat, selector leveled round-robin yang melewati kandidat oversize, dan error `IC6002` terukur tanpa mutasi manifest bila tidak ada job yang muat; nilai `0` mempertahankan perilaku lama dan nilai negatif ditolak `IC2004`.
- Block cache W-TinyLFU ter-shard terintegrasi ke `sstable.Reader`, Get, iterator, dan input compaction; opt-in melalui `BlockCacheBytes` yang membatasi payload (overhead metadata di luar anggaran), default nonaktif.
- Limiter token-bucket opsional untuk byte write SST flush latar; konfigurasi `FlushRateBytesPerSecond` + `FlushBurstBytes`, default nonaktif.
- Uji fault flush latar: kegagalan create/write/sync SST dan append/sync manifest; commit terdahulu harus pulih dari WAL setelah reopen.
- Dukungan kompresi blok `zstd` opt-in di `internal/sstable` memakai `klauspost/compress` (kompres-sebelum-enkripsi, fallback none bila tidak mengecil, batas dekompresi 64 MB).
- Wiring opsi `CompressionByLevel` pada API embedded: flush memakai level 0, compaction memakai kompresi level tujuan.
- Kompresi blok LZ4 (`CompressionLZ4`, nilai blok `1`) memakai `github.com/pierrec/lz4/v4` (ADR-0023): prefix ukuran asli 4 byte, fallback `none` bila tidak mengecil, dukungan dengan enkripsi, validasi payload rusak, dan batas dekompresi 64 MiB; tersedia lewat `CompressionByLevel` engine/kv.
- Opsi `BackgroundFlush` eksperimental: satu worker flush, maksimum satu memtable immutable, commit menunggu kapasitas, `Close` drain; default tetap sinkron.
- Batas debt flush logis `MaxFlushBytes` (default `2*MemTableSize`) untuk active + immutable; commit menunggu kapasitas sebelum append WAL.
- Kode `IC2007` untuk penolakan batch yang melebihi anggaran debt flush.
- Prototipe enkripsi blok SST v2 AES-256-GCM dengan DEK per file terbungkus Keyring; reader mempertahankan kompatibilitas SST plaintext v1.
- Pengujian SST/KV terenkripsi, tamper AEAD, reopen, dan compaction terenkripsi.
- Harness crash `SIGKILL` memvalidasi commit ter-ack setelah WAL replay, flush/manifest, dan compaction.
- Crash soak `SIGKILL` 10.000 iterasi lulus.
- Referensi: `CONFIG_REFERENCE`, `CLI_REFERENCE`, `SYSTEM_CATALOG`, `ADMIN_API`, `CLIENT_COMPATIBILITY`, `SQL_DIALECT_DIFFERENCES`.
- Rekayasa: `DEVELOPMENT`, `CONCURRENCY_MODEL`, `FORMAL_SPECS`, `SIMULATION_TESTING`.
- Keamanan: `KEY_MANAGEMENT`, `AUDIT_LOG`, `PQC_MIGRATION`, `SECURITY_HARDENING`, `SUPPLY_CHAIN`, `PRIVACY`.
- Operasional: `RELEASE_PROCESS`, `CAPACITY_PLANNING`, `DISASTER_RECOVERY`, `DATA_LIFECYCLE`, `APPLICATION_GUIDE`.
- Proyek: `FAQ`, `VISION`, `SUPPORT`, template RFC dan postmortem, indeks `docs/README.md`, ringkasan Inggris `docs/en/`.
- `docs/ENCRYPTION.md`: enkripsi data wajib default, cakupan, batas, hirarki kunci, dan rencana pengujian kebocoran plaintext.
- Dokumen perencanaan lengkap: arsitektur, storage engine, MVCC, SQL, protokol, keamanan, PQC, format on-disk, encoding data, batasan, kode error, planner, operasional, kepatuhan, SLO, threat model, aturan git.
- Kerangka repo: CI GitHub Actions, template PR/issue, CODEOWNERS, git hooks, Makefile, stub `cmd/icoriadb`.
- Paket `internal/config`: anggaran memori, auto-profil S/M/L (deteksi RAM sadar cgroup), dan helper `GOMEMLIMIT` (~85% batas).

### Changed

- Flush dan compaction latar kini aktif **default**: `kv.Open` selalu menyediakan `Env` real (memakai `env.NewRealWithFS` agar FS kustom tidak menyentuh direktori OS) dan `engine.Open` dengan `Env` non-nil menjalankan satu worker flush serta satu worker compaction; `Close` drain keduanya sebelum menutup WAL/manifest. Opsi lama `BackgroundFlush`/`BackgroundCompaction` dipertahankan untuk kompatibilitas, sedangkan opt-out eksplisit memakai `DisableBackgroundFlush` (flush+compaction sinkron) atau `DisableBackgroundCompaction` (flush latar, compaction sinkron). `AllowPlaintextMigration`/`EncryptAtRest` otomatis memakai jalur sinkron tanpa worker latar. Karena batas debt flush default `2*MemTableSize` kini berlaku, konfigurasi `MemTableSize` sangat kecil harus menaikkan `MaxFlushBytes` atau memakai `DisableBackgroundFlush` agar batch normal tidak ditolak `IC2007`.
- Benchmark mikro dan YCSB diperbarui setelah cache reader SST ber-refcount: `bench/README.md` kini mencatat baseline awal dan hasil terkini (GetSST ~28x, ScanSeek ~5.6x, YCSB WorkloadC ~11 µs/op), dengan catatan bahwa angka tersebut belum mengukur RSS proses maupun overhead metadata block cache.
- Evaluasi overhead metadata block cache di `bench/README.md`: pada anggaran payload 16 MiB, heap Go bertambah ~22.8% untuk blok 512 B, ~2.9% untuk 4 KiB, dan ~0.8% untuk 16 KiB (bukan RSS proses penuh); `BlockCacheBytes` tetap opt-in dan `AutoMemoryProfile` mengisi anggaran cache dari profil.

### Fixed

- `vfs.MemFS.WriteAt` menumbuhkan kapasitas file secara geometris dan menolkan celah sparse, menghilangkan penyalinan seluruh isi file O(n²) pada setiap append yang membuat benchmark tulis mikro tidak valid.
- `Engine.Get` meminjam versi selama membaca SST sehingga compaction yang berjalan sesudah `mu` dilepas tidak dapat menghapus file yang masih dibaca; output SST in-flight yang sudah dipesan (`ReserveFileID`) dilindungi dari sweep obsolete yang diserialisasi dengan reservasi, dan pelepasan pin versi current tidak memicu scan direktori, sehingga pembaca/pelepas snapshot yang berjalan bersamaan tidak menghapus file flush/compaction sebelum edit manifest terpasang; regresi race/konkurensi ditambahkan bersama uji budget compaction.
- Engine menolak commit lanjutan setelah WAL `fsync` gagal; pemulihan perlu dibuka ulang agar sequence WAL dan memtable tetap konsisten.
- Compaction membersihkan seluruh output SST yang sudah selesai maupun yang sedang dibangun pada jalur gagal yang pasti sebelum edit manifest terpasang (builder/finish/hash/iterator/append), sehingga tidak meninggalkan file yatim dan versi lama tetap dipakai; bila kegagalan append ambigu (fsync/rotasi manifest setelah record ditulis), output dipertahankan agar reopen tidak menemukan referensi menggantung, dan append sukses tidak menyentuh output yang sudah dirujuk versi.
- Flush menghapus SST yang sudah ditulis bila append edit manifest gagal sebelum mungkin tertulis, tetapi mempertahankan SST saat kegagalan fsync/rotasi manifest ambigu sehingga reopen dapat memulihkan edit yang merujuknya.
- Manifest menandai kegagalan append pasca-tulis yang ambigu (`ErrAppendAmbiguous`) agar pemanggil tidak menghapus file yang mungkin sudah dirujuk edit.
- `MaxFlushBytes` negatif ditolak dengan `IC2004` pada mode flush sinkron maupun worker latar; sebelumnya nilai negatif diabaikan diam-diam tanpa `Env`.

[Unreleased]: https://github.com/Olyssara/IcoriaDB/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/Olyssara/IcoriaDB/releases/tag/v0.1.0
