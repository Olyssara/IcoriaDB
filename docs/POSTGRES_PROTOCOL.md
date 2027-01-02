# Protokol PostgreSQL

Spesifikasi implementasi wire protocol PostgreSQL v3 IcoriaDB. Cakupan saat
ini adalah **handshake** (StartupMessage 3.0, SSLRequest/GSSENCRequest,
CancelRequest, autentikasi SCRAM-SHA-256/SCRAM-SHA-256-PLUS) dan **query
layer** (Simple Query, Extended Query Parse/Bind/Describe/Execute/Close/
Flush/Sync, pipelining, COPY IN/OUT, serta format parameter dan hasil
teks/biner), **pemetaan SQLSTATE**, serta listener TLS 1.3 hybrid opsional.
Transaksi SQL eksplisit/implisit, savepoint SQL, DDL transaksional, dan `SERIALIZABLE` SSI tersedia (RFC 0005 tahap 3–6); CancelRequest nyata dan portal cursor belum tersedia.

## 1. Framing pesan

| Bentuk | Isi | Batas decoder |
|---|---|---|
| Paket startup | `Int32 length` (termasuk field panjang) + `Int32 code` + body | 10.000 byte (`MaxStartupPacketSize`) |
| Pesan biasa | `Byte1 type` + `Int32 length` (termasuk panjang, bukan tipe) + payload | default 16 MiB (`DefaultMaxMessageSize`); autentikasi 16 KiB (`MaxAuthMessageSize`) |
| SSLRequest/GSSENCRequest | `length=8`, `code` | body harus kosong |
| CancelRequest | `length=16`, `code`, `Int32 pid`, `Int32 secret` | body tepat 8 byte |

Panjang di luar batas atau payload terpotong menghasilkan error protokol
`IC4001` (SQLSTATE `08P01`). Pembacaan panjang dilakukan sebelum alokasi
payload sehingga paket startup raksasa tidak dapat memaksa alokasi memori
sebelum autentikasi.

## 2. StartupMessage

Kode protokol yang diterima hanya `196608` (3.0). Parameter dikirim sebagai
pasangan string ber-NUL yang diakhiri satu NUL tambahan. Decoder menolak:

- terminator hilang atau data setelah terminator;
- nama kosong, lebih dari 256 byte, mengandung spasi/kontrol/`=`, atau UTF-8
  tidak valid;
- nilai lebih dari 4096 byte atau UTF-8 tidak valid;
- nama parameter ganda (dipetakan terakhir-menang tidak dipakai) atau lebih
  dari 128 parameter.

`user` wajib ada untuk autentikasi; ketiadaannya menghasilkan `IC5002`
(SQLSTATE `28000`). `StartupMessage.Ordered` mempertahankan urutan asli
parameter dan `Params` menyediakan lookup nama.

## 3. Negosiasi SSL, GSS, dan Cancel

`pg.Server.Accept` membaca paket negosiasi dalam satu loop sebelum
StartupMessage, maksimal empat permintaan negosiasi:

1. **SSLRequest** — dijawab `N` bila `ServerOptions.TLS == nil`. Bila hook
   `TLSUpgradeFunc` tersedia, server menjawab `S`, memanggil hook untuk
   membungkus koneksi TLS, lalu melanjutkan membaca StartupMessage di atas
   koneksi hasil upgrade. Hook mengembalikan hash `tls-server-end-point`
   (RFC 5929) untuk SCRAM-SHA-256-PLUS; hash kosong berarti PLUS tidak
   ditawarkan. Listener CLI memakai TLS 1.3; `--require-pq` mewajibkan
   X25519MLKEM768 dan SCRAM-SHA-256-PLUS.
2. **GSSENCRequest** — selalu dijawab `N` (GSS tidak didukung).
3. **CancelRequest** — divalidasi panjangnya lalu `Accept` mengembalikan
   `pg.ErrCancelRequest` tanpa menulis respons, sesuai protokol PostgreSQL.
   Pembatalan query nyata menyusul bersama lapisan query.
4. **SSLRequest berulang setelah TLS aktif** atau paket negosiasi berlebih
   ditolak `IC4001`.

Kegagalan hook TLS dibungkus `IC4002` (SQLSTATE `08006`) dan tidak dikirim
sebagai ErrorResponse plaintext setelah byte `S`.

## 4. Autentikasi SCRAM-SHA-256 (+PLUS)

Implementasi kriptografi berada di `internal/crypto/scram.go` (SHA-256,
HMAC-SHA-256, PBKDF2-HMAC-SHA-256, perbandingan constant-time, XOR, dan hash
sertifikat) dan mesin SCRAM di `internal/auth` (`RFC 5802`/`RFC 7677`):

- Verifier disimpan sebagai `Credentials{Salt, Iterations, StoredKey,
  ServerKey}` tanpa password plaintext; salt 16–1024 byte dan iterasi
  4096–10.000.000.
- `NewDefaultCredentials` memakai 4096 iterasi dan salt acak 16 byte dari
  `env.Rand.SecureBytes`; `DummyCredentials` membuat verifier acak untuk
  pengguna tak dikenal agar alur dan biaya PBKDF2 klien seragam.
- Nama SASL di-escape `,`/`=` menjadi `=2C`/`=3D`; nonce klien/server adalah
  string printable tanpa koma, digabung dan dibatasi 512 byte.
- Identitas dan verifier ditentukan oleh `user` pada StartupMessage. `n=`
  kosong dan `n=*` adalah penanda klien PostgreSQL; nama lain wajib cocok.
  Pesan asli tetap masuk dalam verifikasi proof SCRAM.
