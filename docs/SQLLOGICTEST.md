# Sqllogictest Dasar

Runner sqllogictest prototipe Fase 3 berada di `internal/sql/sqllogictest_test.go`
(lihat ADR-0032). Tujuannya menguji SQL lewat skrip `.slt` yang dieksekusi
terhadap `Session.ExecuteSQL` dengan katalog dan store KV nyata di memori.

## Menjalankan

```sh
go test ./internal/sql -run TestSQLLogicTest -count=1
```

Fixture berada di `internal/sql/testdata/sqllogictest/<dialek>/*.slt` dan
otomatis ditemukan untuk dialek `postgres` maupun `mysql` (direktori baru di
bawah `testdata/sqllogictest/` tidak otomatis terdaftar; tambahkan pasangan
nama direktori dan `Dialect` di `TestSQLLogicTest_dasar`).

## Format yang didukung

Record dipisahkan oleh satu atau lebih baris kosong. Baris komentar diawali `#`
diabaikan; SQL boleh terdiri atas beberapa baris.

- `statement ok` diikuti SQL yang harus berhasil tanpa hasil baris.
- `statement error [pola]` diikuti SQL yang harus gagal; bila `pola` diisi,
  pesan error aktual harus memuat substring tersebut (misalnya `IC3005`).
- `query <tipe> [sort] [label]` diikuti SQL; hasil dimulai setelah baris `----`.
  Setiap nilai hasil ditulis satu per baris (termasuk query multi-kolom).
  `NULL` dirender sebagai `NULL`.
- `query error [pola]` diikuti SQL yang harus gagal (ekstensi runner untuk
  memeriksa query yang gagal sebelum menghasilkan baris).

Tipe kolom:

| Kode | Arti | Nilai IcoriaDB yang diterima |
|---|---|---|
| `I` | integer | `INT`; `BOOL` dirender `1`/`0` |
| `R` | numerik/real | `NUMERIC` (desimal eksak) |
| `T` | teks | `TEXT`, `UUID`, `TIMESTAMP` |

Mode urutan hasil:

- `nosort` (default): hasil harus sama persis dengan urutan aktual.
- `rowsort`: baris hasil dan baris harapan diurutkan leksikografis berdasarkan
  representasi teks kolom yang digabung spasi.
- `valuesort`: seluruh nilai hasil dan nilai harapan diurutkan leksikografis.

Label opsional diterima setelah mode urutan dan disimpan di record, tetapi
belum dipakai untuk pelaporan.

Hasil query wajib memiliki jumlah kolom yang cocok dengan panjang string tipe.
Nilai harapan untuk `I` harus integer basis 10 dan untuk `R` harus numerik yang
dapat diparse `ParseDecimal` (kecuali `NULL`). Semua kegagalan menyertakan
nomor baris record, SQL, serta nilai aktual dan harapan bila relevan.

## Batasan

- Direktif sqllogictest lanjutan belum didukung dan dilaporkan sebagai error
  parsing: `onlyif`, `skipif`, `halt`, `hash-threshold`, `loop`, dan `mode`.
- Query yang diharapkan gagal memakai `query error` (tidak ada di sqllogictest
  asli); `statement error` mengikuti perilaku dasar.
- Nilai harapan dipangkas spasi awal/akhirnya dan belum ada escaping untuk
  baris yang berisi `----`; teks dengan spasi di awal/akhir belum dapat diuji
  dengan format dasar ini.
- Belum ada konversi tipe implisit: query `R` atas kolom `INT` harus memakai
  `CAST` di SQL. Tipe floating-point native belum ada di IcoriaDB.
- Runner ini hanya test harness internal, bukan binary/CLI sqllogictest untuk
  peserta eksternal atau integrasi wire protocol (Fase 5/6).
