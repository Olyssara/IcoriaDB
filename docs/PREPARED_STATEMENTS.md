# Prepared Statement SQL

Dokumen ini menjelaskan prepared statement di `internal/sql` (lihat ADR-0031).
Fitur ini tersedia lewat API Go `Session.Prepare`/`PreparedStatement.Execute`,
pernyataan SQL `PREPARE`/`EXECUTE`/`DEALLOCATE`, PostgreSQL Extended Query
(`internal/wire/pg`, lihat ADR-0044) dan protokol biner MySQL.

## Parameter biner MySQL

`COM_STMT_PREPARE` menerima satu `SELECT` tanpa kunci atau DML tanpa
`RETURNING` dalam mode autocommit. Gunakan `?` sebagai parameter.
Maksimal 64 statement per koneksi dan 1.024 parameter per statement.
Hasil `COM_STMT_EXECUTE` memakai metadata `VAR_STRING`, header `0x00`,
bitmap NULL dengan offset dua bit dan nilai berawalan panjang.

`COM_STMT_SEND_LONG_DATA` menambahkan potongan per parameter hingga total
1 MiB per koneksi. Setiap paket tetap dibatasi 64 KiB. Kesalahan pengiriman
potongan dilaporkan saat eksekusi. Data sementara dilepas setelah eksekusi
(termasuk gagal), `COM_STMT_RESET` atau `COM_STMT_CLOSE`. Reset mempertahankan
ID dan tipe tersimpan; close menghapus statement tanpa balasan.

