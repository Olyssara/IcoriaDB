# IcoriaDB

[![CI](https://github.com/Olyssara/IcoriaDB/actions/workflows/ci.yml/badge.svg)](https://github.com/Olyssara/IcoriaDB/actions/workflows/ci.yml)
[![CodeQL](https://github.com/Olyssara/IcoriaDB/actions/workflows/codeql.yml/badge.svg)](https://github.com/Olyssara/IcoriaDB/actions/workflows/codeql.yml)
![Status](https://img.shields.io/badge/status-v0.2%20(pre--alpha)-orange)
![Go](https://img.shields.io/badge/Go-1.26%2B-00ADD8)

> Database relasional **buatan sendiri dari nol dengan Go**: satu binary, ringan, tahan banting, bisa diakses driver **PostgreSQL maupun MySQL**, dengan keamanan **post-quantum (PQC)** sejak awal.

**Repositori:** <https://github.com/Olyssara/IcoriaDB>

**Status: pre-alpha — rilis 0.2 (engine KV embedded + server PostgreSQL awal).** Engine LSM key-value di paket `kv/` dapat dipakai sebagai library Go. CLI menjalankan server PostgreSQL awal dengan TLS/SCRAM dan subset SQL; interop terverifikasi dengan `psql` TLS klasik, pgx TLS hybrid wajib, dan `pgbench` smoke, termasuk fungsi sesi serta `SHOW`/`SET` terbatas. Tersedia `pg_catalog.pg_tables` dan subset baca-saja `information_schema.schemata/tables/columns`; `psql` `\dt` dan `\d <tabel>` didukung terbatas, sedangkan `\d+` dan `\l` belum. Transaksi SQL eksplisit dan implisit (`BEGIN`/`START TRANSACTION`/`COMMIT`/`ROLLBACK`, savepoint SQL, DDL transaksional, level `READ COMMITTED`/`REPEATABLE READ`/`SERIALIZABLE` dengan SSI, `READ ONLY`, `SET TRANSACTION`, `SHOW transaction_isolation`, batas umur/ukuran transaksi, dan pengawas idle) tersedia. Protokol MySQL belum tersedia. Enkripsi at-rest wajib secara default; operator harus menyediakan master key dan password bootstrap pada first run. Status per fitur: [TODO](TODO.md).

## Mengapa IcoriaDB

| Keunggulan | Penjelasan |
|---|---|
| **Satu binary** | Server PostgreSQL berjalan dari `icoriadb start`; first run perlu master key dan password file. |
| **Hemat RAM** | Anggaran memori tetap dan terukur. Target: stabil di server 1 vCPU / 512 MB. |
| **Dua ekosistem, satu server** | Protokol PostgreSQL **dan** MySQL. Driver, ORM, dan GUI yang ada langsung bisa dipakai. |
| **Tahan write/read ribuan sekaligus** | LSM-tree + group commit, goroutine per koneksi dengan backpressure. |
| **Tanpa maintenance manual** | GC versi MVCC otomatis (tanpa VACUUM), backup online, PITR. |
| **Post-quantum security** | TLS hybrid ML-KEM, kunci data dibungkus ML-KEM, tanda tangan ML-DSA untuk backup/audit/rilis. |
| **Observability bawaan** | Metrics Prometheus, slow query log, dashboard web opsional. |
| **Kelas enterprise** | MVCC, RBAC, RLS, audit bertanda tangan, replikasi Raft, kepatuhan terpetakan. |

## Pemakaian (target UX)

```bash
icoriadb start --data ./data --key-file ./master.key --password-file ./password

psql "host=localhost port=5432 user=icoria dbname=postgres sslmode=require" # klien PostgreSQL
mysql -h 127.0.0.1 -P 3306 -u icoria -p main                              # belum tersedia
```

Pada first run, `master.key` harus berupa 32 byte berizin `0400` di luar data dir; password file juga harus berizin `0400`. Setelah bootstrap verifier tersimpan, `--password-file` tidak diperlukan untuk restart. Default TLS self-signed; gunakan `psql` dengan `sslmode=require`. `--require-pq` mewajibkan TLS hybrid `X25519MLKEM768` dan klien SCRAM channel binding. Batas transaksi dapat disetel dengan `--max-txn-age`, `--idle-in-transaction-timeout`, `--txn-max-writes`, dan `--txn-max-bytes`; nilai `0` menonaktifkan batas waktu/ukuran yang bersangkutan.

```sql
CREATE TABLE users (id BIGINT PRIMARY KEY, email TEXT UNIQUE NOT NULL, created_at TIMESTAMPTZ DEFAULT now());
INSERT INTO users (id, email) VALUES (1, 'a@b.com');
SELECT * FROM users WHERE id = 1;
```

SQL PostgreSQL masih subset; periksa [TODO](TODO.md) sebelum mengandalkan kompatibilitas klien penuh. Fitur khas IcoriaDB bersifat **opsional** dan berawalan `icoria_`.

## Memulai pengembangan

```bash
git clone https://github.com/Olyssara/IcoriaDB.git && cd IcoriaDB
make hooks     # aktifkan git hooks
make check     # fmt + vet + lint + test -race + fuzz singkat
make build     # bin/icoriadb
```

## Aturan push dan kontribusi (ringkas)

- **Jangan push langsung ke `main`.** Alurnya: branch → commit → Pull Request → CI hijau → review → squash merge.
- Commit mengikuti **Conventional Commits**, memakai `Signed-off-by` (`git commit -s`), dan ditandatangani.
- Jalankan `make check` sebelum push. Perbarui dokumen, `TODO.md`, dan `CHANGELOG.md` pada PR yang sama.
- Perubahan di area sensitif (crypto, auth, WAL, SSTable, format) wajib 2 review.
- Aturan lengkap: **docs/GIT_WORKFLOW.md** · panduan: [CONTRIBUTING.md](CONTRIBUTING.md) · agent AI: [AGENTS.md](AGENTS.md)

## Peta dokumen

Indeks lengkap: **docs/README.md** · English: docs/en/

### Mulai

| Dokumen | Isi |
|---|---|
| QUICKSTART | Tutorial 5 menit |
| FAQ | Pertanyaan umum |
| SQL_REFERENCE | Referensi sintaks dan fungsi |
| APPLICATION_GUIDE | Praktik terbaik untuk pengembang aplikasi |
| MIGRATION | Pindah dari PostgreSQL/MySQL/MariaDB |
| COMPARISON | Perbandingan dengan MariaDB dan PostgreSQL |
| VISION | Visi dan non-tujuan |
| GLOSSARY | Istilah |

### Referensi

| Dokumen | Isi |
|---|---|
| CONFIG_REFERENCE | Semua parameter konfigurasi |
| CLI_REFERENCE | Semua perintah CLI |
| SYSTEM_CATALOG | View `icoria_*` dan katalog kompatibilitas |
| ADMIN_API | Admin HTTP API |
| ERRORS | Kode error dan pemetaan SQLSTATE/MySQL |
| LIMITS | Batasan sistem |
| EMBEDDED_API | Memakai engine sebagai library Go |
| CLIENT_COMPATIBILITY | Matriks driver/ORM/GUI |
| SQL_COMPATIBILITY · SQL_DIALECT_DIFFERENCES | Dialek dan perbedaan |
| PROTOCOLS | Wire protocol PostgreSQL dan MySQL |

### Desain inti

| Dokumen | Isi |
|---|---|
| ARCHITECTURE | Arsitektur keseluruhan |
| STORAGE_ENGINE | LSM: WAL, memtable, SSTable, compaction |
| ON_DISK_FORMAT | Format byte-level semua file |
| DATA_ENCODING | Encoding key/baris/tipe, skema, collation |
| TRANSACTIONS_MVCC | Transaksi, isolasi, GC |
| QUERY_PLANNER | Planner, statistik, executor |
| PREPARED_STATEMENTS | Prepared statement API dan SQL-level |
| CONCURRENCY_MODEL | Model konkurensi dan hirarki kunci |
| PERFORMANCE_MEMORY | Anggaran memori |
| REPLICATION_HA | Replikasi dan HA |
| EXTENSIONS · MULTI_TENANCY · DATA_LIFECYCLE | Ekstensi, multi-tenant, siklus data |

### Keamanan dan kepatuhan

| Dokumen | Isi |
|---|---|
| SECURITY (sistem) | Model ancaman, auth, RBAC, audit |
| ENCRYPTION | Enkripsi data: cakupan, kunci, batas, pengujian |
| PQC | Kriptografi post-quantum |
| KEY_MANAGEMENT | Siklus hidup kunci, escrow, upacara kunci |
| AUDIT_LOG | Spesifikasi audit log bertanda tangan |
| THREAT_MODEL | STRIDE per komponen |
| SECURITY_HARDENING | Hardening server/kontainer |
| PQC_MIGRATION | Playbook penggantian algoritma |
| SUPPLY_CHAIN | SBOM, SLSA, build reproducible |
| COMPLIANCE · PRIVACY | Kepatuhan dan privasi/telemetri |
| [SECURITY.md (kebijakan)](SECURITY.md) | Pelaporan kerentanan |

### Operasional

| Dokumen | Isi |
|---|---|
| CONFIGURATION_CLI · DEPLOYMENT | Konfigurasi, instalasi, upgrade |
| TUNING · CAPACITY_PLANNING | Tuning dan kapasitas |
| OBSERVABILITY · SLO | Metrics, log, target layanan |
| BACKUP_RECOVERY · DISASTER_RECOVERY | Backup, PITR, DR |
| TROUBLESHOOTING · RUNBOOK | Diagnosis dan insiden |

### Kualitas dan rekayasa

| Dokumen | Isi |
|---|---|
| TESTING_QUALITY | Strategi pengujian |
| SIMULATION_TESTING | Simulasi deterministik |
| FORMAL_SPECS | Spesifikasi TLA+ |
| BENCHMARKS | Metodologi benchmark |
| DEVELOPMENT | Panduan pengembangan |

### Proyek dan proses

| Dokumen | Isi |
|---|---|
| ROADMAP · [TODO](TODO.md) | Fase dan tugas |
| DECISIONS · RFC · Postmortem | Keputusan, RFC, postmortem |
| VERSIONING · RELEASE_PROCESS | Versi dan rilis |
| GIT_WORKFLOW | Aturan git dan push |
| [CONTRIBUTING](CONTRIBUTING.md) · [GOVERNANCE](GOVERNANCE.md) · [CODE_OF_CONDUCT](CODE_OF_CONDUCT.md) · [SUPPORT](SUPPORT.md) · [CHANGELOG](CHANGELOG.md) · [AGENTS](AGENTS.md) | Komunitas |

## Prinsip

1. **Benar dulu, cepat kemudian.** Data tidak boleh hilang atau rusak.
2. **Kompatibel dulu, unik kemudian.** Jangan paksa pengguna belajar ulang.
3. **Aman secara default.** Crypto agility, tanpa crypto buatan sendiri.
4. **Ringan secara terukur.** Setiap fitur lolos anggaran memori dan benchmark.

## Keamanan

Laporkan kerentanan secara privat lewat [Security Advisories](https://github.com/Olyssara/IcoriaDB/security/advisories/new). Jangan buka issue publik. Detail: [SECURITY.md](SECURITY.md).

## Lisensi

Belum dipilih (ADR-0010). Sampai [LICENSE](LICENSE) diganti dengan teks lisensi resmi, semua hak dilindungi.