- Server menolak atribut wajib `m=` yang tak diketahui, atribut ganda,
  `authzid` tak kosong, bukti (proof) bukan 32 byte, dan nonce/channel
  binding yang tidak cocok. Proof salah menghasilkan `IC5001`; urutan pesan
  atau format pesan salah menghasilkan `IC4001`.

### Alur pesan

1. Server mengirim `AuthenticationSASL` (`R`, kode 10). `SCRAM-SHA-256`
   selalu ditawarkan; `SCRAM-SHA-256-PLUS` ditawarkan lebih dulu bila channel
   binding tersedia. Klien memilih PLUS, sedangkan server tetap menolak
   mekanisme dasar bila `RequireChannelBinding` aktif.
2. Klien mengirim `SASLInitialResponse` (`p`): nama mekanisme C-string,
   `Int32` panjang respons awal, lalu `client-first-message`. Panjang `-1`
   hanya sah tanpa data dan akan ditolak karena SCRAM membutuhkan respons
   awal.
3. Server membalas `AuthenticationSASLContinue` (`R`, kode 11) berisi
   `server-first-message` (`r=`, `s=`, `i=`).
4. Klien mengirim `SASLResponse` (`p`) berisi `client-final-message`
   (`c=`, `r=`, `p=`).
5. Server membalas `AuthenticationSASLFinal` (`R`, kode 12) berisi tanda
   tangan server (`v=`), lalu `AuthenticationOk` (`R`, kode 0).

Setelah `AuthenticationOk`, `Accept` mengembalikan `pg.Conn` dengan informasi
pengguna, parameter startup, status TLS, channel binding, serta helper baca/
tulis pesan. Pemanggil menjalankan `(*pg.Conn).Serve(ctx, session)` untuk
mengirim `ParameterStatus`, `BackendKeyData`, dan `ReadyForQuery` awal lalu
memproses pesan query sampai koneksi ditutup atau context dibatalkan.

### Channel binding dan downgrade

Untuk `SCRAM-SHA-256-PLUS`, `c=` wajib sama dengan GS2 header
`p=tls-server-end-point,,` diikuti hash `tls-server-end-point` sertifikat
server. Hash memakai algoritma tanda tangan sertifikat (SHA-384 untuk
RSA/ECDSA SHA-384, SHA-512 untuk SHA-512); MD5, SHA-1, Ed25519, dan algoritma
tak dikenal memakai SHA-256 sesuai konvensi PostgreSQL. Klien yang mendukung
channel binding tetapi memilih mekanisme non-PLUS mengirim flag GS2 `y`;
server yang memiliki data channel binding menolak `y` sebagai upaya downgrade
(`IC5002`), sedangkan server tanpa TLS/channel binding menerima `y`.

## 5. Protokol query

`(*pg.Conn).Serve(ctx, *sql.Session)` memvalidasi argumen (`IC4002` bila
koneksi belum terhubung, `IC2004` untuk session/context `nil`), mengirim
`ParameterStatus` (`server_version` = `16.0 (IcoriaDB)`, `server_encoding`/
`client_encoding` = `UTF8`, `DateStyle` = `ISO, MDY`, `TimeZone` = `UTC`,
`integer_datetimes` = `on`, `standard_conforming_strings` = `on`,
`IntervalStyle` = `postgres`, dan `application_name` dari StartupMessage bila
ada), `BackendKeyData` 8 byte acak dari `env.NewCryptoRand`, lalu
`ReadyForQuery` status `I` (idle). `Serve` tidak menutup koneksi; pemanggil
tetap menutupnya. Pembatalan query lewat `BackendKeyData` belum diimplementasikan.

Batas decoder query:

| Field | Batas |
|---|---|
| Teks query Simple/Parse (`MaxQueryLength`) | 1 MiB, UTF-8 valid, diakhiri NUL |
| Nama statement/portal (`MaxStatementNameLen`, `MaxPortalNameLen`) | 128 byte, UTF-8 valid, diakhiri NUL |
| Nilai parameter Bind (`MaxBindParamValueLen`) | 16 MiB per parameter |
| Kode format (`maxFormatCodes`) | 32767 per daftar |

Semua field string wajib diakhiri NUL dan tidak boleh mengandung data berlebih
setelahnya. Pelanggaran framing/format dibalas `ErrorResponse` dan decoder
mengembalikan `IC4001` (SQLSTATE `08P01`).

### Simple Query (`Q`)

- Payload adalah satu string SQL ber-NUL. Server mem-parse seluruh pernyataan
  dengan `sql.Parse(..., sql.Postgres)` dan mengeksekusinya berurutan.
- Query kosong atau hanya komentar menghasilkan `EmptyQueryResponse` (`I`)
  lalu `ReadyForQuery`.
- Untuk setiap pernyataan yang mengembalikan kolom, server mengirim
  `RowDescription` (`T`, format teks `0`) memakai metadata statis
  `Session.Describe` dengan fallback inferensi tipe runtime, lalu `DataRow`
  (`D`) untuk setiap baris, dan `CommandComplete` (`C`).
- Command tag yang dipakai: `SELECT n`, `INSERT 0 n`, `UPDATE n`, `DELETE n`,
  `COPY n`, `CREATE TABLE`, `DROP TABLE`, `CREATE INDEX`, `DROP INDEX`,
  `PREPARE`, `EXECUTE`, `DEALLOCATE`, `SHOW`, `SET`, `BEGIN`,
  `START TRANSACTION`, `COMMIT`, `ROLLBACK`; pernyataan lain memakai `OK`.
