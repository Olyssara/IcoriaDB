# Format On-Disk

Spesifikasi byte-level semua file IcoriaDB. **Setiap perubahan wajib menaikkan `format_ver`, menyediakan migrasi, dan test kompatibilitas mundur** (lihat [VERSIONING.md](VERSIONING.md)).

## 1. Konvensi

- Integer tetap: **little-endian**. Varint: LEB128 (unsigned), zigzag untuk signed.
- Checksum: **CRC32C (Castagnoli)**. Hash integritas tingkat file/manifest: SHA-384 (lihat [PQC.md](PQC.md)).
- Semua file immutable setelah selesai ditulis, kecuali WAL, manifest, dan blob log (append-only).
- Penulisan file baru: tulis ke `tmp/` → `fsync(file)` → `rename` → `fsync(dir)`. Tidak pernah menimpa file di tempat.
- Alignment blok: 4 KB untuk file data (kompatibel direct I/O).

## 2. Tata letak direktori

```text
data/
├─ IDENTITY            UUID database + versi format direktori
├─ LOCK                flock tunggal, mencegah dua proses
├─ CURRENT             nama manifest aktif (ditulis atomik)
├─ MANIFEST-000007     log perubahan version set
├─ OPTIONS             konfigurasi efektif saat dibuat (informasional)
├─ keys/keyring.icr    keyring terbungkus (lihat bagian 9)
├─ wal/000012.wal
├─ sst/000345.sst
├─ blob/000021.blob
├─ tmp/                file sementara, dibersihkan saat start
├─ audit/              rantai audit bertanda tangan
└─ LOG, LOG.old        log teks
```

## 3. Header file umum (64 byte)

| Offset | Ukuran | Field |
|---|---|---|
| 0 | 4 | magic `ICDB` |
| 4 | 1 | `file_type` (1=WAL, 2=SST, 3=MANIFEST, 4=BLOB, 5=KEYRING, 6=AUDIT, 7=BACKUP, 8=SPILL) |
| 5 | 1 | flags (bit0=terenkripsi, bit1=terkompresi-seluruh-file) |
| 6 | 2 | `format_ver` |
| 8 | 2 | `suite_id` (0 = tanpa enkripsi, hanya mode insecure; 1 = AES-256-GCM + HKDF-SHA-384; 2 = ChaCha20-Poly1305; lihat ENCRYPTION.md) |
| 10 | 2 | cadangan (0) |
| 12 | 4 | `kek_ver` |
| 16 | 8 | `file_id` |
| 24 | 8 | `created_hlc` |
| 32 | 8 | `nonce_prefix` (acak, unik per file) |
| 40 | 4 | `wrapped_dek_len` |
| 44 | 16 | `db_uuid` (harus cocok dengan IDENTITY) |
| 60 | 4 | `header_crc` (CRC32C byte 0-59) |

Bila `flags.bit0`, setelah header menyusul `wrapped_dek` (`wrapped_dek_len`) lalu padding nol sampai offset 4096. Suite 1 memakai `wrapped_dek_len=60` (nonce 12 B, DEK terenkripsi 32 B, tag 16 B). Data/record pertama mulai di offset 4096 pada file terenkripsi (WAL, manifest, blob, spill, SST). SST plaintext memakai data mulai offset 64. Header 64 B selalu terautentikasi sebagai AAD. File spill memakai `flags.bit0`, `suite_id=1`, `kek_ver=0`, `wrapped_dek_len=0` dan padding nol sampai 4096 karena DEK-nya efemeral di RAM (lihat §13).

## 4. WAL

- Dibagi **blok 32 KB**. Record fisik tidak melintasi batas blok, dipecah dengan tipe.

```text
Record fisik:  crc32c(4) | length(2) | type(1) | payload(length)
type: 1=FULL 2=FIRST 3=MIDDLE 4=LAST 5=PADDING
```

