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

### Versi dan snapshot

`internal/mvcc/store.go` menyediakan `Store` versi in-memory yang thread-safe
di atas `Timestamp` HLC. Satu `Commit(ts, mutations)` menerapkan seluruh
mutasi secara atomik pada satu timestamp global yang wajib naik ketat
(`ErrTimestampOrder`). Mutasi berisi `Put(key, value)` atau `Delete(key)`
(tombstone); kunci kosong ditolak (`ErrEmptyKey`) sebelum state berubah, dan
bila kunci yang sama muncul beberapa kali dalam satu batch hanya mutasi terakhir
yang disimpan. Batch kosong adalah no-op. Semua input dan output disalin
defensif sehingga mutasi buffer pemanggil tidak memengaruhi versi tersimpan.

Setiap kunci menyimpan riwayat `Version{Timestamp, Value, Deleted}` urut
timestamp naik. `History(key)` mengembalikan seluruh riwayat (termasuk
tombstone), sedangkan `LatestTimestamp(key)` mengembalikan timestamp versi
terbaru suatu kunci.

`Snapshot()` memotong tampilan konsisten pada commit terakhir dan
`SnapshotAt(ts)` memotong pada timestamp historis `ts` (inklusif); timestamp di
masa depan ditolak `ErrSnapshotFuture`. Snapshot tidak berubah oleh commit
setelahnya karena riwayat versi tidak dimusnahkan. `Snapshot.Get` mengambil
versi terbaru dengan timestamp `<= ts` dan mengembalikan `ErrNotFound` bila
kunci belum ada atau versi terlihat terbaru adalah tombstone. `Snapshot.Scan`
mengembalikan pasangan kunci/nilai yang terlihat pada snapshot dalam rentang
setengah-terbuka `[lower, upper)` terurut kunci menaik.

### Batasan saat ini

Timestamp HLC belum diencode ke kunci/versi on-disk dan belum dipersistenkan
lintas restart; `Store` MVCC saat ini in-memory, belum terhubung ke engine
LSM/SQL, dan belum memiliki garbage collection versi lama. Snapshot belum
memiliki pin/watermark untuk GC, dan deteksi konflik tulis serta aturan isolasi
transaksi dibangun pada item berikutnya. Lihat [ADR-0033](DECISIONS.md) dan
[ADR-0034](DECISIONS.md).