- `SHOW`/`SET` mendukung parameter sesi: `application_name`, `client_encoding`
  (hanya `UTF8`), `DateStyle` (`ISO`/`ISO, MDY`), `IntervalStyle`
  (`postgres`), `TimeZone` (`UTC`/`Etc/UTC`), dan
  `standard_conforming_strings` (`on`). `SET` menerima `TO`, `=`, `DEFAULT`,
  serta `SET TIME ZONE`; `SHOW TIME ZONE` juga dikenali. Parameter tak dikenal,
  read-only, dan nilai di luar
  subset ditolak (`IC3012`). Perubahan nilai mengirim `ParameterStatus`; `SHOW`
  mengirim satu kolom teks dan command tag `SHOW`.
- Bila Simple Query berisi lebih dari satu pernyataan dan sesi belum berada
  dalam transaksi, seluruh pernyataan menjadi satu transaksi implisit yang
  di-commit di akhir paket atau di-rollback seluruhnya bila ada error. Bila
  sesi sudah berada dalam transaksi eksplisit, error menandai status `E` dan
  `ReadyForQuery` mengirim `E`; sisa pernyataan dalam paket tersebut dihentikan.
- DDL `CREATE`/`DROP TABLE` dan `CREATE`/`DROP INDEX` di dalam paket
  multi-pernyataan kini menjadi bagian dari transaksi implisit yang atomik;
  DDL satu pernyataan pada Simple Query tunggal tanpa transaksi eksplisit
  berjalan autocommit.
- Error pada salah satu pernyataan menghentikan sisa pernyataan dalam paket
  tersebut, dikirim sebagai `ErrorResponse` severity `ERROR` (bukan `FATAL`),
  lalu `ReadyForQuery` (`I` untuk transaksi implisit yang di-rollback atau `E`
  untuk transaksi eksplisit yang gagal). Koneksi tetap dapat dipakai untuk
  query berikutnya setelah transaksi eksplisit di-`ROLLBACK`.

### Introspeksi psql

Penyesuaian kueri katalog dibatasi pada satu `SELECT`. Untuk `\d`, psql
menerima ID tabel numerik dari `pg_catalog.icoria_relations`. Kolom, indeks
dan constraint dicocokkan lewat ID serta pasangan skema dan nama tabel
agar deskripsi dua tabel bernama sama tidak tercampur. `\dt`, `\di` dan
`\d` menerima nama eksak atau awalan berakhiran `*`; skema baku `public`.
Lihat [cakupan katalog](SYSTEM_CATALOG.md).

### Extended Query (`P`/`B`/`D`/`E`/`C`/`H`/`S`/`X`)

Pesan frontend: `Parse` (`P`), `Bind` (`B`), `Describe` (`D`), `Execute`
(`E`), `Close` (`C`), `Flush` (`H`), `Sync` (`S`), dan `Terminate` (`X`).

- **Parse** menerima tepat satu pernyataan. Query kosong menjadi prepared
  statement kosong; lebih dari satu pernyataan ditolak `IC3001`. Untuk
  `SELECT`/`INSERT`/`UPDATE`/`DELETE`, server memakai `Session.Prepare`;
  `SHOW`/`SET`, DDL, serta `PREPARE`/`EXECUTE`/`DEALLOCATE` diproses sebagai fallback
  non-prepared dan menolak daftar OID parameter (`IC3001`). Tipe parameter
  ditentukan dari OID Parse eksplisit, lalu tipe deklarasi, lalu inferensi
  skema (`InferParameterTypes`), dan terakhir `TEXT`; OID yang tidak dikenal
  jatuh kembali ke tipe inferensi/deklarasi atau `TEXT`. Nama statement
  bernama ganda ditolak `IC3004` (`42P07`); statement tanpa nama menimpa
  statement sebelumnya dan membatalkan portal tanpa nama.
- **Bind** membuat portal dari statement (`IC3002` bila statement tidak ada).
  Jumlah parameter wajib sama dengan jumlah parameter statement (selisih
  dilaporkan sebagai pelanggaran protokol `08P01`). Daftar kode format
  parameter/hasil boleh kosong (semua teks `0`), satu elemen (berlaku untuk
  semua kolom), atau tepat sepanjang jumlah parameter/kolom; nilai selain `0`
  (teks) dan `1` (biner) ditolak `08P01`. Nilai NULL dibedakan dari byte
  kosong. Nama portal bernama ganda ditolak `IC3004`; portal tanpa nama
  menimpa portal tanpa nama sebelumnya.
- **Describe** target `S` mengirim `ParameterDescription` (`t`) berisi OID
  parameter lalu `RowDescription` atau `NoData` (`n`); target `P` mengirim
  `RowDescription` memakai kode format hasil portal atau `NoData`. Nama yang
  tidak ada menghasilkan `IC3002` (`42P01`); target lain `08P01`.
