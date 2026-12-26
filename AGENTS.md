# AGENTS.md

Panduan untuk AI coding agent (dan manusia) yang mengerjakan IcoriaDB. Baca seluruhnya sebelum mengubah kode. Aturan git lengkap: [docs/GIT_WORKFLOW.md](docs/GIT_WORKFLOW.md).

## Ringkasan proyek

IcoriaDB: database relasional single-binary berbahasa Go. Storage engine LSM buatan sendiri, MVCC, SQL, protokol wire PostgreSQL + MySQL, keamanan post-quantum. Prioritas: **korektness data > keamanan > memori kecil > kecepatan > fitur**.

## Status repo — cek dulu, jangan asumsikan

- **Pre-alpha; engine KV embedded tersedia.** CLI menjalankan server PostgreSQL awal (TLS/SCRAM, SQL terbatas, `pg_catalog.pg_tables`, `information_schema.schemata/tables/columns`, fungsi info sesi); interop terverifikasi dengan `psql` TLS klasik, pgx hybrid, dan pgbench smoke. Klien PG lain dan MySQL belum diuji/tersedia; `psql` lokal belum mendukung hybrid TLS `--require-pq`.
- `go.mod`, `internal/version`, dan helper `scripts/*.sh` sudah ada. `.githooks/` belum ada walau Makefile menyediakan target `hooks`; verifikasi dan selaraskan sebelum mengandalkannya.
- Struktur direktori di bawah adalah **target normatif** (item TODO "Struktur direktori sesuai AGENTS.md" belum dicentang). Jangan berasumsi paket sudah ada; verifikasi terhadap tree.
- Centang [TODO.md](TODO.md) bisa stale; percayai isi tree dan bukti pengujian, bukan centang semata.
- Checkout lokal mungkin tidak punya remote/branch yang diharapkan. Periksa status git sebelum menjalankan alur branch/push.
- Bahasa kerja: dokumen dan komentar kode dalam **Bahasa Indonesia**; ringkasan Inggris di `docs/en/`. Indeks semua dokumen: [docs/README.md](docs/README.md).

## Target tata letak

```text
cmd/icoriadb/        entrypoint CLI dan server
kv/                  API publik key-value (library embedded, lihat docs/EMBEDDED_API.md)
driver/              driver database/sql untuk mode embedded
internal/engine/     antarmuka Engine + implementasi LSM
internal/wal/        write-ahead log (framing record fisik dipakai bersama manifest)
internal/manifest/   log version set: VersionEdit, checkpoint, CURRENT
internal/memtable/   skiplist berbasis arena
internal/sstable/    format file, blok, index, filter
internal/bloom/      bloom/ribbon filter
internal/compaction/ penjadwal dan eksekutor compaction
internal/cache/      block cache (W-TinyLFU)
internal/mvcc/       timestamp, versi, GC
internal/txn/        transaksi, lock manager, deteksi deadlock
internal/sql/        lexer, parser, ast, planner, executor, catalog
internal/wire/pg/    protokol PostgreSQL v3
internal/wire/mysql/ protokol MySQL
internal/auth/       SCRAM, caching_sha2, RBAC
internal/crypto/     PQC, AEAD, KDF, keyring (satu-satunya pintu kripto)
internal/replication/ Raft dan log shipping
internal/backup/     snapshot, PITR
internal/metrics/    Prometheus, slow log, tracing
internal/config/     konfigurasi dan auto-tuning
internal/env/        abstraksi clock/rand/net (simulasi deterministik)
internal/vfs/        abstraksi filesystem (fault injection)
internal/version/    versi binary (diinjeksi lewat -ldflags)
internal/errs/       konstanta kode error
tests/               crash, sim, integration, compat, encryption, catalog
bench/               benchmark
specs/               spesifikasi TLA+
scripts/             helper CI (fuzz-short, check-links, check-commits)
docs/                dokumentasi
```

## Perintah

```bash
make check              # gerbang sebelum push: gofmt + vet + golangci-lint + test -race + fuzz-short
make build              # CGO_ENABLED=0, statis → bin/icoriadb (butuh go.mod + internal/version)
make test               # go test ./... -count=1
make race               # go test ./... -race -count=1
make fuzz-short         # fuzz 30 dtk per target (butuh scripts/fuzz-short.sh)
make bench              # benchmark mikro (-benchmem)
make hooks              # aktifkan .githooks (isi hook belum ada saat ini)
```

