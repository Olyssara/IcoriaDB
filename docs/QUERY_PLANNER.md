# Planner Query SQL (Awal, Berbasis Aturan)

Dokumen ini menjelaskan planner prototipe Fase 3 di `internal/sql/planner.go`.
Planner belum memakai statistik atau estimasi biaya; keputusan diambil dari
bentuk predikat dan definisi indeks sekunder di katalog (lihat ADR-0030).

## Cakupan

- Hanya query `SELECT` dengan **satu tabel dasar** (tanpa join). Join dan
  query multi-tabel masih memakai scan penuh per tabel.
- Predikat yang dipertimbangkan adalah konjungsi `AND` tingkat atas pada
  `WHERE`. Disjungsi `OR`, `NOT`, `LIKE`/`ILIKE`, `IS NULL`, fungsi pada
  kolom, cast pada kolom, dan subquery tidak dipakai untuk memilih indeks.
- Bentuk sargable:
  - `kolom = konstanta`, `kolom < konstanta`, `kolom <= konstanta`,
    `kolom > konstanta`, `kolom >= konstanta` (bolak-balik juga dikenali);
  - `kolom BETWEEN low AND high` (non-`NOT`);
  - `kolom IN (v1, ...)` non-`NOT`: satu nilai menjadi kesamaan, banyak nilai
    menjadi rentang envelope `min(v) <= kolom <= max(v)` (celah disaring
    ulang oleh `WHERE`).
- `konstanta` adalah ekspresi tanpa referensi kolom/agregat yang dapat
  dievaluasi planner dan tipenya sebanding dengan tipe kolom. Nilai NULL,
  parameter yang tidak tersedia/nilai terikatnya tidak dapat dievaluasi, dan
  ekspresi yang gagal dievaluasi tidak dipakai untuk memilih indeks agar
  error/semantik asli tetap ditangani evaluator `WHERE`. Pada prepared
  statement, parameter yang sudah terikat (`$n`, atau `?` yang dinomori
  ulang saat prepare) dievaluasi sebagai konstanta sehingga predicate
  berparameter tetap dapat memakai indeks. Lihat
  [PREPARED_STATEMENTS.md](PREPARED_STATEMENTS.md).

## Aturan pemilihan indeks

1. Untuk setiap indeks, cocokkan kolom indeks dari awalan paling kiri:
   - kolom dengan predikat kesamaan memperpanjang prefix kunci;
   - kolom pertama tanpa kesamaan tetapi dengan predikat rentang menjadi
     batas `[lower, upper)` lalu pencocokan berhenti;
   - kolom tanpa predikat menghentikan pencocokan.
   - Indeks hanya terpakai bila minimal satu kolom awalan cocok.
2. Pilih indeks dengan jumlah kolom awalan berkesamaan terbanyak, lalu yang
   memiliki batas rentang, lalu rencana kosong, lalu ID indeks terkecil.
3. Kesamaan yang saling bertentangan (`a = 1 AND a = 2`) atau batas rentang
   yang saling meniadakan menghasilkan rencana kosong tanpa scan.
4. Bila tidak ada indeks yang cocok atau store tidak mendukung `ScanRange`,
   executor memakai scan penuh tabel.

## Eksekusi rencana

- Batas kunci disusun dengan encoding tuple memcomparable yang sama dengan
  format entri indeks (`0x02 | index_id | tuple | locator`). Predikat
  perbandingan non-NULL melewati entri NULL karena NULL tidak pernah lolos
  perbandingan.
- Entri indeks, baris hasil lookup, dan skema dibaca dari snapshot pernyataan
  yang sama (ADR-0050), jadi penulis lain tidak mengubah hasilnya. Setiap entri
  divalidasi (prefix indeks, payload versi `0x01`, tuple/locator, kecocokan
  dengan baris hasil lookup); ketidakcocokan dilaporkan `IC1003`.
- Baris kandidat diurutkan kembali menurut urutan clustered tabel agar hasil
  tanpa `ORDER BY` konsisten dengan scan penuh. Urutan akhir tetap ditentukan
  `ORDER BY`.
- `WHERE` penuh selalu dievaluasi ulang di atas kandidat, sehingga semantik
  tiga-nilai, predikat residual, OR, LIKE, cast, dan error evaluasi tetap
  berasal dari evaluator yang sama dengan scan penuh.

## Batasan dan pengembangan berikutnya

- Belum ada statistik, biaya, atau estimasi selektivitas; `IN` memakai satu
  rentang envelope, bukan gabungan rentang terpisah.
- Belum ada index-only/covering scan, pemanfaatan urutan indeks untuk
  `ORDER BY`/`MIN`/`MAX`, indeks parsial/ekspresi, atau skip scan.
- DML (`INSERT`/`UPDATE`/`DELETE`) masih memindai tabel penuh untuk `WHERE`
  dan validasi constraint, meskipun memelihara seluruh entri indeks.
- Hasil scan masih dimaterialisasi di memori (ADR-0028) dan belum ada
  transaksi/MVCC (Fase 4).
