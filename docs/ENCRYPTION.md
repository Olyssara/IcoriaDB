# Enkripsi Data

Spesifikasi enkripsi at-rest, in-transit, dan batas perlindungannya. Algoritma dan standar: [PQC.md](PQC.md). Format byte: [ON_DISK_FORMAT.md](ON_DISK_FORMAT.md).

> Status: **terenkripsi default (lapisan KV/engine)**. SSTable, WAL, manifest, blob log, dan file spill memakai AES-256-GCM dengan DEK per file/segmen yang dibungkus Keyring (file spill memakai DEK efemeral sesi), reader tetap menerima file plaintext lama untuk migrasi eksplisit, dan `kv.Open`/`engine.Open` menolak database tanpa `Keyring` kecuali `InsecureNoEncryption`. Master key dikelola sebagai file 32 byte mode `0400` di luar data dir (`icoriadb keys init`, `--key-file` atau env `ICORIADB_MASTER_KEY_FILE`). Autentikasi klien SCRAM-SHA-256/SCRAM-SHA-256-PLUS (channel binding `tls-server-end-point`) tersedia di `internal/auth` dan `internal/wire/pg` ([POSTGRES_PROTOCOL](POSTGRES_PROTOCOL.md)); Backup/escrow ML-KEM, passphrase/HSM/KMS, dan rotasi KEK (`keys rewrap`) belum diimplementasikan; TLS hybrid tetap Fase 5 ([ROADMAP](ROADMAP.md)).

## 1. Kebijakan: terenkripsi secara default

Target produksi: **tidak ada data pengguna yang ditulis plaintext ke disk**. Kebijakan ini ditegakkan di `engine.Open`/`kv.Open`: `Keyring` wajib dan file plaintext ditolak, kecuali opsi eksplisit `InsecureNoEncryption` (hanya untuk pengembangan/uji). Paket rendah (`internal/wal`, `internal/manifest`) masih menerima `Keyring == nil` sebagai plaintext untuk test level rendah; kebijakan wajib tidak boleh dilewati lewat API publik.

| Mode | Perilaku |
|---|---|
| `required` (default) | Semua file data terenkripsi. `kv.Open`/`engine.Open` menolak start tanpa `Keyring` (`IC7002`) |
| `disabled` | Hanya dengan `InsecureNoEncryption` / `--insecure-no-encryption`. Peringatan keras tiap start, **ditolak** (`IC7002`) pada profil `high` dan bila listener bukan loopback (`config.StartPolicy`). Tidak boleh digabung dengan master key (`IC2004`) |

Mengubah data plaintext lama ke terenkripsi: `icoriadb encrypt` membuka database dengan `AllowPlaintextMigration`, memutar manifest ke format terenkripsi, mem-flush memtable, menulis ulang seluruh SST/blob lewat compaction, lalu menghapus segmen WAL lama setelah manifest mencakup sequence-nya. Migrasi bersifat sinkron: pada `kv.Open`, `AllowPlaintextMigration` menonaktifkan worker flush/compaction latar otomatis, dan migrasi memerlukan tanpa snapshot aktif.

## 2. Apa itu "enkripsi PQC" di IcoriaDB

Jujur dan presisi, karena istilah ini sering disalahpahami:

| Lapisan | Algoritma | Tahan kuantum? |
|---|---|---|
| **Enkripsi data** (blok SSTable, WAL, blob, backup) | **AES-256-GCM** (opsi ChaCha20-Poly1305) | **Ya.** Kunci 256-bit tetap ~128-bit terhadap algoritma Grover |
| **Pembungkusan/pertukaran kunci** (KEK, escrow, backup ke penerima, TLS) | **ML-KEM-768/1024** (FIPS 203), hybrid dengan X25519 di TLS | **Ya** |
| **Tanda tangan** (manifest backup, audit, rilis, identitas node) | **ML-DSA-65/87** (FIPS 204), SLH-DSA untuk root | **Ya** |
| Turunan kunci dan hash | HKDF-SHA-384, SHA3, Argon2id | **Ya** |

Artinya: data tidak dienkripsi langsung oleh "cipher PQC" (tidak ada standar seperti itu untuk data massal). Yang rentan terhadap komputer kuantum adalah **kriptografi kunci publik** (RSA/ECDH/ECDSA), dan itulah yang diganti. Cipher simetris 256-bit sudah aman. Sistem ini sejalan dengan arahan NIST dan CNSA 2.0.

## 3. Apa saja yang dienkripsi

