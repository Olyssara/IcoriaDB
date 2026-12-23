# RFC 0004: Blob Log (Value Separation) dan Garbage Collection

- **Status:** Diterima untuk implementasi opt-in; menunggu review manusia
- **Penulis:** dibantu AI; menunggu maintainer
- **Tanggal:** 2026-12-22
- **Area:** engine / sstable / manifest / format
- **Issue terkait:** #12

## 1. Ringkasan

Menentukan desain pemisahan nilai besar (value separation) ke file blob log terpisah beserta garbage collection (GC) yang aman terhadap crash dan snapshot, sebelum ada perubahan format on-disk atau kode produksi.

## 2. Kondisi saat ini

- `internal/sstable/format.go` sudah mencadangkan `kindBlobPtr = 3`.
- `internal/manifest/edit.go` sudah mencadangkan tag `NEW_BLOB` (7) dan `DELETED_BLOB` (8), dan `VersionSet.liveFileIDs()` sudah mempertahankan ID di `v.Blobs`.
- Belum ada writer/reader `blob/*.blob`, resolusi pointer saat `Get`/iterasi, maupun penjadwal GC blob.

## 3. Invarian

1. File blob hanya boleh direferensikan oleh SSTable setelah blob di-`fsync` dan didaftarkan lewat edit manifest yang durable.
2. File blob tidak boleh dihapus selama masih dirujuk oleh versi `current` atau versi yang dipin snapshot aktif.
3. Crash di antara penulisan blob dan pemasangan edit manifest meninggalkan file yatim yang dibersihkan sweep saat reopen, tanpa menghilangkan data ter-commit.
4. Bila enkripsi aktif, record blob wajib terenkripsi AES-256-GCM dengan DEK per file (mengikuti [RFC 0003](0003-full-at-rest-encryption.md)).
5. Kegagalan baca/checksum/tag AEAD pada blob dikembalikan sebagai error (`IC1001`/`IC7001`), bukan data parsial.

## 4. Desain yang diusulkan untuk diputuskan

### Format on-disk (`blob/NNNNNN.blob`)

Mengacu [ON_DISK_FORMAT.md](../ON_DISK_FORMAT.md) §7:

- Header umum 64-byte (`file_type=4`, diikuti `wrapped_dek` + padding 4 KB bila terenkripsi).
- Record append-only: `crc32c(4) | key_len(varint) | value_len(varint) | key | value [| aead_tag(16)]`.
- Pointer pada value SSTable (`kindBlobPtr = 3`): `file_id(varint) | offset(varint) | length(varint)`.
- Ambang default usulan: nilai > `4 KB` diarahkan ke blob log; nilai kecil tetap inline di SSTable.

### Jalur tulis dan baca

- Flush/compaction menulis nilai >= ambang ke file blob aktif, menyimpan pointer di SSTable, lalu menyertakan `NEW_BLOB` bersamaan dengan `NEW_FILE` dalam satu edit manifest atomik.
- `Get` dan `MergeIter` melihat `kindBlobPtr`, memvalidasi batas `(offset, length)`, membaca dan memverifikasi CRC/AEAD record blob, lalu mengembalikan value penuh.

### Garbage Collection

- Setiap compaction memperbarui statistik `live_bytes` pada metadata blob (`NEW_BLOB`).
- Ketika `live_bytes / size < 50%` dan tidak ada snapshot yang meminjam versi lama, job GC menulis ulang record hidup ke file blob baru, mengganti pointer SSTable terkait, lalu mencatat `DELETED_BLOB` dalam satu edit manifest atomik.
- File lama baru dihapus setelah refcount versinya mencapai nol (`VersionSet.Release`).

### Keputusan implementasi opt-in

- Ambang default tetap `0` (semua inline); `BlobThresholdBytes > 0` mengaktifkan pemisahan nilai `>=` ambang.
- Setiap flush/compaction output SST memakai paling banyak satu file blob sendiri; `NEW_BLOB`/`DELETED_BLOB` dipasang satu edit manifest bersama `NEW_FILE`/`DELETED_FILE`.
- Compaction menulis ulang nilai hidup ke blob baru dan menghapus blob input lama; `GCBlobs` (engine/kv) dan GC otomatis tanpa snapshot menulis ulang blob dengan `live_bytes/size < 50%` (termasuk versi lama dalam satu SST), dengan retensi file lama sampai seluruh pin versi/snapshot dilepas.
- Enkripsi blob mengikuti suite SST 1 (AES-256-GCM, DEK per file) dan aktif bila `Keyring` tersedia.

## 5. Rencana verifikasi

- Model-based test end-to-end (inline + blob campuran, overwrite, tombstone, compaction, snapshot aktif, reopen).
- Fault injection pada create/write/sync blob, write SST, dan append/sync manifest; tidak ada pointer menggantung pasca recovery.
- Uji korupsi 1-bit pada record blob dan pointer rusak (offset/length melewati ukuran file) → ditolak bersih tanpa panic.
- Fuzz decoder record blob dan pointer.
- Crash test `SIGKILL` dengan ambang blob kecil agar setiap commit ter-ack tetap terbaca.
- Benchmark write amplification dan read latency dibanding mode inline-only.

## 6. Dampak dan pertanyaan terbuka

- Menaikkan jumlah file handle terbuka jika pembacaan blob tidak memakai cache/handle table; perlu batas FD dan keputusan integrasi ke `internal/cache`.
- Perlu keputusan maintainer mengenai: apakah GC blob berjalan serentak dengan compaction reguler atau sebagai job terpisah, serta apakah ambang default `4 KB` dipakai langsung atau tetap opt-in sampai benchmark selesai.
- Perubahan ini menyentuh format on-disk dan manifest sehingga wajib dua reviewer serta test kompatibilitas mundur SST tanpa blob.
