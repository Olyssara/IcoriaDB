# Tata Kelola Proyek

## Peran

| Peran | Tanggung jawab |
|---|---|
| **Pemilik/Lead maintainer** | Arah teknis, keputusan akhir bila konsensus gagal, rilis, kebijakan keamanan. Saat ini: @Olyssara |
| **Maintainer** | Review dan merge PR, triase issue, menjaga kualitas area tertentu |
| **Kontributor** | Mengirim PR, issue, dokumentasi, review |
| **Tim keamanan** | Menangani laporan kerentanan secara privat |

## Menjadi maintainer

Kontribusi berkualitas dan konsisten (≥ 10 PR bermakna atau setara), pemahaman area terkait, dan kepatuhan pada proses. Diusulkan oleh maintainer, disetujui lead. Maintainer yang tidak aktif ≥ 6 bulan dapat dipindahkan ke status emeritus.

## Pengambilan keputusan

1. **Konsensus lazy:** diskusi di issue/PR, jika tidak ada keberatan beralasan, lanjut.
2. **Keputusan arsitektur** dicatat sebagai ADR di [docs/DECISIONS.md](docs/DECISIONS.md): Usulan → diskusi minimal 7 hari → diterima/ditolak.
3. **RFC** untuk perubahan besar (format on-disk, protokol, SQL dialect, kripto, API publik): dokumen di `docs/rfcs/NNNN-judul.md`, menyertakan motivasi, desain, alternatif, dampak kompatibilitas/keamanan, rencana uji.
4. Perselisihan: lead memutuskan dengan menulis alasan secara terbuka.

## Prioritas yang mengikat

Korektness data > keamanan > memori kecil > kecepatan > fitur. Fitur tidak boleh masuk bila melanggar urutan ini.

## Rilis

Dikelola lead/maintainer rilis mengikuti [VERSIONING](docs/VERSIONING.md) dan [GIT_WORKFLOW](docs/GIT_WORKFLOW.md). Rilis ditandatangani dengan kunci milik proyek yang disimpan aman (HSM/hardware key), prosedur rotasi didokumentasikan.

## Keamanan

Dikelola privat sesuai [SECURITY.md](SECURITY.md). Pengungkapan terkoordinasi, kredit kepada pelapor.

## Transparansi

Roadmap dan TODO publik. Keputusan penting dicatat di repo. Perubahan tata kelola lewat PR terhadap dokumen ini.

## Keberlanjutan

Dokumentasi semua area kritis, minimal dua orang paham tiap komponen inti (target "bus factor ≥ 2"), kunci rilis dan akses repo dibagi dengan prosedur pemulihan.

## Merek dan lisensi

Nama "IcoriaDB" dan logo digunakan sesuai kebijakan yang akan diumumkan bersama keputusan lisensi (ADR-0010).
