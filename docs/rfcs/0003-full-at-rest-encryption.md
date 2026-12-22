# RFC 0003: Enkripsi At-Rest Penuh (WAL, Manifest, Blob, Spill, Kebijakan Start)

- **Status:** Draf; bukan izin implementasi
- **Penulis:** dibantu AI; menunggu maintainer
- **Tanggal:** 2026-12-22
- **Area:** crypto / wal / manifest / engine / cli
- **Issue terkait:** #12

## 1. Ringkasan

Menutup celah antara target kebijakan di [ENCRYPTION.md](../ENCRYPTION.md) dan prototipe saat ini. Baru SSTable v2 yang mendukung AES-256-GCM opsional melalui `Options.Keyring`; WAL (`internal/wal`), manifest (`internal/manifest`), calon blob log, file spill, kebijakan start, dan CLI pengelolaan kunci belum terenkripsi atau belum tersedia.

## 2. Kondisi saat ini

- `internal/crypto` sudah menyediakan `Keyring` (HKDF-SHA-384), pembungkusan DEK per file (`WrapDEK`/`UnwrapDEK`), `Encrypt`/`Decrypt` AES-256-GCM, serta `AAD`.
- `internal/sstable` sudah mendukung enkripsi per blok (kompresi dulu, lalu AEAD, nonce `prefix || offset`, CRC atas `ciphertext || compression`).
- `internal/wal/wal.go` dan `internal/manifest/log.go` masih menulis payload plaintext.
- `kv.Options.MasterKey` bersifat opsional; nilai kosong tetap membuka database dalam mode plaintext tanpa penolakan.

## 3. Invarian

1. Tidak ada data pengguna plaintext yang ditulis ke disk pada mode `required` (termasuk WAL, manifest, blob log, dan file spill sementara).
2. Nonce AEAD tidak pernah berulang untuk DEK yang sama (`nonce_prefix` acak 64-bit unik per file/segmen + counter monoton).
3. Tag AEAD wajib diverifikasi sebelum payload dipakai; kegagalan mengembalikan `IC7001`, bukan data parsial.
4. `MasterKey` tidak pernah disimpan di dalam direktori data; material kunci di memori di-zeroize setelah dipakai dan tidak pernah di-log.
5. Mode tanpa enkripsi hanya lewat opsi eksplisit `--insecure-no-encryption` dan wajib ditolak pada profil `high` atau listener non-loopback.

## 4. Desain yang diusulkan untuk diputuskan

### WAL

- Tambahkan header 64-byte seragam (magic `ICDB`, `file_type=1`, `suite_id`, `kek_ver`, `nonce_prefix`, `wrapped_dek_len`) diikuti `wrapped_dek` di awal setiap segmen WAL.
- Enkripsi payload record fisik dengan nonce `nonce_prefix || counter` dan AAD yang mengikat header, nomor segmen, serta offset record.
- Recovery tetap memotong ekor rusak (torn tail) saja; kegagalan tag AEAD pada record yang utuh secara panjang/struktur di tengah file dilaporkan sebagai `IC7001`.

### Manifest

- Gunakan pola header 64-byte + `wrapped_dek` (`file_type=3`) pada `MANIFEST-*` karena edit memuat rentang key (`Smallest`/`Largest`).
- Rotasi checkpoint saat start dan saat melewati 64 MB tetap menulis `SNAPSHOT_CHECKPOINT` terenkripsi sebelum mengganti `CURRENT` secara atomik.
- Versi manifest lama (plaintext) hanya dibaca pada jalur migrasi eksplisit.

### Blob log dan file spill

- Blob log (`file_type=4`) mengikuti header + DEK per file yang sama dengan SSTable (detail format di [RFC 0004](0004-blob-log-value-separation.md)).
- File spill sementara memakai DEK efemeral khusus proses yang hanya hidup di RAM dan musnah saat proses berhenti.

### Kebijakan start dan migrasi

- `required` menjadi default setelah seluruh jalur data di atas lulus uji; sebelum itu jangan mengklaim enkripsi default.
- Migrasi database plaintext lama dilakukan via `icoriadb encrypt` (tulis ulang online lewat flush/compaction dan rotasi WAL/manifest) disertai perintah inspeksi `encryption status` dan `check --verify-encryption`.
- Opsi `--insecure-no-encryption` tetap eksplisit untuk pengembangan/uji dan memicu peringatan keras saat start.

## 5. Rencana verifikasi

- Uji canary plaintext: tulis penanda unik, paksa flush + compaction + checkpoint, lalu pindai seluruh file mentah di data dir dan gagalkan tes bila penanda ditemukan.
- Uji tamper 1-bit pada header, `wrapped_dek`, AAD, payload WAL, dan manifest → harus gagal dengan `IC7001`.
- Uji perpindahan blok/record antar file atau offset → harus ditolak.
- Uji crash/recovery pada WAL dan manifest terenkripsi, serta uji rotasi KEK saat beban.
- Uji start tanpa kunci pada mode `required` → wajib ditolak tanpa membocorkan data.

## 6. Dampak dan pertanyaan terbuka

- Perubahan format WAL dan manifest memerlukan kenaikan `format_ver`, jalur baca mundur/migrasi, dan dua reviewer sesuai aturan keamanan repo.
- Perlu keputusan maintainer mengenai: sumber master key awal untuk rilis 0.1 (`file` saja atau sekaligus `passphrase` Argon2id), dan apakah CI canary scan ditambahkan di workflow `.github/` setelah seluruh jalur data terenkripsi.
