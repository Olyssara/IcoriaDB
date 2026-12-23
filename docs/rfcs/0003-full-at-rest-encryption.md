# RFC 0003: Enkripsi At-Rest Penuh (WAL, Manifest, Blob, Spill, Kebijakan Start)

- **Status:** Diterima dan diimplementasikan (wajib default untuk API publik `kv`/engine); menunggu review manusia
- **Penulis:** dibantu AI; menunggu maintainer
- **Tanggal:** 2026-12-22
- **Area:** crypto / wal / manifest / engine / cli
- **Issue terkait:** #12

## 1. Ringkasan

Menutup celah antara target kebijakan di [ENCRYPTION.md](../ENCRYPTION.md) dan prototipe: SSTable v2, WAL, manifest, blob log, dan file spill kini terenkripsi AES-256-GCM dengan DEK per file/segmen (spill memakai DEK efemeral sesi) yang dibungkus Keyring. `kv.Open`/`engine.Open` mewajibkan `Keyring` secara default (`InsecureNoEncryption` eksplisit untuk pengecualian), migrasi plaintext lama tersedia lewat `Engine.EncryptAtRest`/`kv.DB.EncryptAtRest`, dan CLI menyediakan `keys init`, `encrypt`, `encryption status`, serta `check --verify-encryption`.

## 2. Implementasi

- `internal/crypto` menyediakan `Keyring` (HKDF-SHA-384), pembungkusan DEK per file (`WrapDEK`/`UnwrapDEK`), `Encrypt`/`Decrypt` AES-256-GCM, `AAD`, dan header umum 64 byte (`HeaderSize`, `HeaderPad=4096`, `BuildHeader`/`ParseHeader`).
- `internal/sstable` dan `internal/blob` mendukung enkripsi per blok/record; WAL (`internal/wal`) dan manifest (`internal/manifest`) memakai header umum + `wrapped_dek` + padding nol 4 KB, `format_ver=2`, payload record fisik AEAD dengan AAD `header‖file_id‖offset`; reader menerima file plaintext lama pada jalur kompatibilitas/migrasi.
- `internal/spill` menyediakan file spill terenkripsi dengan DEK efemeral sesi di RAM (`kek_ver=0`, `wrapped_dek_len=0`) dan zeroize saat `Close`.
- `internal/config/encryption.go` memusatkan kebijakan start (`StartPolicy`, `LoopbackListen`, `Validate`): mode disabled ditolak `IC7002` pada profil `high` atau listener non-loopback dan memberi peringatan pada loopback.
- `engine.Open`/`kv.Open` mewajibkan `Keyring`; `InsecureNoEncryption` membuka mode plaintext eksplisit dan ditolak bila digabung `MasterKey` (`IC2004`). `AllowPlaintextMigration` mengaktifkan jalur migrasi.
- CLI `cmd/icoriadb` menyediakan `keys init`, `encrypt`, `encryption status`, `check --verify-encryption`, dan validasi `start` (`--insecure-no-encryption`). Master key adalah file 32 byte mode `0400`, bukan symlink, di luar data dir (`--key-file` atau env `ICORIADB_MASTER_KEY_FILE`).
- Belum tersedia: passphrase/Argon2id, HSM/KMS, rotasi KEK (`keys rewrap`), escrow ML-KEM, backup terenkripsi, dan server SQL yang memakai `StartPolicy` saat listen.

## 3. Invarian

1. Tidak ada data pengguna plaintext yang ditulis ke disk pada mode `required` (termasuk WAL, manifest, blob log, dan file spill sementara).
2. Nonce AEAD tidak pernah berulang untuk DEK yang sama (`nonce_prefix` acak 64-bit unik per file/segmen + counter monoton).
3. Tag AEAD wajib diverifikasi sebelum payload dipakai; kegagalan mengembalikan `IC7001`, bukan data parsial.
4. `MasterKey` tidak pernah disimpan di dalam direktori data; material kunci di memori di-zeroize setelah dipakai dan tidak pernah di-log.
5. Mode tanpa enkripsi hanya lewat opsi eksplisit `--insecure-no-encryption` dan wajib ditolak pada profil `high` atau listener non-loopback.

## 4. Desain yang diimplementasikan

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

- `required` adalah default: `kv.Open`/`engine.Open` menolak tanpa `Keyring` (`IC7002`), dan file plaintext ditolak saat dibuka/diverifikasi.
- Migrasi database plaintext lama dilakukan via `icoriadb encrypt` (`Engine.EncryptAtRest`: rotasi manifest terenkripsi saat Open, flush memtable, tulis ulang seluruh SST/blob lewat compaction, hapus segmen WAL lama setelah manifest mencakup seq, lalu `CleanObsolete`) disertai `encryption status` dan `check --verify-encryption` yang read-only.
- Opsi `--insecure-no-encryption` eksplisit untuk pengembangan/uji, memicu peringatan keras di loopback, dan ditolak `IC7002` pada profil `high`/non-loopback.
- Catatan implementasi: `internal/wal` dan `internal/manifest` tetap menerima `Keyring == nil` sebagai plaintext demi test level rendah; kebijakan wajib ditegakkan di `engine`/`kv` dan CLI.

## 5. Verifikasi

- Canary scan: `cmd/icoriadb/main_test.go` (migrasi inline+blob lalu pindai semua file mentah), `internal/wal/encrypt_test.go`, `internal/manifest/encrypt_test.go`, `internal/spill/spill_test.go`, `internal/engine/blob_test.go`; berjalan di CI lewat `go test ./...` tanpa perubahan workflow.
- Tamper 1-bit header/padding/payload WAL, manifest, SST, dan blob → error `IC7001`/`IC1001`, termasuk `check --verify-encryption`; tamper ekor WAL pada mode `RejectTorn` dilaporkan error.
- Roundtrip + rotasi segmen/checkpoint, reopen, kunci salah (`IC7001`), tanpa kunci (`IC7002`), dan plaintext legacy ditolak pada mode required.
- Migrasi idempoten dengan `encryption status` pasca-migrasi dan reopen terenkripsi.
- Belum tercakup: uji nonce jutaan blok, crash saat rotasi KEK, dan rotasi KEK saat beban (menunggu Fase 7).

## 6. Dampak dan pertanyaan terbuka

- Perubahan format WAL dan manifest memerlukan kenaikan `format_ver`, jalur baca mundur/migrasi, dan dua reviewer sesuai aturan keamanan repo.
- Sumber master key awal: file `0400` di luar data dir sudah diimplementasikan; passphrase Argon2id, TPM/PKCS#11/KMS, dan escrow ML-KEM menunggu Fase 7.
- CI canary scan sudah berjalan sebagai test Go di workflow yang ada; penambahan langkah khusus di `.github/` memerlukan persetujuan maintainer.