- `make crash-test` dan `make compat` masih stub (hanya echo TODO Fase 2/5).
- Satu paket: `go test ./internal/wal -run TestWAL_ -v`. Fuzz satu target: `go test ./internal/sstable -fuzz FuzzDecodeBlock -fuzztime 2m`.
- `make lint` melewati golangci-lint bila tidak terpasang lokal; CI tetap menjalankannya. Lokal bersih ≠ CI bersih.

## CI (.github/workflows/ci.yml) — konsekuensi wajib

Job: `lint`, `test` (linux-amd64/arm64, macOS), `race`, `fuzz-short`, `vuln` (govulncheck), `docs`, `secrets` (gitleaks), `commits`.

- Setiap commit wajib Conventional Commits + `Signed-off-by` (`git commit -s`) — divalidasi job `commits`.
- Setiap edit `*.md` harus lolos [.markdownlint.yaml](.markdownlint.yaml) dan tautan relatifnya valid (job `docs`).
- Go version dibaca CI dari `go.mod` (`go-version-file`).

## Aturan wajib

1. **Go minimal 1.26** (`go.mod` menetapkan 1.26; runtime CI mengikuti `go-version-file`). `CGO_ENABLED=0`. Binary harus statis.
2. **Dependency minim.** Allowlist: `cloudflare/circl` (jika stdlib belum cukup), `klauspost/compress`, `prometheus/client_golang` (atau implementasi tipis sendiri). Menambah dependency butuh ADR di `docs/DECISIONS.md`.
3. **Inti engine ditulis sendiri.** Dilarang memakai Pebble, RocksDB, Badger, BoltDB, atau SQLite sebagai storage.
4. **Semua I/O file lewat `internal/vfs`** agar bisa diuji dengan fault injection.
5. **Dilarang menciptakan kriptografi sendiri.** Pakai stdlib Go atau circl. Semua kripto hanya lewat `internal/crypto`. Lihat [docs/PQC.md](docs/PQC.md).
6. **Format on-disk wajib berversi** dan memiliki checksum (CRC32C) di setiap blok. Mengubah format butuh migrasi dan ADR.
7. **Memori:** hindari alokasi per-baris di jalur panas. Pakai arena, `sync.Pool`, dan `[]byte` besar. Hindari map/struct berpointer untuk data besar (beban GC).
8. **Concurrency:** setiap goroutine harus punya pemilik dan jalur shutdown (context). Lulus `-race`.
9. **Error:** bungkus dengan konteks (`fmt.Errorf("...: %w", err)`, cek dengan `errors.Is/As`), jangan `panic` di jalur data. Data korup harus terdeteksi dan dilaporkan, bukan diabaikan.
10. **Rahasia:** jangan log kunci, password, atau data pengguna. Kunci lewat tipe zeroize (tanpa `String()`), zeroize setelah dipakai.
11. **Lingkungan terabstraksi:** jangan memakai `time.Now`, `math/rand`, `net`, atau `os` langsung di jalur inti. Gunakan `internal/env` dan `internal/vfs` agar simulasi deterministik dan fault injection mungkin ([docs/SIMULATION_TESTING.md](docs/SIMULATION_TESTING.md), [docs/DEVELOPMENT.md](docs/DEVELOPMENT.md)).
12. **Konkurensi:** patuhi hirarki kunci dan aturan goroutine di [docs/CONCURRENCY_MODEL.md](docs/CONCURRENCY_MODEL.md). Goroutine selalu lewat `env.Go`.
13. **Protokol kritis** (WAL, commit, compaction, rotasi kunci, Raft) memiliki spesifikasi di `specs/` ([docs/FORMAL_SPECS.md](docs/FORMAL_SPECS.md)); ubah spec bersama kodenya.
14. **Enkripsi wajib default.** Dilarang menulis data pengguna plaintext ke disk ([docs/ENCRYPTION.md](docs/ENCRYPTION.md)).
15. **Kompatibilitas:** jangan ubah perilaku SQL/protokol standar. Fitur baru memakai prefix `icoria_` atau opsi `WITH (...)`.

## Definition of Done