- Terenkripsi: `payload = AEAD(nonce = nonce_prefix‖counter(4 byte), AAD = header‖file_id‖offset, plaintext)`; tag 16 byte di akhir payload. `counter` monoton per file, tidak pernah diulang.
- **Record logis** (tersusun dari fisik FULL atau FIRST..LAST):

```text
seq(8) | op_count(varint) | op*
op: kind(1) | table_id(varint) | key_len(varint) | key | [value_len(varint) | value]
kind: 1=PUT 2=DELETE 3=SINGLE_DELETE 4=RANGE_DELETE 5=MERGE 6=COMMIT_MARK
```

- Satu `Batch` = satu record logis = atomik. Transaksi multi-batch diakhiri `COMMIT_MARK(txn_id, commit_ts)`.
- Segmen WAL terenkripsi memakai header umum §3 (`file_type=1`, `format_ver=2`, `suite_id=1`, `wrapped_dek_len=60`, `db_uuid` = IDENTITY) di offset 0, `wrapped_dek` di offset 64, padding nol sampai 4096, lalu record fisik mulai offset 4096. `file_id` = nomor segmen. Segmen plaintext lama (tanpa header `ICDB`) tetap dapat dibaca pada jalur kompatibilitas/migrasi (`data` mulai offset 0), tetapi ditolak pada mode `required` (`IC7002`).
- AAD record WAL terenkripsi = `header(64 B)‖file_id(8 B)‖offset_record(8 B)`; nonce = `nonce_prefix(8 B)‖offset_record(32-bit)`. Payload record fisik terenkripsi adalah ciphertext + tag 16 B; `length` mencakup tag.
- Recovery: baca berurutan, hentikan di record pertama dengan CRC/tag gagal **hanya jika berada di ekor** (setelahnya hanya nol/padding). Kegagalan di tengah dengan data valid sesudahnya = korupsi (jangan dipotong diam-diam); mode verifikasi read-only (`RejectTorn`) melaporkan ekor rusak sebagai error.

## 5. SSTable

```text
[header 64B][data block]*[filter block][index block(s)][range-del block]
[properties block][metaindex block][footer 64B]
```

**Blok plaintext (format v1, v2, dan v3):**

```text
payload(n) | compression(1) | crc32c(4)
```

CRC dihitung atas `payload‖compression`. Nilai compression: `0=none`, `1=lz4`, `2=zstd`.
LZ4 memakai block format mentah yang diawali panjang asli (`u32` little-endian)
sebelum byte blok LZ4, sehingga dekompresi dapat mengalokasikan ukuran tepat
dan menolak hasil di atas 64 MiB. Zstd hanya digunakan untuk data block; bila
hasil tidak lebih kecil, writer menyimpan payload tanpa kompresi dan menandai
blok `0`. Reader membatasi hasil dekompresi hingga 64 MiB. Kompresi diterapkan
sebelum enkripsi.

**Blok terenkripsi (format v2 dan v3, suite 1):**

```text
ciphertext(payload) | compression(1) | crc32c(4) | aead_tag(16)
```

Compression diikat sebagai AAD, bukan dienkripsi. CRC dihitung atas `ciphertext‖compression`; tag GCM mengautentikasi payload. AAD = `header(64 B)‖file_id(8 B, BE)‖block_offset(8 B, BE)‖compression(1 B)`. Nonce = `nonce_prefix(8 B, BE)‖block_offset(4 B, BE)`. Karena counter nonce memakai offset 32-bit, SST terenkripsi dibatasi di bawah 4 GiB. Footer/file CRC tetap plaintext; file CRC mencakup semua byte sebelum footer. Compression yang didukung: `0=none`, `1=lz4`, `2=zstd`; decoder menolak nilai lain.

Writer saat ini menghasilkan `format_ver=3`; reader tetap menerima v1 (selalu plaintext) dan v2. Tidak ada migrasi otomatis: file lama dibaca apa adanya dan ditulis ulang sebagai v3 saat compaction.

