# Berkontribusi ke IcoriaDB

Terima kasih sudah tertarik. Repositori: <https://github.com/Olyssara/IcoriaDB>

## Sebelum mulai

1. Baca [README](README.md), [AGENTS.md](AGENTS.md), dan [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).
2. Cek [TODO.md](TODO.md) dan issue terbuka. Untuk fitur besar, **buka issue/RFC dulu** agar desain disepakati sebelum kode ditulis.
3. Patuhi [Code of Conduct](CODE_OF_CONDUCT.md).
4. Kerentanan keamanan: **jangan** buka issue publik, lihat [SECURITY.md](SECURITY.md).

## Setup pengembangan

```bash
git clone https://github.com/Olyssara/IcoriaDB.git && cd IcoriaDB
make hooks        # aktifkan git hooks
make check        # fmt + vet + lint + test -race
```

Prasyarat: Go ≥ 1.24, `make`, `golangci-lint`, `staticcheck`, `gitleaks` (opsional lokal, wajib di CI).

## Alur kontribusi

Ikuti [docs/GIT_WORKFLOW.md](docs/GIT_WORKFLOW.md): branch → commit konvensional ber-`Signed-off-by` → PR → CI hijau → review → squash merge.

## Standar kode

- Aturan di [AGENTS.md](AGENTS.md) berlaku untuk semua kontributor.
- Test untuk setiap perubahan perilaku (termasuk kasus gagal). Fuzz untuk parser/decoder. Crash test bila menyentuh jalur durabilitas.
- Tanpa dependency baru tanpa ADR. Tanpa kripto buatan sendiri.
- Perbarui dokumen terkait, `TODO.md`, `CHANGELOG.md` di PR yang sama.

## Jenis kontribusi yang dibutuhkan

| Area | Contoh |
|---|---|
| Engine | WAL, SSTable, compaction, cache |
| SQL | Parser, planner, tipe data, fungsi |
| Protokol | PG/MySQL, uji kompatibilitas driver |
| Keamanan | Review kripto, fuzzing, threat model |
| Pengujian | Crash test, simulasi, Jepsen-style, benchmark |
| Dokumentasi | Tutorial, terjemahan, koreksi |

Label issue: `good first issue`, `help wanted`, `area/*`, `kind/bug|feature|docs`, `priority/p0-p3`, `needs-rfc`.

## Kontribusi dibantu AI

Diperbolehkan dengan syarat: Anda memahami dan bertanggung jawab atas kodenya, menyebutkannya di PR, dan menjalankan semua tes sendiri. Ikuti bagian 11 [GIT_WORKFLOW](docs/GIT_WORKFLOW.md).

## Developer Certificate of Origin (DCO)

Dengan `Signed-off-by` pada commit, Anda menyatakan berhak menyerahkan kontribusi tersebut sesuai ketentuan DCO 1.1 (<https://developercertificate.org>).

## Review

Maintainer berusaha merespons dalam 3 hari kerja. PR kecil dan fokus direview lebih cepat. Perubahan di area sensitif (crypto, auth, WAL, SSTable, format) membutuhkan dua reviewer.

## Lisensi kontribusi

Kontribusi dilisensikan di bawah lisensi proyek (lihat [LICENSE](LICENSE)).