| Data | Dienkripsi | Kunci |
|---|---|---|
| Blok SSTable (data, index, filter, properties) | Ya | DEK per file |
| Record WAL (record fisik AEAD, header 64 B + wrapped DEK + padding 4 KB) | Ya | DEK per segmen |
| Blob log (nilai besar) | Ya | DEK per file |
| **Manifest** (memuat rentang key, jadi bisa membocorkan data; `format_ver=2`) | Ya | DEK per manifest |
| File spill sementara (sort/hash ke disk) | Ya, kunci efemeral hanya di memori, musnah saat proses berhenti | DEK sesi |
| Backup dan arsip WAL | Ya | DEK dibungkus ke satu atau lebih kunci publik ML-KEM |
| Keyring | Ya | Master Key |
| Lalu-lintas klien dan replikasi | TLS 1.3 hybrid ML-KEM, mTLS antar-node | Kunci sesi |
| Dump logis (`icoriadb dump`) | Ya bila `--encrypt` (default saat ke file) | |
| Log teks | Tidak berisi data/rahasia (diredaksi), tidak dienkripsi | n/a |

## 4. Yang TIDAK tertutup (batas jujur)

- **Metadata file:** nama, jumlah, ukuran, waktu modifikasi, dan pola akses I/O tetap terlihat oleh yang punya akses disk. Panjang blok setelah kompresi bocor secara kasar.
- **Header file** (magic, `suite_id`, `file_id`, `kek_ver`, `nonce_prefix`, DEK **terbungkus**) tidak dienkripsi. Tidak berisi data pengguna.
- **Data in-use di RAM berupa plaintext** (block cache opsional menyimpan blok terdekripsi; `BlockCacheBytes=0` menonaktifkannya). Jika diaktifkan, anggaran hanya membatasi payload; metadata menambah overhead. Perlu: swap dienkripsi atau dimatikan, `mlock` untuk kunci, core dump dimatikan, dan host yang tepercaya. Lawan dengan akses root + memori **di luar lingkup** (lihat [THREAT_MODEL](THREAT_MODEL.md)); mitigasi tambahan: confidential computing.
- **Penyerang yang bisa menjalankan query** melihat data sesuai haknya (enkripsi bukan pengganti RBAC/RLS).
- **Integritas bukan kerahasiaan:** AEAD mendeteksi perubahan, tetapi tidak mencegah penghapusan/rollback file utuh. Rollback dideteksi lewat hash manifest dan nomor urut WAL/HLC (bukan jaminan mutlak tanpa anchor eksternal).

## 5. Hirarki kunci

```text
Master Key (256-bit, di LUAR data dir)
   │  HKDF-SHA-384, label "icoria/v1/kek"
   ▼
 KEK (versi N)  ──wrap (AES-256-GCM)──▶  DEK per file (acak, 256-bit)
                                          │
                                           ▼  enkripsi blok SST v2/v3: AES-256-GCM(nonce=prefix‖offset, AAD=header‖file_id‖offset‖compression)
 KEK ──ML-KEM-768/1024 KEM-DEM──▶ ekspor ke escrow / penerima backup / KMS
```

- **Master Key tidak pernah disimpan berdampingan dengan data.** Default zero-config: file kunci `0400` di direktori kunci terpisah (`/etc/icoriadb/` atau `~/.icoriadb/keys/`, **bukan** di `data/`). Ini melindungi dari pencurian volume data, snapshot disk, dan backup. **Tidak** melindungi dari penyerang yang sudah punya root di host. Untuk produksi gunakan sumber berikut.

| Sumber Master Key | Perlindungan |
|---|---|
| `file` (default) | Pisah dari data, izin ketat |
| `passphrase` | Argon2id, dimasukkan operator saat start (atau via secret manager) |
| `tpm` | Terikat hardware/boot state |
| `pkcs11` / HSM | Kunci tidak pernah keluar perangkat |
| `kms` (Vault, AWS/GCP/Azure KMS) | Pembungkusan jarak jauh, akses diaudit |

## 6. Aturan kriptografi implementasi

1. Nonce AEAD **tidak pernah berulang**: `nonce_prefix(8 acak per file)‖counter(4)`; DEK dirotasi sebelum 2^32 blok/record.
2. Pada SST v2 dan v3, AAD mengikat `header‖file_id‖offset‖compression` sehingga blok tidak bisa dipindah/ditukar. Compression disimpan jelas, ditambahkan ke AAD; CRC32C melindungi `ciphertext‖compression`, tag AEAD melindungi payload. Compression yang didukung: `0=none`, `1=lz4`, `2=zstd`.
3. Kompresi dilakukan **sebelum** enkripsi (kompresi hanya pada data tersimpan, bukan kanal interaktif berkontrol penyerang).
4. Verifikasi tag **sebelum** memakai data. Kegagalan = `IC7001`, bukan data parsial.
5. Kunci di memori: `mlock`, zeroize setelah dipakai, tidak di-log, dikecualikan dari core dump.
6. Hanya `crypto/*` stdlib Go atau `circl`. Tanpa implementasi kripto sendiri.
7. Setiap format membawa `suite_id` (crypto agility), lihat bagian 7.