| `format_ver` | Perbedaan |
|---|---|
| 1 | Plaintext saja |
| 2 | Menambah enkripsi blok |
| 3 | Layout byte sama dengan v2; urutan kunci menurut user key lalu versi (lihat Internal key) |

**Data block** (target 4-16 KB, prefix-compressed):

```text
entry*  restart_offsets(u32 * N)  N(u32)
entry: shared(varint) | non_shared(varint) | value_len(varint) | key_delta | value
restart setiap 16 entry (shared=0)
```

**Internal key** = `user_key ‖ ts_inv(8) ‖ kind(1)`; `ts_inv = ^commit_ts` big-endian sehingga versi terbaru terurut lebih dulu. `kind`: 1=VALUE 2=TOMBSTONE 3=BLOB_PTR.

**Urutan kunci (v3):** bandingkan `user_key` per byte, lalu `ts_inv ‖ kind`. Ini berlaku untuk blok data dan index. Blok properti dan metaindex tetap diurutkan per byte. Writer v1/v2 mewajibkan kunci utuh naik per byte dan menerima entri dalam urutan user key, sehingga semua file v1/v2 yang sah juga naik menurut urutan v3 dan dibaca dengan pembanding yang sama. File v3 dapat memuat `k1` dan `k10` sekaligus, yang tidak naik menurut urutan lama; karena itu versinya dinaikkan agar binary lama menolak file tersebut (ADR-0048).

**Index block:** entry per data block `(separator_key → block_handle{offset varint, size varint})`. File > 64 MB memakai index dua tingkat (top-level + partisi).

**Filter block:** Bloom blocked (blok 64 B, 10 bit/key) atau Ribbon; satu filter per partisi index; key yang difilter adalah `user_key` (tanpa ts). Payload filter: `magic u32 "ICFB" | bits_per_key u8 | num_lines u32 LE | data(num_lines × 64 B)`; hash FNV-1a 64 + finalizer splitmix64, 7 probe double-hashing (`(h32 + i·(h32'|1)) mod 512`) dalam baris `((h>>32)·num_lines) >> 32`; dirujuk metaindex sebagai `icoria.filter` (urutan metaindex wajib naik: `icoria.filter` < `icoria.props`).

**Properties:** `num_entries, num_deletions, raw_key_size, raw_value_size, smallest_ts, largest_ts, oldest_ts, row_count_estimate, ndv_sketch (HLL)`, ID filter/kompresi. Dipakai planner untuk statistik murah.

**Footer (64 B):** `metaindex_handle(20) | index_handle(20) | format_ver(2) | reserved(2) | file_crc(4) | magic(8)="ICDBSST\0"`. Bila terenkripsi, footer tidak dienkripsi tetapi dilindungi CRC dan hash manifest.

## 6. Manifest

Log gaya WAL (blok 32 KB, record fisik sama) berisi **VersionEdit**:

```text
tag(varint) + field:
 1 COMPARATOR_NAME   2 LOG_NUMBER      3 NEXT_FILE_NUMBER   4 LAST_SEQUENCE
 5 NEW_FILE   (level, file_id, size, smallest_key, largest_key, min_ts, max_ts, sha384)
 6 DELETED_FILE (level, file_id)
 7 NEW_BLOB   (file_id, size, live_bytes)    8 DELETED_BLOB (file_id)
 9 COMPACT_POINTER (level, key)              10 GC_WATERMARK (hlc)
 11 FORMAT_UPGRADE (to_ver)                  12 SNAPSHOT_CHECKPOINT (versi lengkap)
```

Encoding wire (urutan tetap, tag varint lalu field):

```text
12 SNAPSHOT        marker tanpa field
 1 COMPARATOR_NAME len(varint) | bytes
 2/3/4             varint (log_number, next_file_number, last_sequence)
 5 NEW_FILE        level,file_id,size,min_ts,max_ts (varint) |
                   len|smallest, len|largest, sha384 (48 byte tetap)
 6 DELETED_FILE    level,file_id (varint)
 7 NEW_BLOB        file_id,size,live_bytes (varint)
 8 DELETED_BLOB    file_id (varint)
 9 COMPACT_POINTER level (varint) | len | key
10/11              varint (gc_watermark, to_ver)
```

