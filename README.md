# IcoriaDB

[![CI](https://github.com/Olyssara/IcoriaDB/actions/workflows/ci.yml/badge.svg)](https://github.com/Olyssara/IcoriaDB/actions/workflows/ci.yml)
[![CodeQL](https://github.com/Olyssara/IcoriaDB/actions/workflows/codeql.yml/badge.svg)](https://github.com/Olyssara/IcoriaDB/actions/workflows/codeql.yml)
![Status](https://img.shields.io/badge/status-pre--alpha%20(design)-orange)
![Go](https://img.shields.io/badge/Go-1.24%2B-00ADD8)

> Database relasional **buatan sendiri dari nol dengan Go**: satu binary, ringan, tahan banting, bisa diakses driver **PostgreSQL maupun MySQL**, dengan keamanan **post-quantum (PQC)** sejak awal.

**Repositori:** <https://github.com/Olyssara/IcoriaDB>

**Status: pre-alpha (fase desain).** Dokumen menjelaskan visi versi penuh. Yang sudah ada saat ini adalah dokumentasi dan kerangka repo. Server belum berjalan. Status per fitur: [ROADMAP](docs/ROADMAP.md) dan [TODO](TODO.md).

## Mengapa IcoriaDB

| Keunggulan | Penjelasan |
|---|---|
| **Satu binary, zero-config** | `icoriadb start` langsung jalan. Tanpa dependency, tanpa cgo, tanpa pooler eksternal. |
| **Hemat RAM** | Anggaran memori tetap dan terukur. Target: stabil di server 1 vCPU / 512 MB. |
| **Dua ekosistem, satu server** | Protokol PostgreSQL **dan** MySQL. Driver, ORM, dan GUI yang ada langsung bisa dipakai. |
| **Tahan write/read ribuan sekaligus** | LSM-tree + group commit, goroutine per koneksi dengan backpressure. |
| **Tanpa maintenance manual** | GC versi MVCC otomatis (tanpa VACUUM), backup online, PITR. |
| **Post-quantum security** | TLS hybrid ML-KEM, kunci data dibungkus ML-KEM, tanda tangan ML-DSA untuk backup/audit/rilis. |
| **Observability bawaan** | Metrics Prometheus, slow query log, dashboard web opsional. |
| **Kelas enterprise** | MVCC, RBAC, RLS, audit bertanda tangan, replikasi Raft, kepatuhan terpetakan. |

## Pemakaian (target UX)

```bash
icoriadb start --data ./data

psql "host=localhost port=5432 user=icoria dbname=main"     # klien PostgreSQL
mysql -h 127.0.0.1 -P 3306 -u icoria -p main                 # klien MySQL
```

```sql
CREATE TABLE users (id BIGINT PRIMARY KEY, email TEXT UNIQUE NOT NULL, created_at TIMESTAMPTZ DEFAULT now());
INSERT INTO users (id, email) VALUES (1, 'a@b.com');
SELECT * FROM users WHERE id = 1;
```

SQL standar, driver yang sama, tanpa adaptasi. Fitur khas IcoriaDB bersifat **opsional** dan berawalan `icoria_`. Panduan 5 menit: [QUICKSTART](docs/QUICKSTART.md).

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
- Aturan lengkap: **[docs/GIT_WORKFLOW.md](docs/GIT_WORKFLOW.md)** · panduan: [CONTRIBUTING.md](CONTRIBUTING.md) · agent AI: [AGENTS.md](AGENTS.md)

## Peta dokumen

Indeks lengkap: **[docs/README.md](docs/README.md)** · English: [docs/en/](docs/en/README.md)

### Mulai

| Dokumen | Isi |
|---|---|
| [QUICKSTART](docs/QUICKSTART.md) | Tutorial 5 menit |
| [FAQ](docs/FAQ.md) | Pertanyaan umum |
| [SQL_REFERENCE](docs/SQL_REFERENCE.md) | Referensi sintaks dan fungsi |
| [APPLICATION_GUIDE](docs/APPLICATION_GUIDE.md) | Praktik terbaik untuk pengembang aplikasi |
| [MIGRATION](docs/MIGRATION.md) | Pindah dari PostgreSQL/MySQL/MariaDB |
| [COMPARISON](docs/COMPARISON.md) | Perbandingan dengan MariaDB dan PostgreSQL |
| [VISION](docs/VISION.md) | Visi dan non-tujuan |
| [GLOSSARY](docs/GLOSSARY.md) | Istilah |

### Referensi

| Dokumen | Isi |
|---|---|
| [CONFIG_REFERENCE](docs/CONFIG_REFERENCE.md) | Semua parameter konfigurasi |
| [CLI_REFERENCE](docs/CLI_REFERENCE.md) | Semua perintah CLI |
| [SYSTEM_CATALOG](docs/SYSTEM_CATALOG.md) | View `icoria_*` dan katalog kompatibilitas |
| [ADMIN_API](docs/ADMIN_API.md) | Admin HTTP API |
| [ERRORS](docs/ERRORS.md) | Kode error dan pemetaan SQLSTATE/MySQL |
| [LIMITS](docs/LIMITS.md) | Batasan sistem |
| [EMBEDDED_API](docs/EMBEDDED_API.md) | Memakai engine sebagai library Go |
| [CLIENT_COMPATIBILITY](docs/CLIENT_COMPATIBILITY.md) | Matriks driver/ORM/GUI |
| [SQL_COMPATIBILITY](docs/SQL_COMPATIBILITY.md) · [SQL_DIALECT_DIFFERENCES](docs/SQL_DIALECT_DIFFERENCES.md) | Dialek dan perbedaan |
| [PROTOCOLS](docs/PROTOCOLS.md) | Wire protocol PostgreSQL dan MySQL |

### Desain inti

| Dokumen | Isi |
|---|---|
| [ARCHITECTURE](docs/ARCHITECTURE.md) | Arsitektur keseluruhan |
| [STORAGE_ENGINE](docs/STORAGE_ENGINE.md) | LSM: WAL, memtable, SSTable, compaction |
| [ON_DISK_FORMAT](docs/ON_DISK_FORMAT.md) | Format byte-level semua file |
| [DATA_ENCODING](docs/DATA_ENCODING.md) | Encoding key/baris/tipe, skema, collation |
| [TRANSACTIONS_MVCC](docs/TRANSACTIONS_MVCC.md) | Transaksi, isolasi, GC |
| [QUERY_PLANNER](docs/QUERY_PLANNER.md) | Planner, statistik, executor |
| [CONCURRENCY_MODEL](docs/CONCURRENCY_MODEL.md) | Model konkurensi dan hirarki kunci |
| [PERFORMANCE_MEMORY](docs/PERFORMANCE_MEMORY.md) | Anggaran memori |
| [REPLICATION_HA](docs/REPLICATION_HA.md) | Replikasi dan HA |
| [EXTENSIONS](docs/EXTENSIONS.md) · [MULTI_TENANCY](docs/MULTI_TENANCY.md) · [DATA_LIFECYCLE](docs/DATA_LIFECYCLE.md) | Ekstensi, multi-tenant, siklus data |

### Keamanan dan kepatuhan

| Dokumen | Isi |
|---|---|
| [SECURITY (sistem)](docs/SECURITY.md) | Model ancaman, auth, RBAC, audit |
| [ENCRYPTION](docs/ENCRYPTION.md) | Enkripsi data: cakupan, kunci, batas, pengujian |
| [PQC](docs/PQC.md) | Kriptografi post-quantum |
| [KEY_MANAGEMENT](docs/KEY_MANAGEMENT.md) | Siklus hidup kunci, escrow, upacara kunci |
| [AUDIT_LOG](docs/AUDIT_LOG.md) | Spesifikasi audit log bertanda tangan |
| [THREAT_MODEL](docs/THREAT_MODEL.md) | STRIDE per komponen |
| [SECURITY_HARDENING](docs/SECURITY_HARDENING.md) | Hardening server/kontainer |
| [PQC_MIGRATION](docs/PQC_MIGRATION.md) | Playbook penggantian algoritma |
| [SUPPLY_CHAIN](docs/SUPPLY_CHAIN.md) | SBOM, SLSA, build reproducible |
| [COMPLIANCE](docs/COMPLIANCE.md) · [PRIVACY](docs/PRIVACY.md) | Kepatuhan dan privasi/telemetri |
| [SECURITY.md (kebijakan)](SECURITY.md) | Pelaporan kerentanan |

### Operasional

| Dokumen | Isi |
|---|---|
| [CONFIGURATION_CLI](docs/CONFIGURATION_CLI.md) · [DEPLOYMENT](docs/DEPLOYMENT.md) | Konfigurasi, instalasi, upgrade |
| [TUNING](docs/TUNING.md) · [CAPACITY_PLANNING](docs/CAPACITY_PLANNING.md) | Tuning dan kapasitas |
| [OBSERVABILITY](docs/OBSERVABILITY.md) · [SLO](docs/SLO.md) | Metrics, log, target layanan |
| [BACKUP_RECOVERY](docs/BACKUP_RECOVERY.md) · [DISASTER_RECOVERY](docs/DISASTER_RECOVERY.md) | Backup, PITR, DR |
| [TROUBLESHOOTING](docs/TROUBLESHOOTING.md) · [RUNBOOK](docs/RUNBOOK.md) | Diagnosis dan insiden |

### Kualitas dan rekayasa

| Dokumen | Isi |
|---|---|
| [TESTING_QUALITY](docs/TESTING_QUALITY.md) | Strategi pengujian |
| [SIMULATION_TESTING](docs/SIMULATION_TESTING.md) | Simulasi deterministik |
| [FORMAL_SPECS](docs/FORMAL_SPECS.md) | Spesifikasi TLA+ |
| [BENCHMARKS](docs/BENCHMARKS.md) | Metodologi benchmark |
| [DEVELOPMENT](docs/DEVELOPMENT.md) | Panduan pengembangan |

### Proyek dan proses

| Dokumen | Isi |
|---|---|
| [ROADMAP](docs/ROADMAP.md) · [TODO](TODO.md) | Fase dan tugas |
| [DECISIONS](docs/DECISIONS.md) · [RFC](docs/rfcs/README.md) · [Postmortem](docs/postmortems/README.md) | Keputusan, RFC, postmortem |
| [VERSIONING](docs/VERSIONING.md) · [RELEASE_PROCESS](docs/RELEASE_PROCESS.md) | Versi dan rilis |
| [GIT_WORKFLOW](docs/GIT_WORKFLOW.md) | Aturan git dan push |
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
