# Protokol PostgreSQL

Spesifikasi implementasi wire protocol PostgreSQL v3 IcoriaDB. Cakupan saat
ini adalah **handshake**: StartupMessage 3.0, SSLRequest/GSSENCRequest,
CancelRequest, dan autentikasi SCRAM-SHA-256/SCRAM-SHA-256-PLUS. Simple dan
Extended Query, COPY, pemetaan SQLSTATE penuh, serta TLS PQC menyusul pada
item Fase 5 berikutnya.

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
   ditawarkan. Implementasi TLS mengikuti item Fase 5 terpisah.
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
- Server menolak atribut wajib `m=` yang tak diketahui, atribut ganda,
  `authzid` tak kosong, bukti (proof) bukan 32 byte, dan nonce/channel
  binding yang tidak cocok. Proof salah menghasilkan `IC5001`; urutan pesan
  atau format pesan salah menghasilkan `IC4001`.

### Alur pesan

1. Server mengirim `AuthenticationSASL` (`R`, kode 10). Mekanisme yang
   ditawarkan: `SCRAM-SHA-256-PLUS` lebih dulu bila channel binding tersedia,
   lalu `SCRAM-SHA-256` kecuali `RequireChannelBinding` aktif.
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
tulis pesan untuk lapisan query. ReadyForQuery dan parameter runtime
dikirim bersama lapisan query pada item berikutnya.

### Channel binding dan downgrade

Untuk `SCRAM-SHA-256-PLUS`, `c=` wajib sama dengan GS2 header
`p=tls-server-end-point,,` diikuti hash `tls-server-end-point` sertifikat
server. Hash memakai algoritma tanda tangan sertifikat (SHA-384 untuk
RSA/ECDSA SHA-384, SHA-512 untuk SHA-512); MD5, SHA-1, Ed25519, dan algoritma
tak dikenal memakai SHA-256 sesuai konvensi PostgreSQL. Klien yang mendukung
channel binding tetapi memilih mekanisme non-PLUS mengirim flag GS2 `y`;
server yang memiliki data channel binding menolak `y` sebagai upaya downgrade
(`IC5002`), sedangkan server tanpa TLS/channel binding menerima `y`.

## 5. ErrorResponse

Error protokol/autentikasi dikirim sebagai `ErrorResponse` (`E`) dengan field
`S=FATAL`, `V=FATAL`, `C=<SQLSTATE>`, `M=<pesan aman>`, dan terminator NUL.
Detail internal (`errs.Error.Detail`) dan `Cause` tidak pernah dikirim.
Pemetaan kode yang dipakai handshake:

| Kode | SQLSTATE | Kondisi |
|---|---|---|
| `IC4001` | `08P01` | pelanggaran protokol/format pesan |
| `IC4002` | `08006` | I/O atau upgrade TLS gagal |
| `IC5001` | `28P01` | proof SCRAM salah (termasuk pengguna tak dikenal) |
| `IC5002` | `28000` | parameter user hilang, mekanisme/channel binding tidak sah, konfigurasi auth buruk |

Error I/O/EOF tidak diikuti ErrorResponse karena koneksi sudah tidak dapat
dipercaya. Pemanggil tetap bertanggung jawab menutup koneksi setelah
`Accept` mengembalikan error.

## 6. API ringkas

- `pg.NewServer(ServerOptions{TLS, Auth})` memvalidasi konfigurasi
  (`Lookup`, `Rand`, `DummyIterations` 0 = default, `RequireChannelBinding`).
- `(*pg.Server).Accept(env.Conn) (*pg.Conn, error)` menjalankan seluruh
  handshake. Semua I/O jaringan lewat `env.Conn` sehingga dapat diuji dengan
  koneksi in-memory.
- `pg.ReadStartupPacket`, `pg.ParseStartup`, `pg.EncodeStartupMessage`,
  `pg.ReadMessage`, `pg.WriteMessage`, `pg.WriteError` adalah decoder/encoder
  wire yang dipakai bersama lapisan query nanti.
- `auth.NewServer`/`auth.Server.Begin`/`Continue` dan
  `auth.NewClient`/`Client.FirstMessage`/`HandleServerFirst`/
  `VerifyServerFinal` menyediakan mesin SCRAM sisi server dan klien untuk
  pengujian internal.

## 7. Pengujian dan batas

Uji unit mencakup KAT RFC 7677, roundtrip SCRAM non-PLUS dan PLUS, username
escape, password salah, pengguna tak dikenal, downgrade `y`, penolakan
mekanisme/format/panjang pesan, negosiasi SSL/GSS/Cancel, ErrorResponse, dan
`-race`. Fuzz target: `FuzzAuth_scramServer` (internal/auth) dan
`FuzzWireDecoder` (internal/wire/pg).

Belum termasuk pada item ini: TLS 1.3 hybrid X25519MLKEM768 dan
`tls.require_pq`, sertifikat self-signed otomatis, batas waktu baca/tulis
koneksi, rate limit login, RBAC, serta pemetaan SQLSTATE seluruh kode SQL.
Lihat [DECISIONS.md](DECISIONS.md) ADR-0043 dan
[TESTING_QUALITY.md](TESTING_QUALITY.md).
