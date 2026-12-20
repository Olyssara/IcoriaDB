## Tujuan
<!-- Apa yang diubah dan MENGAPA. Tautkan issue: Closes #123 -->

## Jenis perubahan
- [ ] feat  - [ ] fix  - [ ] perf  - [ ] refactor  - [ ] docs  - [ ] test  - [ ] ci/build  - [ ] sec

## Desain / catatan untuk reviewer
<!-- Keputusan penting, alternatif yang ditolak, bagian yang butuh perhatian -->

## Pengujian
<!-- Perintah dan hasil ringkas: go test -race, fuzz, crash test, benchmark -->

## Dampak
- Performa/memori: 
- Keamanan/kripto: 
- Format on-disk / protokol / kompatibilitas: 
- Konfigurasi/CLI/SQL yang terlihat pengguna: 

## Checklist
- [ ] Commit mengikuti Conventional Commits, `Signed-off-by` ada, commit bertanda tangan
- [ ] `make check` lulus (fmt, vet, lint, test -race)
- [ ] Test baru untuk perilaku baru (termasuk kasus gagal); fuzz untuk parser/decoder baru
- [ ] Crash/fault test dijalankan bila menyentuh WAL/SSTable/manifest
- [ ] Tidak ada regresi benchmark > 5% (atau dijustifikasi)
- [ ] Dokumen terkait, `TODO.md`, dan `CHANGELOG.md` diperbarui
- [ ] Perubahan format: `format_ver` naik + migrasi + test kompat mundur + ADR
- [ ] Tidak ada rahasia/kunci asli/data pengguna di diff
- [ ] Dibantu AI? Ya / Tidak (jika ya, jelaskan bagian yang perlu perhatian)