Field skalar bernilai nol tidak ditulis (tidak hadir = tidak berubah);
GC_WATERMARK/FORMAT_UPGRADE memakai kehadiran tag sebagai flag karena 0
adalah nilai sah. Tag tak dikenal = error IC1003. Record edit dibungkus
framing record fisik §4 dan dimulai dari offset 4096 bila manifest terenkripsi
(`file_type`=3, `format_ver=2`, `suite_id=1`, `wrapped_dek_len=60`, `file_id` =
nomor manifest, header §3 + `wrapped_dek` + padding nol) atau offset 64 untuk
manifest plaintext lama (kompatibilitas/migrasi). AAD record manifest
terenkripsi sama dengan WAL: `header‖file_id‖offset`. Replay bersifat idempoten:
DELETED_FILE/BLOB yang tidak dikenal = no-op; file_id duplikat = korup.
Manifest baru dibuat saat ukuran > 64 MB atau saat start: ditulis penuh sebagai `SNAPSHOT_CHECKPOINT`, lalu `CURRENT` diganti atomik. Saat start dengan `Keyring`, manifest plaintext lama ditolak (`IC7002`) kecuali jalur migrasi eksplisit (`AllowPlaintextMigration`), yang membaca manifest lama lalu merotasinya ke manifest terenkripsi dan menghapus manifest lama setelah `CURRENT` aman. Hash SHA-384 tiap file di `NEW_FILE` diverifikasi saat `icoriadb check`.

## 7. Blob log (value separation)

```text
[header 64B] [wrapped_dek + padding 4KB bila terenkripsi] record*
record: crc32c(4) | key_len(varint) | value_len(varint) | key | value [| tag(16)]
pointer (di SST, kind 3): file_id(varint) | offset(varint) | length(varint)
```

- Header memakai header umum §3 dengan `file_type=4`, `format_ver=1`; pointer offset/length mencakup seluruh record on-disk dan tidak boleh nol atau melewati ukuran file blob.
- CRC32C dihitung atas `key_len‖value_len‖key‖value` (atau ciphertext bila terenkripsi). Mode terenkripsi memakai suite 1, DEK per file dibungkus Keyring, nonce `nonce_prefix‖uint32(offset)`, dan AAD `header‖file_id‖offset(8 BE)‖0x00‖key_len(varint)‖key`; `value_len` adalah panjang plaintext, tag 16 byte di akhir record.
- Nilai dengan panjang >= `BlobThresholdBytes` (> 0) dipisahkan saat flush/compaction; setiap SST output memiliki paling banyak satu file blob sendiri dan `NEW_FILE` + `NEW_BLOB` ditulis dalam satu edit manifest. Compaction menulis ulang nilai hidup ke blob baru lalu mencatat `DELETED_BLOB` untuk blob lama.
- GC blob: tulis ulang record hidup ke file baru bila `live_bytes/size < 50%`, perbarui pointer lewat compaction; file lama baru dihapus setelah tidak ada versi/snapshot terpin yang merujuknya.

## 8. Arsip WAL (untuk PITR)

Segmen WAL disalin apa adanya dengan nama `wal_<start_seq>_<end_seq>.icw` + sidecar `.sig` (tanda tangan ML-DSA-65 atas SHA-384 segmen).

## 9. Keyring

```text
header(64) | kdf_params(Argon2id: m,t,p,salt) | entries*
entry: kek_ver(4) | state(1: active/retired/destroyed) | created(8) | wrapped_kek | sig
```

Keyring terenkripsi dengan Master Key. Salinan cadangan dianjurkan di luar server.

## 10. Alat inspeksi

`icoriadb inspect wal|sst|manifest|blob <file>` mencetak struktur, `--verify` memeriksa semua checksum, `--dump` mengekspor entri (butuh kunci bila terenkripsi).