- **Execute** menjalankan portal (lazily pada Execute pertama). Bila sesi
  belum bertransaksi, Execute pertama memulai transaksi implisit yang
  di-commit atau di-rollback pada `Sync`. `MaxRows` 0 berarti semua baris;
  nilai positif yang lebih kecil dari sisa baris mengirim sejumlah baris itu
  lalu `PortalSuspended` (`s`), dan Execute berikutnya melanjutkan dari baris
  terakhir. Setelah selesai dikirim `CommandComplete`; Execute ulang pada
  portal yang sudah selesai mengembalikan tag yang sama tanpa mengeksekusi
  ulang pernyataan, kecuali pada status `E` portal non-kontrol ditolak
  `25P02` dan portal `COMMIT`/`ROLLBACK` dieksekusi ulang. Portal kosong
  mengirim `EmptyQueryResponse`. DDL dalam pipeline Extended dijalankan ke
  write set transaksi implisit dan di-commit bersama Execute lain saat
  `Sync`; rollback pipeline juga membatalkan DDL.
- **Close** menghapus statement (`S`) atau portal (`P`) lalu mengirim
  `CloseComplete` (`3`); nama yang tidak ada tetap dianggap berhasil. Target
  lain `08P01`.
- **Flush** mem-flush buffer keluaran tanpa mengirim `ReadyForQuery`.
- **Sync** mengakhiri siklus extended dan membersihkan status error/skip.
  Transaksi implisit di-commit bila tidak ada error atau di-rollback bila
  status `E`; portal ditutup, prepared statement tetap, lalu server mengirim
  `ParameterStatus` untuk pengaturan yang berubah karena rollback, dan
  mengirim serta mem-flush `ReadyForQuery` sesuai status sesi (`I`, `T`, atau
  `E`).
- **Terminate** mengakhiri `Serve` tanpa respons. Payload non-kosong ditolak
  `FATAL` `08P01`.

### COPY IN/OUT (`G`/`H`/`d`/`c`/`f`)

`DescribeCopy` memakai katalog transaksi saat menentukan kolom. Tabel
yang baru dibuat dapat langsung dipakai oleh `COPY` sebelum commit.
`ROLLBACK TO` memulihkan skema yang terlihat saat savepoint dibuat.

COPY hanya dilayani pada Simple Query; `Parse` untuk `*sql.CopyStmt` ditolak
`IC3012` (`0A000`) sehingga Extended Query tidak dapat memulai COPY. Bentuk
yang didukung adalah `COPY table [(kolom, ...)] FROM STDIN`,
`COPY table [(kolom, ...)] TO STDOUT`, dan
`COPY (SELECT ...) TO STDOUT`. Opsi menerima sintaks modern
`WITH (FORMAT csv, HEADER true, ...)` maupun legacy `WITH CSV HEADER
DELIMITER ';' NULL ''`; `ENCODING` hanya menerima `UTF8`/`UTF-8`.

Pesan protokol:

| Pesan | Arah | Payload |
|---|---|---|
| `CopyInResponse` (`G`) | server → klien | `Int8` format keseluruhan (`0` teks/CSV, `1` biner), `Int16` jumlah kolom, lalu `Int16` format per kolom |
| `CopyOutResponse` (`H`) | server → klien | format yang sama dengan `CopyInResponse` (byte `H` sama dengan `Flush` arah frontend) |
| `CopyBothResponse` (`W`) | server → klien | konstanta tersedia untuk kelengkapan protokol, tidak dipakai |
| `CopyData` (`d`) | dua arah | potongan data mentah; decoder menyalin payload |
| `CopyDone` (`c`) | dua arah | payload wajib kosong |
| `CopyFail` (`f`) | klien → server | pesan alasan ber-NUL, UTF-8 valid, maksimal 4096 byte |

Alur **COPY FROM STDIN**:

1. Server memvalidasi target, kolom, dan opsi lewat `DescribeCopy` dan
   `ResolveCopyOptions` sebelum mengirim `CopyInResponse`; tabel/kolom tidak
   ada menghasilkan `IC3002`/`IC3003`, opsi tidak sah `IC3012`.
2. `CopyInResponse` dikirim dan di-flush sebelum server membaca `CopyData`.
   Format keseluruhan dan per kolom bernilai `1` untuk binary dan `0` untuk
   teks/CSV.
3. Server mengakumulasi `CopyData` hingga `CopyDone` atau `CopyFail` dengan
   batas total `sql.MaxCopyDataSize` (64 MiB). Bila terlampaui, server mencatat
   `IC6002` (`53200`), mengosongkan buffer, tetap membaca dan membuang
   `CopyData` sampai `CopyDone`/`CopyFail`, lalu mengirim error tanpa menulis
   baris. `CopyFail` normal dibalas `IC3013` (`57014`). Pesan lain selama COPY
   IN adalah pelanggaran protokol fatal `IC4001` (`08P01`).
4. Setelah `CopyDone`, `Session.CopyFrom` mem-parse dan mengonversi seluruh
   data serta memasukkannya secara atomik dalam satu batch; kegagalan satu
   baris membatalkan seluruh COPY. Sukses mengirim `CommandComplete`
   `COPY n`, lalu bila masih ada pernyataan berikutnya dalam Simple Query yang
   sama eksekusi berlanjut.

Alur **COPY TO STDOUT**:

1. `Session.CopyTo` memindai tabel atau mengeksekusi query `SELECT`; metadata
   kolom berasal dari katalog/`Describe` dengan fallback tipe runtime.
2. Hasil diserialisasi lebih dulu oleh `encodeCopyOutChunks` dengan batas
   total 64 MiB (`IC6002` bila terlampaui). Untuk format binary, kolom yang
   tipenya tidak dapat ditentukan ditolak `IC3012` (`0A000`).
3. Server mengirim `CopyOutResponse`, `CopyData` (dipecah menjadi pesan
   maksimal 1 MiB oleh `writeCopyData`), `CopyDone`, lalu `CommandComplete`
   `COPY n`. Error sebelum respons dikirim sebagai `ErrorResponse` biasa dan
   koneksi tetap dapat dipakai.

