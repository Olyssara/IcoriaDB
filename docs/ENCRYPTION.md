# Enkripsi Data

Spesifikasi enkripsi at-rest, in-transit, dan batas perlindungannya. Algoritma dan standar: [PQC.md](PQC.md). Format byte: [ON_DISK_FORMAT.md](ON_DISK_FORMAT.md).

> Status: **prototipe lokal**. SSTable dan blob log mendukung AES-256-GCM per blok/record, DEK per file dibungkus Keyring, dan reader kompatibel dengan SST/blob plaintext lama. Enkripsi belum wajib/default di seluruh database: WAL, manifest, backup, CLI pengelolaan kunci, dan kebijakan mode belum diimplementasikan. TLS hybrid tetap Fase 5 ([ROADMAP](ROADMAP.md)).

## 1. Kebijakan: terenkripsi secara default

Target produksi: **tidak ada data pengguna yang ditulis plaintext ke disk**. Prototipe sekarang belum memenuhi kebijakan itu secara menyeluruh; Keyring SST opsional dan file plaintext masih dapat dibuat/dibaca.

| Mode | Perilaku |
|---|---|
| `required` (default) | Semua file data terenkripsi. Server menolak start bila kunci tidak tersedia |
| `disabled` | Hanya dengan flag `--insecure-no-encryption`. Peringatan keras tiap start, tercatat di audit, **ditolak** pada profil `high` dan bila listen bukan loopback |

Mengubah mode pada data yang sudah ada: `icoriadb encrypt` (tulis ulang lewat compaction, online). Menonaktifkan enkripsi memerlukan konfirmasi eksplisit.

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
| Record WAL | Ya | DEK per segmen |
| Blob log (nilai besar) | Ya | DEK per file |
| **Manifest** (memuat rentang key, jadi bisa membocorkan data) | Ya | DEK per manifest |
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
                                           ▼  enkripsi blok SST v2: AES-256-GCM(nonce=prefix‖offset, AAD=header‖file_id‖offset‖compression)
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
2. Pada SST v2, AAD mengikat `header‖file_id‖offset‖compression` sehingga blok tidak bisa dipindah/ditukar. Compression disimpan jelas, ditambahkan ke AAD; CRC32C melindungi `ciphertext‖compression`, tag AEAD melindungi payload. Compression yang didukung: `0=none`, `1=lz4`, `2=zstd`.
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
icoriadb keys init                      # buat Master Key + keyring pertama
icoriadb encrypt --data ./data          # enkripsi DB lama (online)
icoriadb keys rotate                    # KEK baru, rewrap DEK (tanpa tulis ulang data)
icoriadb keys rewrap --suite 2          # ganti suite
icoriadb keys export --recipient pq.pub # escrow terbungkus ML-KEM
icoriadb encryption status              # ringkasan
icoriadb check --verify-encryption      # pindai file: tidak ada plaintext, semua tag valid
```

```sql
SELECT * FROM icoria_encryption_status;   -- mode, suite, kek_ver, file terenkripsi/tidak, koneksi non-PQ
```

## 10. Verifikasi bahwa tidak ada plaintext

Pengujian wajib di CI (`tests/encryption/`):

1. **Uji penanda:** tulis nilai unik (mis. `ICORIA-CANARY-7f3a…`) via SQL/KV, paksa flush + compaction + checkpoint + backup, lalu **pindai semua file mentah** (`data/`, `wal/`, `sst/`, `blob/`, `tmp/`, backup, log) dan gagalkan test bila penanda ditemukan.
2. **Uji entropi:** blok terenkripsi harus lolos pemeriksaan entropi tinggi, header terstruktur sesuai spesifikasi.
3. **Uji tamper:** ubah 1 bit di blok/header/AAD/manifest → harus terdeteksi (`IC7001`).
4. **Uji pemindahan blok:** tukar blok antar file/offset → harus ditolak.
5. **Uji nonce:** tidak ada pasangan (DEK, nonce) berulang pada jutaan blok.
6. **Uji kunci salah/tidak ada:** start ditolak, tidak ada data bocor di pesan error.
7. **Uji crash saat rotasi kunci:** tidak ada kondisi di mana data tak terbaca.
8. **KAT/ACVP** untuk ML-KEM dan ML-DSA, interop OpenSSL 3.5+ untuk TLS.

## 11. Dampak performa

Target overhead < 10% throughput pada CPU dengan AES-NI/ARMv8 crypto. Dekripsi per blok 4-16 KB, hasil disimpan di block cache (plaintext di RAM). Jalur tulis mengenkripsi saat flush/compaction dan record WAL (bisa digabung per group commit).

## 12. Kepatuhan

Mendukung kontrol enkripsi di [COMPLIANCE.md](COMPLIANCE.md) (GDPR Art. 32, PCI DSS Req. 3, ISO 27001 8.24). Crypto-shredding: menghapus KEK/DEK membuat data (termasuk backup) tak terbaca.
