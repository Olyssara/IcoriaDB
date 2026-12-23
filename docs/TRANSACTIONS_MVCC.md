# Transaksi dan MVCC

Dokumen ini menjelaskan fondasi transaksi dan MVCC IcoriaDB. Implementasi
dimulai pada Fase 4; bagian yang belum ada ditandai eksplisit.

## Hybrid Logical Clock (HLC)

`internal/mvcc/hlc.go` menyediakan `Timestamp` 64-bit dan `Clock` HLC untuk
memberi urutan kejadian yang monoton tanpa bergantung pada sinkronisasi jam
sempurna antar-node.

### Tata letak timestamp

| Bit | Isi |
|---|---|
| 63..16 | milidetik Unix (`Physical`, 48 bit) |
| 15..0 | counter logis (`Logical`, 16 bit) |

Nilai `Timestamp` dibandingkan sebagai `uint64` biasa: urutan numerik sama
dengan urutan HLC. `MakeTimestamp` menolak komponen fisik di atas
`MaxPhysicalMillis` dengan `ErrClockOverflow`. `Physical`, `Logical`,
`WallTime`, dan `String` menyediakan akses baca tanpa mengubah nilai.

### Operasi clock

`Clock` memakai `env.Clock` (tidak pernah `time.Now` langsung) sehingga dapat
dijalankan deterministik dengan `env.SimClock`.

- `Now()` untuk event lokal. Bila waktu dinding lebih besar dari komponen fisik
  terakhir, timestamp menjadi `(wall, 0)`. Bila jam diam atau mundur, counter
  logis naik; overflow counter logis menaikkan komponen fisik sebesar 1 ms dan
  mereset counter ke 0.
- `Receive(remote)` untuk event penerimaan. Implementasi mengikuti aturan HLC
  standar: ambil physical maksimum dari jam lokal, state lokal, dan remote;
  bila physical yang menang sama dengan state lokal dan/atau remote, counter
  logis dihitung dari nilai maksimum yang sesuai lalu ditambah satu; bila jam
  lokal menang ketat, counter direset ke 0.
- `NewClock` memakai batas maju jam remote `DefaultMaxOffset` (5 detik).
  `Receive` menolak remote yang komponen fisiknya melebihi jam lokal +
  `maxOffset` dengan `ErrRemoteTooFarAhead` **tanpa mengubah state**. Nilai
  `maxOffset` negatif ditolak `ErrInvalidMaxOffset`; `maxOffset` 0 menonaktifkan
  pemeriksaan tersebut.
- Kegagalan overflow fisik pada `Now`/`Receive` mengembalikan
  `ErrClockOverflow` tanpa mengubah state. Jam sebelum epoch Unix dijepit ke
  fisik 0.

`Clock` aman dipakai goroutine bersamaan; seluruh `Now`/`Receive` diserialisasi
dengan mutex sehingga timestamp yang dihasilkan unik dan naik ketat.

### Batasan saat ini

Timestamp HLC belum diencode ke kunci/versi on-disk, belum dipersistenkan lintas
restart, dan belum dipakai oleh snapshot atau transaksi. Item MVCC berikutnya
membangun versi ber-timestamp, snapshot, dan aturan isolasi di atas primitif
ini. Lihat [ADR-0033](DECISIONS.md).