Format data:

- **text** (default): delimiter satu byte default tab, `NULL` default `\N`.
  Baris dipisah LF (CRLF diterima), baris `\.` menjadi terminator. Escape
  backslash mendukung `\b`, `\f`, `\n`, `\r`, `\t`, `\v`, `\\`, dan oktal
  `\ddd`; delimiter juga dapat di-escape. Nilai yang sama dengan penanda NULL
  di-escape agar roundtrip. `HEADER`, `QUOTE`, dan `ESCAPE` ditolak
  `IC3012`; `NULL ''` ditolak karena tidak dapat membedakan string kosong.
- **csv**: delimiter koma, quote `"`, escape default sama dengan quote, `NULL`
  default string kosong. Mendukung record multi-baris di dalam kutip, kutip
  ganda, escape kustom, `HEADER` (baris pertama dilewati saat COPY FROM dan
  dikirim saat COPY TO), serta NULL hanya untuk field tanpa kutip. Delimiter
  dan quote harus berbeda; `NULL` tidak boleh memuat delimiter/CR/LF.
- **binary**: signature 19 byte `PGCOPY\n\xff\r\n\0`, flag dan panjang area
  ekstensi 32-bit; flag selain nol ditolak `IC3012`. Setiap tuple diawali
  jumlah kolom `Int16`, setiap field diawali panjang `Int32` (`-1` = NULL),
  dan trailer `Int16` `-1` wajib ada tanpa data berlebih. Nilai dikodekan
  sesuai tipe: `BOOL` 1 byte, `INT` 8 byte big-endian, `NUMERIC` base-10000
  PostgreSQL (`ndigits`/`weight`/`sign`/`dscale`), `TIMESTAMP` mikrodetik
  sejak epoch PostgreSQL `2000-01-01 UTC`, `BYTEA` mentah, `TEXT` UTF-8, dan
  `UUID` 16 byte.

Kolom yang tidak disebut pada COPY FROM memakai `DEFAULT`; NULL eksplisit
tetap NULL. Data teks/CSV wajib UTF-8 valid, teks bytea memakai format `\x`
ditambah hex, dan hasil konversi akhir tetap melewati `CastValue`/validasi
constraint (jumlah kolom, panjang, presisi, tipe) sehingga data rusak
menghasilkan `IC3010` (`22P02`) atau `IC3011` (`22003`).

### Transaksi SQL dan ReadyForQuery

- Perintah yang dikenali: `BEGIN`/`START TRANSACTION` dengan `ISOLATION LEVEL`
  (`READ COMMITTED`, `READ UNCOMMITTED`, `REPEATABLE READ`, dan
  `SERIALIZABLE` dengan SSI SQL) serta `READ ONLY`/`READ WRITE`, `COMMIT`/`END`,
  `ROLLBACK`/`ABORT`, `SAVEPOINT`, `ROLLBACK TO SAVEPOINT`,
  `RELEASE SAVEPOINT`, `SET TRANSACTION`, dan `SHOW transaction_isolation`.
  Savepoint mengirim `CommandComplete` dengan tag `SAVEPOINT`, `ROLLBACK`,
  atau `RELEASE`; `ROLLBACK TO` juga mengirim `ParameterStatus` bila
  pengaturan sesi dipulihkan.
- `ReadyForQuery` mengirim `I` (tidak bertransaksi), `T` (transaksi aktif),
  atau `E` (transaksi gagal). Status `E` hanya menerima `ROLLBACK`,
  `ROLLBACK TO`, dan `COMMIT`; perintah lain dibalas `25P02`. `COMMIT` pada
  status `E` melakukan rollback dan membalas tag `ROLLBACK`.
- `BEGIN` di dalam transaksi dibalas `NoticeResponse` (`N`) severity `WARNING`
  kode `25001` lalu tetap sukses tanpa mengubah status. `COMMIT`/`ROLLBACK`
  di luar transaksi dibalas `NoticeResponse` `WARNING` kode `25P01`. Encoder
  `NoticeResponse` mengirim field `S`, `V`, `C`, `M`, opsional `H`, dan
  terminator NUL.
- Portal ditutup saat transaksi selesai (Simple Query yang mengakhiri
  transaksi, `Sync` transaksi implisit, `COMMIT`, atau `ROLLBACK`), sedangkan
  prepared statement tetap tersedia. `SET` di dalam transaksi dibatalkan oleh
  rollback dan server mengirim `ParameterStatus` untuk nilai yang kembali.
- Pengawas timeout aktif me-rollback transaksi yang melewati
  `idle_in_transaction_timeout` (`IC4003`/`25P03`) atau `max_txn_age`
  (`IC2005`/`25006`). Koneksi tidak ditutup dari goroutine pengawas secara
  langsung; error fatal tertunda dikirim sebagai `FATAL` sebelum pesan
  berikutnya diproses, lalu `Serve` berakhir. Batas write set
  (`txn_max_writes`, `txn_max_bytes`, dan kapasitas batch engine) menghasilkan
  `IC2004`/`54000` pada pernyataan yang melampaui batas.
- `Terminate`, EOF tanpa `Terminate`, pembatalan context `Serve`, dan shutdown
  server selalu me-rollback transaksi aktif serta melepas kunci dan snapshot.

### Error recovery dan pipelining

