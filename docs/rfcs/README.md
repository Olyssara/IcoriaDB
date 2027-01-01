# RFC IcoriaDB

RFC besar dibahas sebelum implementasi. Status `Draf` berarti desain belum
disetujui dan bukan izin untuk mengubah perilaku produksi.

| RFC | Judul | Status |
|---|---|---|
| [0001](0001-background-flush-compaction.md) | Flush dan compaction latar berbatas | Diterima; default aktif |
| [0002](0002-compaction-memory-budget.md) | Anggaran memori compaction | Diterima; implementasi opt-in |
| [0003](0003-full-at-rest-encryption.md) | Enkripsi at-rest penuh | Diterima; diimplementasikan |
| [0004](0004-blob-log-value-separation.md) | Blob log (value separation) dan GC | Diterima; implementasi opt-in |
| [0005](0005-sql-transactions.md) | Transaksi SQL di atas engine durabel | Diterima; tahap 0–6 diimplementasikan |