## 11. Versi dan kompatibilitas

- Pembaca versi N mendukung format N dan N-1. Penulisan selalu format terbaru, file lama dimigrasi saat compaction atau `icoriadb upgrade`.
- File dengan `format_ver` lebih baru dari binary ditolak dengan pesan jelas, bukan ditafsirkan.
- Field `reserved` harus nol saat tulis dan diabaikan saat baca (ruang ekspansi).

## 13. File spill

File sementara (`tmp/*.spill`) memakai header umum §3 (`file_type=8`, `format_ver=1`, `flags.bit0`, `suite_id=1`, `kek_ver=0`, `wrapped_dek_len=0`) + padding nol sampai offset 4096, lalu record ber-framing blok 32 KB yang sama dengan §4. DEK acak efemeral dihasilkan per sesi (`spill.Manager`) dan hanya hidup di RAM; `Close` men-zeroize DEK sehingga file spill lama tidak dapat dibaca lagi. Nonce = `nonce_prefix‖offset_record(32-bit)`, AAD = `header‖file_id‖offset_record`, tag 16 B di akhir payload. `file_id` adalah nomor urut file spill dalam sesi.

## 14. Kebijakan korupsi

| Temuan | Tindakan |
|---|---|
| CRC blok data gagal | Error `XX001`, tandai file, coba pulih dari replica/backup, **jangan kembalikan data parsial** |
| Ekor WAL rusak | Potong dan lanjut (crash biasa), catat di log |
| Tengah WAL rusak | Berhenti start, minta `repair` |
| Manifest rusak | Pakai manifest sebelumnya + replay WAL bila konsisten, jika tidak berhenti |
| Tag AEAD gagal | Anggap tampering atau korupsi, error `IC7001`, audit event |

## 15. Record katalog SQL

Katalog SQL disimpan sebagai nilai KV pada key sistem `\x00icoria/sql/catalog` di database embedded, sehingga ikut terenkripsi dan durabel lewat WAL/batch yang sama dengan data pengguna. Satu record memuat seluruh state skema:

```text
magic "ICSQLCAT" (8 B) | uvarint(format_ver) | uvarint(version) |
uvarint(next_table_id) | uvarint(next_index_id) | uvarint(jumlah_tabel) | tabel* |
crc32c(payload) (4 B LE)

tabel: id(varint) | schema(str) | nama(str) | jumlah_kolom(varint) | kolom*
kolom: nama(str) | tipe(str) | jumlah_arg(varint) | arg(varint)* | flags(1) |
       default(str)
       | pk_flag(1) [key_constraint] | jumlah_unique(varint) | key_constraint*
       | jumlah_check(varint) | {nama(str), expr(str)}*
       | jumlah_fk(varint) | {nama(str), kolom(str)*, ref_schema(str),
         ref_nama(str), ref_kolom(str)*}*
       | jumlah_indeks(varint) | {id(varint), nama(str), unique(1), kolom(str)*}*

key_constraint: nama(str) | jumlah_kolom(varint) | kolom(str)*
str: panjang(varint) | byte UTF-8
```

- `format_ver` saat ini `1`. CRC32C dihitung atas seluruh payload sebelum 4 byte CRC; decoder menolak checksum salah (`IC1002`), magic/struktur/panjang rusak (`IC1003`), dan format lebih baru (`IC1006`).
- `version` naik satu per transaksi DDL yang mengubah skema; `next_table_id`/`next_index_id` monoton dan tidak pernah dipakai ulang. Tabel diurutkan `(schema, nama)` saat disimpan. Satu batch `Store.Apply` menulis record ini secara atomik sehingga tidak ada keadaan setengah menerapkan multi-pernyataan. DDL index (`CREATE [UNIQUE] INDEX`, `DROP INDEX`, dan `DROP TABLE`) menambahkan entri indeks hasil backfill atau tombstone pembersihan entri ke batch atomik yang sama dengan record katalog.
- Decoder memvalidasi invarian semantik (PK NOT NULL dan kolomnya ada, constraint/indeks merujuk kolom yang ada, ID indeks unik, nama indeks unik per schema, FK cocok jumlah kolom dan merujuk unique/PK target) sebelum katalog diterima.

