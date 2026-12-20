# Kebijakan Keamanan

## Melaporkan kerentanan

Jangan membuka issue publik. Gunakan **GitHub Private Vulnerability Reporting**: <https://github.com/Olyssara/IcoriaDB/security/advisories/new> (aktifkan di Settings → Code security).

Sertakan: versi, langkah reproduksi, dampak, dan bukti konsep.

## Target respons

| Tahap | Target |
|---|---|
| Konfirmasi diterima | 72 jam |
| Penilaian awal (CVSS) | 7 hari |
| Perbaikan kritis | 30 hari |
| Pengungkapan terkoordinasi | maksimal 90 hari |

## Versi yang didukung

Setelah rilis 1.0: dua minor terakhir menerima patch keamanan.

## Lingkup

Server, CLI, format file on-disk, protokol wire, kriptografi, dan pipeline rilis. Detail sistem keamanan ada di [docs/SECURITY.md](docs/SECURITY.md) dan [docs/PQC.md](docs/PQC.md).

## Rilis

Semua rilis ditandatangani (ML-DSA-65 + Ed25519) dan disertai SBOM serta provenance build.
