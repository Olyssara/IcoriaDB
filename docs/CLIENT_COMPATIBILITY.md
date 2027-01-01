# Kompatibilitas Klien

Matriks driver, ORM, GUI, dan alat yang menjadi target. Status mencerminkan uji aktual pada versi tercatat; belum diuji bukan klaim kompatibilitas. Tabel diperbarui lewat PR.

## Tingkat uji
| Level | Arti |
|---|---|
| L0 | Koneksi, TLS, autentikasi |
| L1 | CRUD, tipe dasar, prepared statement, transaksi |
| L2 | Introspeksi skema (katalog), tipe lanjutan, error code |
| L3 | Migrasi skema, DDL umum, bulk load |
| L4 | Suite uji resmi proyek klien (bila ada) |

Legenda status: ⏳ direncanakan · 🧪 sedang diuji · ✅ lolos · ⚠️ sebagian (lihat catatan) · ❌ tidak didukung

## Driver PostgreSQL
| Klien | Target | Status | Catatan |
|---|---|---|---|
| psql | L2 | ⚠️ sebagian | TLS klasik, DDL/query, katalog via SQL, fungsi sesi, `SHOW`/`SET`, `\dt`, `\d`/`\d+ <tabel>` (termasuk daftar indeks, `CHECK`, foreign key, dan referensi balik), `\di`, `\l`, `\du`, `\dn`, `\db`, serta `\ds`/`\dv`/`\dm` kosong lulus lewat rewrite katalog terbatas; trigger dan objek lain belum ditampilkan, hybrid ditolak build klien lokal |
| pgx (Go) | L2 | ✅ | pgx v5.14.0; TLS `X25519MLKEM768`, `channel_binding=require`, metadata katalog lulus; probe sementara |
| lib/pq (Go) | L2 | ⏳ | |
| psycopg 3 / psycopg2 (Python) | L3 | ⏳ | |
| asyncpg (Python) | L2 | ⏳ | Banyak pemakaian tipe biner |
| node-postgres (`pg`) | L3 | ⏳ | |
| pgjdbc (Java) | L3 | ⏳ | |
| Npgsql (.NET) | L2 | ⏳ | |
| sqlx / tokio-postgres (Rust) | L2 | ⏳ | |
| pg (Ruby), PDO_pgsql (PHP) | L2 | ⏳ | |

Transaksi SQL eksplisit dan implisit (`BEGIN`/`COMMIT`/`ROLLBACK`, savepoint
`SAVEPOINT`/`ROLLBACK TO`/`RELEASE`, DDL transaksional, isolasi
`SERIALIZABLE` dengan SSI, status `ReadyForQuery` `I`/`T`/`E`,
`SET TRANSACTION`, `SHOW transaction_isolation`, serta timeout idle/umur
transaksi) tersedia di wire protocol PostgreSQL; matriks di atas belum
diperbarui dengan uji transaksi/savepoint/migrasi klien nyata pada tahap 3–6
RFC 0005.

## Driver MySQL
| Klien | Target | Status | Catatan |
|---|---|---|---|
| mysql CLI | L2 | ⏳ | |
| go-sql-driver/mysql | L3 | ⏳ | Prioritas utama |
| mysql-connector-python, PyMySQL, mysqlclient | L2 | ⏳ | |
| mysql2 (Node) | L3 | ⏳ | |
| Connector/J (Java) | L3 | ⏳ | |
| MySqlConnector (.NET) | L2 | ⏳ | |
| mysqli / PDO_mysql (PHP) | L3 | ⏳ | WordPress/Laravel |
| mysql2 (Ruby) | L2 | ⏳ | |

## ORM dan query builder
| Klien | Protokol | Target | Status |
|---|---|---|---|
| GORM, sqlc, Ent, Bun (Go) | PG/MySQL | L3 | ⏳ |
| SQLAlchemy + Alembic | PG/MySQL | L3 | ⏳ |
| Django ORM | PG/MySQL | L3 | ⏳ |
| Prisma | PG/MySQL | L3 | ⏳ |
| TypeORM, Sequelize, Knex, Drizzle | PG/MySQL | L3 | ⏳ |
| Hibernate/JPA, jOOQ | PG/MySQL | L3 | ⏳ |
| Rails ActiveRecord | PG/MySQL | L3 | ⏳ |
| Laravel Eloquent | MySQL | L3 | ⏳ |
| Entity Framework Core | PG/MySQL | L3 | ⏳ |
| Diesel, SeaORM (Rust) | PG/MySQL | L2 | ⏳ |

## GUI dan BI
| Alat | Target | Status | Catatan |
|---|---|---|---|
| DBeaver | L2 | ⏳ | Metadata via `information_schema` |
| pgAdmin | L1 | ⚠️ direncanakan sebagian | Banyak panel memakai katalog internal PG |
| TablePlus, DataGrip | L2 | ⏳ | |
| Adminer, phpMyAdmin, MySQL Workbench | L1-L2 | ⏳ | |
| Metabase, Grafana, Superset | L2 | ⏳ | |

## Alat migrasi dan operasional
| Alat | Status | Catatan |
|---|---|---|
| Flyway, Liquibase, golang-migrate, Atlas | ⏳ L3 | |
| pgbench | ✅ L0 | pgbench 15.20; 5/5 transaksi smoke `SELECT 1`, bukan benchmark performa |
| sysbench | ⏳ | Belum diuji |
| pgloader | ⏳ | Sumber PG/MySQL → IcoriaDB |
| pg_dump / pg_restore | ❌ awal | Butuh katalog internal luas; pakai `icoriadb dump` |
| pg_basebackup, replikasi logis/fisik PG | ❌ | Memakai mekanisme IcoriaDB sendiri |
| Debezium / CDC | ❌ awal | Backlog (change streams) |
| mysqldump | ⚠️ | Untuk data (`--no-create-info`), skema perlu pengecekan |
| pgBouncer/ProxySQL | ⚠️ | Tidak diperlukan, kompat pada mode sederhana |

## Cara menambah entri
1. Tulis uji di `tests/compat/<klien>/` (jalankan terhadap container IcoriaDB).
2. Catat versi klien minimum dan perilaku yang berbeda.
3. Perbarui tabel ini lewat PR (CI dapat menghasilkan laporan).

## Kebijakan
- Perilaku non-standar yang dibutuhkan klien populer boleh ditambahkan **di belakang flag kompatibilitas** bila tidak melanggar semantik SQL.
- Ketidakcocokan dicatat di [SQL_DIALECT_DIFFERENCES](SQL_DIALECT_DIFFERENCES.md).
- Rilis tidak diblokir klien L4, tetapi regresi L1-L3 pada klien prioritas memblokir rilis.