## 16. Pemetaan baris dan indeks SQL ke KV

Data SQL disimpan di KV yang sama dengan katalog, di bawah prefix yang tidak bertabrakan dengan kunci sistem `0x00`. Seluruh nilai tetap mengikuti enkripsi at-rest dan CRC/WAL engine.

```text
0x00 ...                         kunci sistem
  0x00 "icoria/sql/catalog"      record katalog (§15)
  0x00 "icoria/sql/rowid/" + table_id(8 BE) = rowid_terakhir(8 BE)

0x01 | table_id(8 BE) | locator_kind(1) | locator      kunci baris
  locator_kind 0x01 = tuple primary key ter-encode
  locator_kind 0x02 = rowid(8 BE)

0x02 | index_id(8 BE) | tuple_kolom_indeks | locator_kind | locator  kunci indeks
```

- Tabel ber-PK menggunakan tuple primary key sebagai locator sehingga baris terurut secara clustered berdasarkan PK. Tabel tanpa PK memakai hidden rowid monoton dari key sistem per tabel; `KVMap.AllocateRowID` menaikkan penghitung dalam satu batch atomik sebelum baris ditulis. ID yang gagal dipakai hanya meninggalkan celah dan tidak pernah dipakai ulang.
- Tuple kunci memakai encoding memcomparable: tiap kolom diawali `0x00` untuk NULL atau `0x01` untuk nilai; `INT`/`TIMESTAMP` big-endian dengan bit tanda dibalik, `BOOL` tag 1/2, `TEXT`/`BYTEA` `codec.AppendBytes`, `UUID` 16 byte mentah, dan `NUMERIC` bertanda + eksponen + digit terkanonikalisasi (negatif dibalik bitwise) sehingga urutan byte sama dengan urutan SQL dengan NULL paling kecil. Prefix tabel/indeks memungkinkan scan rentang `[prefix, PrefixEnd(prefix))`.
- Payload baris (`EncodeRow`) memakai format berversi `format_ver=1`: `versi(1) | jumlah_kolom(varint) | bitmap NULL(ceil(n/8)) | nilai non-NULL sesuai skema`. Nilai disimpan little-endian untuk `INT`/`TIMESTAMP` (mikrodetik UTC), `BOOL` 1 byte, `TEXT`/`BYTEA` panjang varint + byte, `UUID` 16 byte, `NUMERIC` tanda + skala varint + digit. Decoder menolak versi lebih baru (`IC1006`), panjang/tipe/bitmap rusak (`IC1003`), dan byte sisa.
- Entri indeks sekunder menyimpan tuple nilai kolom indeks diikuti locator baris; payload nilai entri adalah satu byte versi `0x01` (wajib non-kosong karena engine KV memperlakukan nilai kosong sebagai tombstone). Decoder memvalidasi ID indeks, tuple sesuai tipe kolom, dan locator cocok dengan skema tabel (PK vs rowid) sebelum entri diterima.
- `CREATE [UNIQUE] INDEX` membackfill entri untuk seluruh baris yang ada (validasi duplikat non-NULL `IC3005` untuk UNIQUE), sedangkan `DROP INDEX`/`DROP TABLE` menghapus seluruh entri dengan prefix `0x02 | index_id`. Record katalog dan perubahan entri indeks ditulis dalam satu `Store.Apply` atomik. `KVStore.ScanRange` membaca rentang kunci `[lower, upper)` dari snapshot untuk dipakai planner; semua kunci dan payload hasil scan tetap divalidasi terhadap katalog dan baris.
- Operasi multi-key (baris + beberapa entri indeks) ditulis lapisan DML dalam satu `Store.Apply`/`kv.Batch` atomik; `KVMap` menyediakan operasi satu kunci untuk fondasi tersebut.