- [ ] Test unit dan `-race` lulus (jalankan sendiri; jangan klaim tanpa bukti keluaran)
- [ ] Ada test baru untuk perilaku baru (termasuk kasus gagal)
- [ ] Fuzz test untuk parser/decoder baru (crash fuzz disimpan di `testdata/fuzz/` sebagai regresi)
- [ ] Crash test lulus bila menyentuh WAL/SSTable/manifest
- [ ] Benchmark tidak regresi >5% (atau dijustifikasi)
- [ ] Anggaran memori tidak terlampaui
- [ ] Dokumen terkait, `TODO.md`, dan `CHANGELOG.md` diperbarui pada PR yang sama
- [ ] Tidak ada rahasia di log, tidak ada TODO tersisa tanpa issue

## Gaya kode

- `gofmt -s`, `goimports`, paket kecil dan fokus, antarmuka didefinisikan di sisi pemakai.
- Tanpa variabel global mutabel; dependency lewat konstruktor; `context.Context` argumen pertama untuk operasi yang bisa lama.
- Test table-driven. Nama test: `TestXxx_kondisi_hasil`. Komentar menjelaskan **mengapa**, bukan apa.
- Commit: Conventional Commits (`feat(wal): ...`, `fix(sstable): ...`) + `Signed-off-by`.

## Cara bekerja sebagai agent

1. Baca dokumen terkait di `docs/` dan item di `TODO.md` sebelum menulis kode.
2. Fitur besar: buka issue/RFC dulu ([CONTRIBUTING.md](CONTRIBUTING.md)), jangan langsung koding.
3. Kerjakan **satu lapisan sampai teruji** sebelum lanjut ke lapisan atas (urutan fase: [docs/ROADMAP.md](docs/ROADMAP.md)).
4. Ubah sekecil mungkin, jelaskan keputusan desain di PR.
5. Bila spesifikasi ambigu, perbarui dokumen lebih dulu atau ajukan pertanyaan — jangan menebak untuk hal yang menyangkut durabilitas, keamanan, atau format data.
6. Centang item di `TODO.md` hanya jika Definition of Done terpenuhi.

## Aturan git dan push

Repositori: <https://github.com/Olyssara/IcoriaDB>. **Wajib** membaca [docs/GIT_WORKFLOW.md](docs/GIT_WORKFLOW.md). Ringkas:

- Kerja di branch (`feat/…`, `fix/…`), **tidak pernah push ke `main`**, tidak pernah force-push.
- Commit Conventional Commits + `Signed-off-by`, satu perubahan logis per commit, PR kecil (< 400 baris diff), isi template PR.
- Sebelum push: `make check`. Jangan klaim tes lulus tanpa menjalankannya.
- Perubahan perilaku/format/protokol/kripto memperbarui dokumen terkait, `TODO.md`, dan `CHANGELOG.md` pada PR yang sama.
- Jangan mengubah `.github/`, `.githooks/`, workflow rilis, atau pengaturan repo tanpa persetujuan eksplisit.
- Cantumkan di PR bahwa perubahan dibantu AI. Hasil wajib direview manusia (terutama crypto, durabilitas, format).

## Dokumen rujukan wajib per area

| Area | Baca dulu |
|---|---|
| File/format | docs/ON_DISK_FORMAT.md, docs/DATA_ENCODING.md |
| Error | docs/ERRORS.md |
| Batas | docs/LIMITS.md |
| Kripto | docs/PQC.md, docs/SECURITY.md, docs/THREAT_MODEL.md |
| Planner/SQL | docs/QUERY_PLANNER.md, docs/SQL_COMPATIBILITY.md |
| Versi/kompat | docs/VERSIONING.md |
| Konfigurasi/CLI | docs/CONFIG_REFERENCE.md, docs/CLI_REFERENCE.md |
| Katalog/view | docs/SYSTEM_CATALOG.md |
| Konkurensi | docs/CONCURRENCY_MODEL.md |
| Audit | docs/AUDIT_LOG.md |
| Kunci | docs/KEY_MANAGEMENT.md |
| Pengujian | docs/SIMULATION_TESTING.md, docs/FORMAL_SPECS.md |
| Rilis/rantai pasok | docs/RELEASE_PROCESS.md, docs/SUPPLY_CHAIN.md |

## Dilarang

- Mematikan `fsync` secara default, melonggarkan checksum, atau melewati verifikasi demi kecepatan.
- Menambah fitur yang menaikkan memori dasar tanpa opsi untuk mematikannya.
- Menulis kriptografi, RNG, atau perbandingan rahasia sendiri (gunakan `crypto/subtle`).
- Mengubah format file tanpa versi, migrasi, dan test kompatibilitas mundur.