Decoder `COM_STMT_EXECUTE` (#103) menerima bitmap NULL tanpa offset dan
pasangan tipe/flag untuk setiap parameter. Tipe dapat dipakai ulang setelah
paket valid. Nilai harus dikirim ulang setiap kali. Integer harus muat di
`int64`. Nilai FLOAT dan DOUBLE dikonversi ke NUMERIC; NaN dan tak hingga
ditolak. Parameter DECIMAL
dibatasi 128 byte. String memakai UTF-8 dan BLOB memakai byte mentah.
Tipe temporal biner, atribut kueri dan cursor belum didukung.

## API Go

```go
sess, err := sql.NewSession(catalog, store)
ps, err := sess.Prepare(
    "SELECT id, nama FROM barang WHERE kategori = $1 AND harga >= $2 ORDER BY id",
    sql.Postgres,
)
res, err := ps.Execute(ctx, sql.NewTextValue("buah"), sql.NewIntValue(100))
```

- `Session.Prepare(src, dialect)` memparse tepat satu pernyataan
  `SELECT`/`INSERT`/`UPDATE`/`DELETE`; pernyataan lain ditolak `IC3012`.
- `PreparedStatement` immutable setelah dibuat dan aman dieksekusi ulang
  maupun secara bersamaan dari beberapa goroutine.
- Metadata: `SQL()` (teks asli API-level), `Dialect()`, `ParameterCount()`,
  dan `ParameterTypes()` (salinan tipe deklarasi, atau `nil`).
- `PreparedStatement.Describe()` mengembalikan `[]ResultColumn{Name, Type}`
  untuk hasil pernyataan (proyeksi `SELECT` dan `RETURNING`; `nil` untuk DML
  tanpa `RETURNING`). `DescribeWithParameterTypes(types)` menghitung ulang
  metadata bila tipe parameter diketahui, dan `InferParameterTypes()`
  menyimpulkan `[]ColumnType` dari deklarasi `PREPARE`, posisi parameter pada
  skema (nilai `INSERT`/`UPDATE`/`WHERE`/`JOIN`), atau `CAST($n AS ...)`;
  tipe yang tidak dapat ditentukan secara statis tetap `DataTypeUnknown`.
  `Session.Describe(stmt)` menyediakan metadata yang sama untuk AST hasil
  `sql.Parse` (dipakai Simple Query).
- `Execute(ctx, params...)` menolak jumlah parameter yang tidak cocok dengan
  `IC3010`, menyalin nilai masukan, lalu menjalankan pernyataan dengan
  parameter terikat. Kegagalan parameter tidak menulis apa pun.

## Placeholder dan tipe parameter

- Dialek PostgreSQL memakai penomoran `$1..$n`. Jumlah parameter adalah nomor
  terbesar yang dirujuk; nomor boleh berulang atau melompat.
- Dialek MySQL menerima placeholder posisional `?` yang dinomori ulang
  menjadi `$1..$n` sesuai urutan kemunculan di teks SQL saat prepare.
- Pencampuran `$n` dan `?` dalam satu pernyataan ditolak `IC3001`.
- Tanpa prepared statement, `$n` tanpa nilai berikat menghasilkan `IC3010`
  dan `?` menghasilkan `IC3012`; hanya prepared statement yang menyediakan
  pengikatan `?` secara posisional.
- `PREPARE nama (tipe, ...) AS pernyataan` (dan `ParameterTypes` lewat jalur
  SQL-level) mendeklarasikan tipe tiap parameter. Nilai dikonversi dengan
  `CastValue` sebelum evaluasi; konversi gagal `IC3010`, panjang/preisi
  terlampaui `IC3011`, dan `NULL` tetap `NULL`. Tanpa deklarasi tipe, nilai
  dipakai apa adanya sesuai tipe `Value` pemanggil.

## Sintaks SQL-level

```sql
PREPARE cari (INT) AS SELECT id FROM barang WHERE id >= $1;
EXECUTE cari (10);
DEALLOCATE PREPARE cari;

DEALLOCATE ALL;
```

- `PREPARE nama [(tipe, ...)] AS pernyataan` hanya menerima
  `SELECT`/`INSERT`/`UPDATE`/`DELETE`. Nama ganda dalam satu sesi ditolak
  `IC3004`.
- `EXECUTE nama [(argumen, ...)]` mengevaluasi setiap argumen sebagai
  ekspresi SQL biasa lalu mengeksekusi prepared statement. Nama yang tidak
  ada ditolak `IC3002`. Tanpa tanda kurung atau dengan `()` berarti nol
  argumen.
- `DEALLOCATE [PREPARE] nama` menghapus satu prepared statement (`IC3002`
  bila tidak ada); `DEALLOCATE ALL` mengosongkan seluruhnya dan berhasil
  juga pada sesi kosong.
- Prepared statement SQL-level bersifat lokal per `Session` dan tidak
  memengaruhi objek `PreparedStatement` yang dibuat lewat API Go.

## Cakupan eksekusi dan planner

Parameter diteruskan ke seluruh evaluator: `WHERE`, `JOIN ... ON`, kunci
join ekuivalensi, `GROUP BY`, `HAVING`, proyeksi, `ORDER BY`,
`LIMIT`/`OFFSET`, nilai `INSERT`/`SET` DML, `WHERE` DML, dan `RETURNING`.
Ekspresi `DEFAULT`/`CHECK` yang tersimpan di katalog selalu dievaluasi tanpa
parameter pernyataan.

Planner aturan dapat memakai parameter yang sudah terikat sebagai konstanta
predikat (misalnya `kategori = $1 AND harga >= $2`) sehingga range scan
indeks tetap terpilih. Parameter yang tidak tersedia atau gagal dievaluasi
tetap dilewati planner agar error/semantik aslinya ditangani evaluator
`WHERE` (lihat [QUERY_PLANNER.md](QUERY_PLANNER.md)).

## Integrasi wire protocol PostgreSQL

`(*pg.Conn).Serve(ctx, session)` memetakan pesan Extended Query ke API ini
(lihat [POSTGRES_PROTOCOL.md](POSTGRES_PROTOCOL.md) bagian 5):

- `Parse` membuat `*PreparedStatement` lewat `Session.Prepare` untuk
  `SELECT`/`INSERT`/`UPDATE`/`DELETE`. OID parameter eksplisit dipetakan ke
  `ColumnType`; bila kosong, tipe deklarasi/inferensi (`InferParameterTypes`)
  dipakai dan sisanya `TEXT`. `Describe` statement menghasilkan
  `ParameterDescription` dan `RowDescription` dari `DescribeWithParameterTypes`.
- `Bind` men-decode parameter teks atau biner sesuai OID/tipe ke `sql.Value`
  dan menyimpannya di portal; `Execute` memanggil `PreparedStatement.Execute`
  lalu mengirim baris dalam format teks/biner. `MaxRows` dan
  `PortalSuspended` didukung untuk men-stream hasil portal.
- DDL dan `PREPARE`/`EXECUTE`/`DEALLOCATE` tidak melalui `Session.Prepare`;
  server menjalankannya lewat `Session.ExecuteSQL` sebagai fallback tanpa
  parameter.
- `Sync` mengirim `ReadyForQuery`; error pada Extended Query dilewati sampai
  `Sync` berikutnya dengan severity `ERROR` tanpa memutus koneksi.

## Batasan

- Sintaks MySQL `PREPARE ... FROM '...'` dan `EXECUTE ... USING @var` belum
  didukung; gunakan bentuk `PREPARE ... AS ...` dan `EXECUTE ... (...)`.
- Hanya `SELECT`/`INSERT`/`UPDATE`/`DELETE` yang dapat dipersiapkan lewat
  `Session.Prepare`; DDL dan pernyataan transaksi memakai fallback eksekusi
  langsung di wire protocol. Penyatuan kunci `SELECT FOR UPDATE/SHARE` dan DML
  lintas transaksi eksplisit tersedia pada tahap 3 RFC 0005.
- Belum ada cache rencana atau parameter bernama; metadata tipe yang tidak
  dapat ditentukan statis dilaporkan sebagai `TEXT` di wire protocol.
- Portal ditutup saat transaksi SQL selesai (termasuk `Sync` transaksi
  implisit), sedangkan prepared statement tetap dipertahankan. Savepoint SQL
  dan DDL transaksional sudah didukung pada tahap 4–5 RFC 0005.