## 7. Suite

| `suite_id` | Enkripsi data | KDF | Keterangan |
|---|---|---|---|
| 0 | tanpa enkripsi | n/a | **Hanya mode insecure** |
| 1 | AES-256-GCM | HKDF-SHA-384 | Default |
| 2 | ChaCha20-Poly1305 | HKDF-SHA-384 | Untuk CPU tanpa AES hardware (butuh ADR dependency `x/crypto`) |

KEM dan tanda tangan dicatat terpisah di keyring dan manifest backup (profil `standard`: ML-KEM-768/ML-DSA-65, `high`: ML-KEM-1024/ML-DSA-87).

## 8. Konfigurasi

```toml
[encryption]
mode       = "required"          # required | disabled (insecure)
suite      = "aes256gcm"         # aes256gcm | chacha20poly1305
key_source = "file"              # file | passphrase | tpm | pkcs11 | kms
key_file   = "/etc/icoriadb/master.key"
kek_rotation = "90d"
escrow_recipients = []           # kunci publik ML-KEM untuk escrow
```

## 9. Operasi

```bash
icoriadb keys init --out /etc/icoriadb/master.key --data ./data
                                        # buat Master Key 32 byte mode 0400 di luar data dir
icoriadb encrypt --data ./data --key-file /etc/icoriadb/master.key
                                        # migrasi DB plaintext lama ke terenkripsi
icoriadb encryption status --data ./data [--json]
                                        # ringkasan header file (manifest/WAL/SST/blob/tmp)
icoriadb check --data ./data --key-file /etc/icoriadb/master.key --verify-encryption
                                        # verifikasi read-only: replay manifest/WAL,
                                        # iterasi SST/blob, SHA-384, tag AEAD, tanpa plaintext
icoriadb start --data ./data --key-file /etc/icoriadb/master.key
                                        # validasi kebijakan enkripsi (server SQL Fase 5)
```

Master key juga dapat diberikan lewat env `ICORIADB_MASTER_KEY_FILE`; file harus regular (bukan symlink), berukuran tepat 32 byte, mode `0400`, dan berada di luar direktori data. Perintah yang belum tersedia: `keys rotate`, `keys rewrap`, `keys export`, backup terenkripsi ML-KEM.

```sql
SELECT * FROM icoria_encryption_status;   -- mode, suite, kek_ver, file terenkripsi/tidak, koneksi non-PQ
```

## 10. Verifikasi bahwa tidak ada plaintext

Pengujian yang berjalan di CI melalui `go test ./...` (tanpa perubahan workflow):

1. **Uji penanda (canary scan):** `cmd/icoriadb/main_test.go` menulis nilai unik via `kv`, memigrasikan database plaintext (inline + blob) dengan `icoriadb encrypt`, lalu memindai semua file mentah dan memastikan canary tidak ada; `internal/wal`, `internal/manifest`, `internal/spill`, `internal/engine/blob_test.go` menguji canary pada level paket.
2. **Uji header/format:** file terenkripsi wajib berheader `ICDB`, padding nol 4 KB, dan tipe file sesuai.
3. **Uji tamper:** 1 bit pada header/padding/payload WAL, manifest, SST, dan blob harus terdeteksi (`IC7001`/`IC1001`), termasuk `check --verify-encryption`.
4. **Uji pemindahan blok/record:** AAD mengikat header, `file_id`, offset, dan compression/record sehingga pemindahan ditolak.
5. **Uji kunci salah/tidak ada:** `kv.Open`/`engine.Open` dan `check` menolak (`IC7001`/`IC7002`) tanpa membocorkan data.
6. **Uji migrasi idempoten:** `icoriadb encrypt` dapat dijalankan ulang dan status pasca-migrasi menunjukkan semua file terenkripsi.
7. **Uji kebijakan start:** `--insecure-no-encryption` ditolak pada profil `high` dan listener non-loopback, memberi peringatan di loopback, dan tidak boleh digabung master key.
8. Belum tercakup: uji nonce jutaan blok, crash saat rotasi KEK, entropi statistik, KAT/ACVP ML-KEM/ML-DSA, interop OpenSSL 3.5+ (menyusul Fase 7/TLS).

## 11. Dampak performa

Target overhead < 10% throughput pada CPU dengan AES-NI/ARMv8 crypto. Dekripsi per blok 4-16 KB, hasil disimpan di block cache (plaintext di RAM). Jalur tulis mengenkripsi saat flush/compaction dan record WAL (bisa digabung per group commit).

## 12. Kepatuhan

Mendukung kontrol enkripsi di [COMPLIANCE.md](COMPLIANCE.md) (GDPR Art. 32, PCI DSS Req. 3, ISO 27001 8.24). Crypto-shredding: menghapus KEK/DEK membuat data (termasuk backup) tak terbaca.