Kesalahan pada Extended Query menghasilkan `ErrorResponse` severity `ERROR`,
lalu seluruh pesan berikutnya diabaikan kecuali `Flush`, `Sync` dan `Terminate`
sampai `Sync` berikutnya. `Flush` mengirim error tanpa mengakhiri siklus
agar klien yang menunggu hasil Parse/Describe dapat mengirim `Sync`.
Error tersebut dibiarkan di buffer keluaran dan
baru di-flush pada `Sync`/`Flush` (atau saat buffer penuh), sehingga klien
yang menulis batch pipelined (`Parse`+`Bind`+`Execute`+`Sync` atau beberapa
`Execute` dalam satu tulis) tidak deadlock dengan pipe tak ber-buffer.
Keluaran memakai `bufio.Writer` 64 KiB.

Pesan frontend yang tidak dikenal, pelanggaran framing (`ReadMessage`), dan
kegagalan I/O bersifat fatal: server mengirim `ErrorResponse` severity
`FATAL` (bila masih memungkinkan) lalu `Serve` mengembalikan error
(`IC4001`/`IC4002`). EOF bersih tanpa `Terminate` mengakhiri `Serve` dengan
`nil`.

### Format parameter dan hasil

Pemetaan OID PostgreSQL yang didukung:

| Tipe SQL | OID keluaran | OID masukan yang diterima |
|---|---|---|
| `BOOL` | `16` | `16` |
| `BYTEA` | `17` | `17` |
| `INT` | `20` (`INT8`) | `20`, `21` (`INT2`), `23` (`INT4`), `26` (`OID`) |
| `TEXT` | `25`, atau `1043` (`VARCHAR`) dengan typmod bila panjang ditetapkan | `25`, `1043`, `1042` (`BPCHAR`), `114` (`JSON`), `3802` (`JSONB`) |
| `NUMERIC` | `1700` | `1700`, `700` (`FLOAT4`), `701` (`FLOAT8`) |
| `TIMESTAMP` | `1114` | `1114`, `1184` (`TIMESTAMPTZ`) |
| `UUID` | `2950` | `2950` |

Format teks dan biner didukung untuk parameter maupun hasil: `BOOL` teks
`t`/`f` dan biner 1 byte; integer 2/4/8 byte big-endian; `FLOAT4`/`FLOAT8`
IEEE-754 big-endian; `NUMERIC` teks desimal dan biner format PostgreSQL
(base 10000, `ndigits`/`weight`/`sign`/`dscale`); `BYTEA` teks `\x` + hex dan
biner mentah; `TEXT` UTF-8; `TIMESTAMP`/`TIMESTAMPTZ` teks
`YYYY-MM-DD HH:MM:SS[.ffffff]` dan biner mikrodetik sejak epoch PostgreSQL
`2000-01-01 00:00:00 UTC`; `UUID` teks kanonik dan biner 16 byte. Nilai
NULL selalu dikirim sebagai panjang `-1` pada `DataRow`. Teks query/hasil
harus UTF-8 valid; nilai teks parameter yang tidak dapat di-parse untuk tipe
tujuan menghasilkan `IC3010` (`22P02`). Decoder numeric biner menolak
`ndigits`/`dscale`/panjang tidak konsisten (`IC3010`).

## 6. ErrorResponse dan pemetaan SQLSTATE

Error handshake/protokol fatal dan error query dikirim sebagai
`ErrorResponse` (`E`) dengan field `S`/`V` sesuai tingkat keparahan
(`FATAL` untuk kegagalan handshake/koneksi, `ERROR` untuk kegagalan query),
`C=<SQLSTATE>`, `M=<pesan aman>`, dan terminator NUL. Bila tersedia,
`ErrorResponse` juga menyertakan `H=<hint>` dan `P=<posisi>`; `P` adalah
indeks karakter 1-based di dalam teks query (bukan offset byte) dan dihitung
dari `*sql.ParseError`. Detail internal (`errs.Error.Detail`) dan `Cause`
tidak pernah dikirim; field `D` tidak dipakai.

Semua error dinormalisasi oleh `sql.NormalizeError`/
`sql.NormalizeErrorWithSource` (`internal/sql/errors.go`) sebelum dikirim dan
pada batas API publik `Session` (`ExecuteSQL`, `Execute`, `Prepare`,
`PreparedStatement.Execute`, `Describe`, `DescribeCopy`, `CopyFrom`,
`CopyTo`) serta `Catalog` (`OpenCatalog`, `ApplyDDL`):

- `*errs.Error` yang sudah ada (langsung atau dibungkus `%w`) dipertahankan
  beserta `Cause`-nya sehingga `errors.Is`/`errs.Is` tetap bekerja.
- `*sql.ParseError` → `IC3001` (`42601`) dengan `P` posisi karakter dan `H`.
- `context.Canceled` → `IC3013` (`57014`), `context.DeadlineExceeded` →
  `IC3014` (`57014`).
