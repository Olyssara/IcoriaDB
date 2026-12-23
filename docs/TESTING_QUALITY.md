# Pengujian dan Kualitas

Database dinilai dari data yang tidak hilang. Pengujian adalah fitur utama, bukan tambahan.

## Piramida pengujian

| Lapisan | Alat | Cakupan |
|---|---|---|
| Unit | `go test -race` | Semua paket |
| Properti | `testing/quick`, rapid | Encoding key, MVCC, skiplist |
| Fuzz | Go native fuzz | Parser SQL, decoder protokol, blok SSTable, WAL, format kripto |
| Model-based | Bandingkan engine dengan map referensi | Operasi acak get/put/scan/snapshot |
| Crash | Loop `kill -9` + verifikasi | WAL, flush, compaction, manifest |
| Fault injection | `internal/vfs` | fsync gagal, torn write, bit-flip, disk penuh, rename gagal |
| Simulasi deterministik | Waktu dan jaringan tersimulasi | Raft, replikasi, transaksi terdistribusi |
| Isolasi | Checker bergaya Elle/Jepsen | Anomali SI/SSI |
| Kompatibilitas | sqllogictest, driver real, ORM | PG dan MySQL |
| Beban | sysbench, pgbench, YCSB, TPC-C/H (subset) | Performa dan stabilitas |
| Soak | 72 jam beban campuran | Kebocoran memori/goroutine, stall |
| Kripto | KAT/ACVP, interop OpenSSL, tamper | Lihat PQC.md |
| Enkripsi at-rest | Uji penanda (canary) memindai semua file mentah, entropi, tamper, nonce | Lihat ENCRYPTION.md bagian 10 |
| Keamanan | `govulncheck`, SAST, fuzz protokol, pen-test | Rilis |

## Sqllogictest dasar

`internal/sql/sqllogictest_test.go` menjalankan fixture `.slt` di
`internal/sql/testdata/sqllogictest/{postgres,mysql}` terhadap
`Session.ExecuteSQL` + KV memori, dengan dukungan `statement ok`/`error`,
`query` (tipe `I`/`R`/`T`, `nosort`/`rowsort`/`valuesort`), `query error`,
pelaporan baris mismatch, dan normalisasi `NULL`/bool/numerik. Cakupan direktif
dan batasannya ada di [SQLLOGICTEST.md](SQLLOGICTEST.md).

## Gerbang CI (wajib lulus)

1. `go vet`, `staticcheck`, `golangci-lint`
2. Unit + `-race` (Linux amd64/arm64)
3. Fuzz singkat (30 dtk per target)
4. `make crash-test` menjalankan subprocess `SIGKILL` setelah commit ter-ack; memverifikasi WAL replay, flush/manifest, dan compaction. Jumlah pengulangan dapat dinaikkan dengan `CRASH_ITERATIONS=N`.
5. Regresi benchmark < 5%
6. Cakupan kode minimal: 80% paket inti, 90% `wal/sstable/mvcc/crypto`
7. Build reproducible + SBOM

## Nightly

Fuzz panjang, `make crash-test CRASH_ITERATIONS=10000`, simulasi deterministik dengan seed acak (seed gagal disimpan sebagai regresi), soak test.

## Kriteria rilis

- Nol bug korupsi/kehilangan data yang diketahui.
- Seluruh crash dan chaos suite lulus pada 3 kali berturut-turut.
- Matriks kompatibilitas driver hijau.
- Audit keamanan eksternal untuk kripto, auth, dan parser protokol (sebelum 1.0).

## Penanganan bug

Setiap bug korupsi/durabilitas wajib disertai test regresi deterministik sebelum diperbaiki, dan dianalisis akar masalahnya di `docs/postmortems/`.
