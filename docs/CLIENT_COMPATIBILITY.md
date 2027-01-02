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
| psql | L2 | ⚠️ sebagian | 17.12: TLS klasik, DDL/query, `\dt`, `\d`/`\d+ <tabel>` (indeks, `CHECK`, foreign key dan referensi balik), `\di`, `\l`, `\du`, `\dn`, `\db`, `\dp`, `\df`, `\dT`, `\dL`, `\do`, `\dx`, `\dF`. Katalog terbatas; `\ds`, `\dv`, `\dm` tidak menemukan relasi. TLS hybrid belum diuji pada klien ini. |
| pgx (Go) | L2 | ✅ | pgx v5.14.0; TLS `X25519MLKEM768`, `channel_binding=require`, metadata katalog lulus; probe sementara |
| lib/pq (Go) | L2 | ✅ | v1.12.3, `database/sql`, L2 dan migrasi indeks |
| psycopg 3 (Python) | L3 | ✅ | 3.2.6, L2, migrasi indeks dan COPY teks |
| psycopg2 (Python) | L3 | ⏳ | |
| asyncpg (Python) | L2 | ✅ | 0.30.0, uji dasar dan skenario L2 Python di bawah |
| node-postgres (`pg`) | L3 | ✅ | 8.23.1, L2, migrasi indeks dan COPY teks via pg-copy-streams 7.0.0 |
| pgjdbc (Java) | L3 | ✅ | 42.7.7, L2, migrasi indeks dan COPY teks via `CopyManager` |
| Npgsql (.NET) | L2 | ⏳ | |
| sqlx / tokio-postgres (Rust) | L2 | ⏳ | |
| pg (Ruby), PDO_pgsql (PHP) | L2 | ⏳ | |

### Filter nama psql

Pada psql 17.12, `\dt accounts`, `\dt public.*`, `\di entries_*` dan
`\d audit.accounts` membatasi hasil menurut nama dan skema. `\d "Mixed"`
mempertahankan kapitalisasi kolom dan indeks. Tanpa skema, hanya `public`
yang terlihat. Pola ekspresi reguler umum belum didukung.
`\dp` mengembalikan kolom hak akses dan kebijakan kosong; RBAC belum tersedia.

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
serta `icoria_bulk` belum terpakai. Setiap driver membatalkan transaksi DDL di akhir uji.

Kedua driver memeriksa metadata `information_schema.columns` dan
`pg_catalog.pg_indexes` sebelum commit, nilai `UUID`, `NUMERIC`, `TIMESTAMP`
dan `BYTEA`, serta SQLSTATE `23505`, `23502`, `42P01` dan `25P02`.
Setiap kegagalan dipulihkan lewat `ROLLBACK TO` lalu nilai baris dibaca ulang.

### Introspeksi, migrasi indeks dan COPY

Uji manual node-postgres, pgjdbc dan lib/pq memeriksa tipe kolom lewat
`information_schema.columns`, indeks lewat `pg_catalog.pg_indexes`, nilai
empat tipe dan empat SQLSTATE yang sama dengan skenario Python. Setelah
`CREATE UNIQUE INDEX` pada tabel berisi data, rollback mengembalikan jumlah
indeks semula. Setelah pembuatan ulang dan commit, koneksi baru menemukan
baris lama lewat predikat UUID dan menolak duplikat dengan `23505`.

Untuk L3, psycopg 3, node-postgres dan pgjdbc masing-masing mengimpor 5.000
baris UTF-8 lewat `COPY FROM STDIN` segera setelah `CREATE TABLE` dalam
transaksi yang sama. Hasil `COPY (SELECT ... ORDER BY id) TO STDOUT` cocok
dengan masukan. Skenario psycopg 3 di `scripts/pg-python.py` juga membuat
indeks unik setelah impor, membatalkannya lewat savepoint dan membuatnya
kembali. Cakupan migrasi terbatas pada tabel dan indeks; `ALTER TABLE`,
alat migrasi ORM dan suite resmi driver belum diuji.

Transaksi SQL eksplisit dan implisit (`BEGIN`/`COMMIT`/`ROLLBACK`, savepoint
`SAVEPOINT`/`ROLLBACK TO`/`RELEASE`, DDL transaksional, isolasi
`SERIALIZABLE` dengan SSI, status `ReadyForQuery` `I`/`T`/`E`,
`SET TRANSACTION`, `SHOW transaction_isolation`, serta timeout idle/umur
transaksi) tersedia di wire protocol PostgreSQL.

## Driver MySQL

Setelah v0.5.0, `start --mysql-listen 127.0.0.1:3306` membuka port tambahan
yang nonaktif secara default. Kedua protokol memakai akun dan sertifikat yang
sama; pastikan SAN sertifikat mencakup alamat yang dipakai klien. Urutannya:
HandshakeV10, SSLRequest, TLS 1.3, HandshakeResponse41,
permintaan autentikasi penuh `caching_sha2_password`, password berakhiran
NUL, lalu OK atau ERR. Klien harus memverifikasi sertifikat server. Opsi
hybrid mewajibkan X25519MLKEM768; MySQL tidak menyediakan SCRAM channel binding.

Server selalu meminta autentikasi penuh dalam TLS dan memakai verifier SCRAM
yang ada. Tidak ada cache password, autentikasi RSA tanpa TLS, fallback
`mysql_native_password`, kompresi atau pemilihan database saat login.
Tenggat handshake 10 detik. Batas muatan per paket 64 KiB termasuk byte
perintah atau terminator password. Paket masuk terlalu besar menutup koneksi.

`COM_QUERY` menerima satu pernyataan autocommit: `SELECT` tanpa kunci,
`INSERT`/`UPDATE`/`DELETE` tanpa `RETURNING`, serta `CREATE`/`DROP` tabel
dan indeks. Hasil memakai protokol teks dengan metadata `VAR_STRING`,
boolean `0`/`1`, `NULL` terpisah dan batas 64 KiB per baris terenkode.
`COM_PING`, `COM_QUIT` dan [prepared statement biner](PREPARED_STATEMENTS.md)
tersedia. Transaksi eksplisit, `SET`, `SHOW` dan paket multi-pernyataan
belum tersedia.

Uji gabungan dengan listener #102 dan `go-sql-driver/mysql` v1.11.0:
`Prepare` untuk `INSERT` dan `SELECT`, eksekusi berulang, UTF-8, `NULL`,
string kosong, teks 18.000 byte dengan `MaxAllowedPacket=4096` dan `Close`.

| Klien | Target | Status | Catatan |
|---|---|---|---|
| mysql CLI | L2 | ⏳ | |
| go-sql-driver/mysql | L3 | ⚠️ sebagian | v1.11.0: TLS dengan verifikasi sertifikat, login valid dan salah, ping, `CREATE TABLE`, `INSERT`, `RowsAffected`, duplikat 1062, `SELECT` dan pertukaran data UTF-8 dua arah dengan `psql`. |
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
| pgbench | ✅ L0 | 15.20: 5/5 `SELECT 1`. 17.12: 4 klien × 50 transaksi prepared `BEGIN; UPDATE accounts SET balance=balance+1 WHERE id=1; SELECT balance FROM accounts WHERE id=1; COMMIT;`, 0 gagal dan saldo 0 → 200. Skrip khusus, bukan beban TPC-B. |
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