- Sentinel `internal/txn`: `ErrWriteConflict`/`ErrSerializationFailure` →
  `IC2001` (`40001`), `ErrDeadlock` → `IC2002` (`40P01`),
  `ErrLockNotAvailable`/`ErrLockSkipped` → `IC2003` (`55P03`),
  `ErrTxnTooLarge` → `IC2004` (`54000`), `ErrTxnExpired` → `IC2005`
  (`25006`), `ErrTxnClosed` → `IC2008` (`25000`), `ErrInvalidIsolation` →
  `IC3010` (`22P02`), `ErrUnsupportedIsolation` → `IC3012` (`0A000`),
  `ErrSavepointNotFound`/`mvcc.ErrNotFound` → `IC3002` (`42P01`) untuk
  penyimpanan internal/objek umum, sedangkan savepoint SQL yang tidak ada
  menghasilkan `IC2012` (`3B001`);
  `ErrEmptySavepointName`/`ErrEmptyKey`/`ErrInvalidLockOwner`/
  `ErrInvalidLockMode`/`ErrInvalidLimits` → `IC3001` (`42601`). Jalur
  penguncian SQL tetap memetakan transaksi kedaluwarsa pada
  `SELECT ... FOR UPDATE/SHARE` ke `IC2008` agar perilaku ADR-0042 terjaga.
- Sentinel `kv`: `ErrCorruption` → `IC1001` (`XX001`), `ErrIO` → `IC1004`
  (`53100`), `ErrClosed`/`ErrLocked` → `IC4002` (`08006`),
  `ErrWriteStall` → `IC6003` (`53400`); bila error KV membawa kode rinci di
  dalam dua `%w` (`IC1002`/`IC1003`/`IC4002`/`IC6003`), kode rinci itu yang
  dipakai.
- Error non-katalog yang tidak dikenali dipetakan ke `IC1000` (`XX000`)
  dengan `M="kesalahan internal"` tanpa membocorkan pesan aslinya.

Pemetaan lengkap kode katalog:

| Kode | SQLSTATE | Kondisi |
|---|---|---|
| `IC1000` | `XX000` | kesalahan internal tak terduga |
| `IC1001` | `XX001` | WAL/data korup |
| `IC1002` | `XX001` | checksum blok gagal |
| `IC1003` | `XX001` | manifest/katalog/baris/indeks korup |
| `IC1004` | `53100` | ruang disk habis / kesalahan I/O |
| `IC1006` | `XX000` | data dibuat versi lebih baru |
| `IC2001` | `40001` | konflik tulis-menulis / kegagalan serialisasi |
| `IC2002` | `40P01` | deadlock terdeteksi |
| `IC2003` | `55P03` | kunci tidak tersedia (`NOWAIT`/timeout) |
| `IC2004` | `54000` | transaksi terlalu besar / batas ukuran |
| `IC2005` | `25006` | transaksi melebihi `max_txn_age` |
| `IC2006` | `25006` | tulis pada transaksi/replika read-only |
| `IC2007` | `54000` | batas debt flush terlampaui |
| `IC2008` | `25000` | transaksi tidak aktif/tertutup |
| `IC2009` | `25P01` | perintah transaksi/savepoint di luar transaksi |
| `IC2010` | `25001` | transaksi sudah aktif / status transaksi tidak sesuai |
| `IC2011` | `25P02` | transaksi berstatus gagal menunggu rollback |
| `IC2012` | `3B001` | savepoint SQL tidak ditemukan |
| `IC3001` | `42601` | parse SQL gagal, argumen/sintaks tidak valid |
| `IC3002` | `42P01` | tabel/statement/portal/kunci/objek internal tidak ada |
| `IC3003` | `42703` | kolom tidak ada |
| `IC3004` | `42P07` | tabel/statement/portal sudah ada |
| `IC3005` | `23505` | pelanggaran unique/primary key |
| `IC3006` | `23503` | pelanggaran foreign key |
| `IC3007` | `23502` | pelanggaran not null |
| `IC3008` | `23514` | pelanggaran check |
| `IC3009` | `22012` | pembagian dengan nol |
| `IC3010` | `22P02` | representasi teks/parameter/nilai tidak valid |
| `IC3011` | `22003` | numerik di luar rentang |
| `IC3012` | `0A000` | fitur belum didukung |
| `IC3013` | `57014` | query dibatalkan |
| `IC3014` | `57014` | statement timeout |
| `IC3015` | `54001` | query terlalu kompleks |
| `IC4001` | `08P01` | pelanggaran protokol/format pesan |
| `IC4002` | `08006` | I/O, koneksi, atau database tertutup/terkunci |
| `IC4003` | `25P03` | timeout idle dalam transaksi |
| `IC5001` | `28P01` | proof SCRAM/kata sandi salah |
| `IC5002` | `28000` | autentikasi gagal/konfigurasi auth buruk |
| `IC5003` | `42501` | hak tidak cukup |
| `IC5004` | `28000` | akun terkunci |
| `IC6001` | `53300` | terlalu banyak koneksi |
| `IC6002` | `53200` | anggaran memori / batas data COPY 64 MiB |
| `IC6003` | `53400` | timeout write stall |
| `IC7001` | `XX001` | verifikasi AEAD gagal |
| `IC7002` | `58030` | kunci/KDF tidak tersedia |
| `IC7003` | `08004` | klien tidak mendukung PQC untuk profil high |
| `IC7004` | `XX001` | tanda tangan tidak valid |
| `IC8001` | `25006` | bukan leader |
| `IC8002` | `57P03` | lag replika melebihi batas |
| `IC9001` | `XX001` | verifikasi backup gagal |

Error I/O/EOF tidak diikuti ErrorResponse karena koneksi sudah tidak dapat
dipercaya. Pemanggil tetap bertanggung jawab menutup koneksi setelah
`Accept`/`Serve` mengembalikan error.

## 7. API ringkas

- `pg.NewServer(ServerOptions{TLS, Auth, Env})` memvalidasi konfigurasi
  (`Lookup`, `Rand`, `DummyIterations` 0 = default, `RequireChannelBinding`,
  dan `Env` untuk pengawas timeout transaksi). Bila `Env` nil, pengawas latar
  nonaktif dan pemeriksaan timeout tetap berjalan lazy pada pernyataan SQL.
