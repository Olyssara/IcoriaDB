# Dukungan

IcoriaDB adalah proyek komunitas pre-alpha. **Tidak ada SLA atau dukungan komersial** saat ini.

## Di mana bertanya

| Kebutuhan | Tempat |
|---|---|
| Pertanyaan penggunaan/desain | GitHub Discussions (<https://github.com/Olyssara/IcoriaDB/discussions>) |
| Bug | Issue (template *Laporan bug*) |
| Usulan fitur | Issue (template *Usulan fitur*), fitur besar lewat [RFC](docs/rfcs/README.md) |
| **Kerentanan keamanan** | **Privat**: <https://github.com/Olyssara/IcoriaDB/security/advisories/new> ([SECURITY.md](SECURITY.md)) |
| Perilaku tidak pantas | [CODE_OF_CONDUCT](CODE_OF_CONDUCT.md) |

## Sebelum bertanya

1. Baca [FAQ](docs/FAQ.md), [QUICKSTART](docs/QUICKSTART.md), dan [TROUBLESHOOTING](docs/TROUBLESHOOTING.md).
2. Cari issue yang sudah ada.
3. Siapkan: versi (`icoriadb version --verbose`), OS/arsitektur/RAM/disk, konfigurasi (rahasia dihapus), langkah reproduksi minimal, log atau bundel `icoriadb diag`.

## Yang tidak boleh dibagikan

Password, kunci (`master.key`, kunci privat), data pengguna nyata, token. Gunakan data contoh.

## Prioritas penanganan

Korupsi/kehilangan data dan keamanan > crash > bug fungsional > performa > fitur. Maintainer berusaha merespons dalam beberapa hari kerja, tanpa jaminan.

## Versi yang didukung

Lihat tabel dukungan di [VERSIONING](docs/VERSIONING.md). Pra-1.0: hanya rilis terbaru.
