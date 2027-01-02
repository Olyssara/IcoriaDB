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
| lib/pq (Go) | L2 | ⚠️ sebagian | v1.12.3, uji dasar melalui `database/sql` |
| psycopg 3 (Python) | L3 | ⚠️ sebagian | 3.2.6, uji dasar, commit dan skenario L2 Python |
| psycopg2 (Python) | L3 | ⏳ | |
| asyncpg (Python) | L2 | ✅ | 0.30.0, uji dasar dan skenario L2 Python di bawah |
| node-postgres (`pg`) | L3 | ⚠️ sebagian | 8.23.1, uji dasar dan baca setelah restart |
| pgjdbc (Java) | L3 | ⚠️ sebagian | 42.7.7, uji dasar dengan `PreparedStatement` |
| Npgsql (.NET) | L2 | ⏳ | |
| sqlx / tokio-postgres (Rust) | L2 | ⏳ | |
| pg (Ruby), PDO_pgsql (PHP) | L2 | ⏳ | |

### Uji dasar lima driver

Uji manual lokal memakai TLS dengan sertifikat mandiri tanpa verifikasi
identitas server, SCRAM dan `--require-pq` nonaktif. Setiap driver memakai
satu koneksi dan menjalankan urutan berikut (sesuaikan placeholder driver):

```sql
BEGIN;
CREATE TABLE probe (id INT PRIMARY KEY, v TEXT);
INSERT INTO probe VALUES ($1, $2);       -- 1, 'old'
UPDATE probe SET v = $2 WHERE id = $1;   -- 1, 'new'
SELECT v FROM probe WHERE id = 1;        -- hasil 'new'
DELETE FROM probe WHERE id = 1;
ROLLBACK;
```

Pada uji terpisah, psycopg 3 melakukan `INSERT`, `SAVEPOINT`, `UPDATE`,
`ROLLBACK TO` lalu `COMMIT`. Setelah restart normal, node-postgres membaca
nilai sebelum `UPDATE`. Password salah dan pengguna tak dikenal ditolak
dengan `28P01` pada node-postgres.

### Skenario L2 Python

Jalankan `python3 scripts/pg-python.py` dari akar repo dengan psycopg 3 dan
asyncpg terpasang di lingkungan uji. Gunakan server khusus uji di `127.0.0.1`
dengan TLS tanpa kewajiban hybrid. Siapkan `PGPORT`, `PGDATABASE`, `PGUSER`
dan `PGPASSWORD` di lingkungan proses. Sertifikat server tidak diverifikasi.
Gunakan database kosong agar nama `icoria_probe` dan `icoria_probe_missing`
belum terpakai. Setiap driver membatalkan transaksi DDL di akhir uji.

Kedua driver memeriksa metadata `information_schema.columns` dan
`pg_catalog.pg_indexes` sebelum commit, nilai `UUID`, `NUMERIC`, `TIMESTAMP`
dan `BYTEA`, serta SQLSTATE `23505`, `23502`, `42P01` dan `25P02`.
Setiap kegagalan dipulihkan lewat `ROLLBACK TO` lalu nilai baris dibaca ulang.
Uji ini belum mencakup migrasi skema atau bulk load.

Transaksi SQL eksplisit dan implisit (`BEGIN`/`COMMIT`/`ROLLBACK`, savepoint
`SAVEPOINT`/`ROLLBACK TO`/`RELEASE`, DDL transaksional, isolasi
`SERIALIZABLE` dengan SSI, status `ReadyForQuery` `I`/`T`/`E`,
`SET TRANSACTION`, `SHOW transaction_isolation`, serta timeout idle/umur
transaksi) tersedia di wire protocol PostgreSQL.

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