- `(*pg.Server).Accept(env.Conn) (*pg.Conn, error)` menjalankan seluruh
  handshake. Semua I/O jaringan lewat `env.Conn` sehingga dapat diuji dengan
  koneksi in-memory.
- `(*pg.Conn).Serve(ctx, *sql.Session) error` menjalankan sesi query lengkap
  termasuk pipelining dan Terminate.
- `pg.ReadStartupPacket`, `pg.ParseStartup`, `pg.EncodeStartupMessage`,
  `pg.ReadMessage`, `pg.WriteMessage`, `pg.WriteError`, `pg.WriteQueryError`,
  `pg.EncodeSimpleQuery`/`EncodeParse`/`EncodeBind`/`EncodeDescribe`/
  `EncodeExecute`/`EncodeClose`, serta decoder `DecodeQuery`/`DecodeParse`/
  `DecodeBind`/`DecodeDescribe`/`DecodeExecute`/`DecodeClose`, dan
  `EncodeCopyData`/`EncodeCopyDone`/`EncodeCopyFail`/`DecodeCopyData`/
  `DecodeCopyDone`/`DecodeCopyFail` adalah encoder/decoder wire yang dipakai
  bersama lapisan query/COPY.
- `(*sql.Session).DescribeCopy`, `CopyFrom`, `CopyTo`, `ResolveCopyOptions`,
  `CopyStmt`/`CopyDirection`, `CopyOutResult`, `CopyOptions`, dan
  `MaxCopyDataSize` adalah API COPY di `internal/sql`; serialisasi hasil COPY
  TO dilakukan lapisan wire (`internal/wire/pg/copy.go`).
- `auth.NewServer`/`auth.Server.Begin`/`Continue` dan
  `auth.NewClient`/`Client.FirstMessage`/`HandleServerFirst`/
  `VerifyServerFinal` menyediakan mesin SCRAM sisi server dan klien untuk
  pengujian internal.

## 8. Pengujian dan batas

Uji unit mencakup KAT RFC 7677, roundtrip SCRAM non-PLUS dan PLUS, username
escape, password salah, pengguna tak dikenal, downgrade `y`, penolakan
mekanisme/format/panjang pesan, negosiasi SSL/GSS/Cancel, ErrorResponse, dan
`-race`. Untuk lapisan query diuji Simple Query multi-statement/tipe/NULL/
query kosong/pemulihan error, `PREPARE`/`EXECUTE`/`DEALLOCATE` level SQL,
Extended Query Parse/Bind/Describe/Execute/Close/Sync/Flush, format teks dan
biner seluruh tipe, `MaxRows`/`PortalSuspended`/resume, DML `RETURNING` dan
`NoData`, inferensi parameter, DDL fallback, error skip sampai `Sync`,
pipelining, Terminate, validasi argumen `Serve`, decoder payload rusak, COPY
IN/OUT teks/CSV/biner (termasuk NULL, escape/quoting, header, bytea, numeric,
timestamp, UUID, batas 64 MiB, `CopyFail`, data rusak, pesan tak terduga
fatal, multi-statement/pipelining, dan penolakan COPY Extended), serta
`-race`. Fuzz target: `FuzzAuth_scramServer` (internal/auth),
`FuzzWireDecoder` dan `FuzzQueryDecoder` (internal/wire/pg), serta
`FuzzCopyData` (internal/sql) untuk parser data dan decoder nilai COPY
text/CSV/binary.

Pengujian tahap 4 mencakup savepoint Simple Query (pembuatan, rollback,
release, nama ganda LIFO, status `E`→`T`, dan pemulihan `ParameterStatus`),
error `3B001` untuk savepoint tidak dikenal, pengawas idle dengan jam virtual
dan `env.RealEnv`, pengiriman `FATAL 25P03`, serta pelepasan kunci setelah
timeout. Uji SQL mencakup batas `MaxWrites`/`MaxBytes`, kapasitas batch
engine, `max_txn_age`, konfigurasi negatif, dan pemulihan kuota write set
lewat savepoint. Pengujian tahap 5 mencakup DDL+DML atomik pada Simple Query
multi-pernyataan dan Extended pipeline, commit/rollback, serta metadata
objek baru.

Belum termasuk: CancelRequest nyata, portal cursor dengan
`DECLARE`/`FETCH`,
katalog PostgreSQL luas (tersedia `pg_catalog.pg_tables`, `pg_catalog.pg_indexes`, `pg_catalog.icoria_index_detail`, `pg_catalog.icoria_constraint_detail`, dan `information_schema.schemata/tables/columns`; rewrite wire terbatas membuat `psql` mendukung `\dt`, `\d`/`\d+ <tabel>` beserta daftar indeks serta constraint `CHECK`/foreign key, `\di`, `\l`, `\du`, `\dn`, `\db`, serta hasil kosong `\ds`/`\dv`/`\dm`/`\df`/`\dT`/`\dL`/`\do`; trigger dan katalog internal lain belum tersedia), batas waktu baca/tulis koneksi,
rate limit login, RBAC. Lihat
[DECISIONS.md](DECISIONS.md) ADR-0043/ADR-0044/ADR-0045/ADR-0046/ADR-0052/ADR-0054/ADR-0056
dan [TESTING_QUALITY.md](TESTING_QUALITY.md).
