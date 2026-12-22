package manifest

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"

	"github.com/Olyssara/IcoriaDB/internal/crc32c"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

// FileTypeManifest tipe file di header umum (ON_DISK_FORMAT §3).
const FileTypeManifest = 3

// FormatVersion versi format manifest yang ditulis.
const FormatVersion = 1

// magicHeader 4 byte pertama header file: "ICDB".
var magicHeader = []byte{'I', 'C', 'D', 'B'}

const (
	headerSize     = 64
	manifestPrefix = "MANIFEST-"
	// DefaultCheckpointSize batas ukuran manifest sebelum rotasi
	// checkpoint (ON_DISK_FORMAT §6: 64 MB).
	DefaultCheckpointSize int64 = 64 << 20
)

// Options pembukaan log manifest.
type Options struct {
	// DBUUID identitas database untuk dicocokkan dengan header file;
	// nol = pemeriksaan dilewati (mode pengembangan).
	DBUUID [16]byte
	// HLC created_hlc untuk header file baru.
	HLC uint64
	// Rnd untuk nonce_prefix header (deterministik pada simulasi).
	Rnd env.Rand
	// Comparator nama comparator yang dicantumkan pada checkpoint
	// database baru (default "icoria").
	Comparator string
	// SyncAlways true = fsync setiap Append (default, aman crash);
	// false hanya untuk pengujian performa.
	// ponytail: invert ke NoSync bila kelak butuh grup commit manifest.
	SyncAlways bool
	// CheckpointSize batas ukuran sebelum rotasi checkpoint
	// (default DefaultCheckpointSize).
	CheckpointSize int64
}

// Log manifest writer: satu pemilik (dipanggil dari jalur yang
// diserialisasi VersionSet — rank 2 docs/CONCURRENCY_MODEL.md).
// Log memegang versi mutakhir; setiap Append memvalidasi edit lewat
// Version.Apply (copy-on-write) sebelum menulis.
type Log struct {
	fs   vfs.FS
	opts Options

	f    vfs.File // manifest aktif
	rw   *wal.RecordWriter
	name string // "MANIFEST-000007"
	cur  *Version

	mu     sync.Mutex
	closed bool
}

// Open memulihkan version set dari CURRENT lalu menggulung manifest baru
// berisi checkpoint penuh (ON_DISK_FORMAT §6: manifest baru dibuat saat
// start). Manifest lama dihapus setelah CURRENT aman. Database baru
// (tanpa CURRENT) menghasilkan versi kosong.
func Open(fs vfs.FS, opts Options) (*Log, *Version, error) {
	if opts.Comparator == "" {
		opts.Comparator = "icoria"
	}
	if opts.CheckpointSize <= 0 {
		opts.CheckpointSize = DefaultCheckpointSize
	}

	version, err := recoverVersion(fs, opts)
	if err != nil {
		return nil, nil, err
	}
	// default versi kosong: comparator engine + penomoran file mulai 1.
	// Open pemilik versi di sini; selanjutnya versi tak boleh diubah di luar.
	if version.Comparator == "" {
		version.Comparator = opts.Comparator
	}
	if version.NextFileNum == 0 {
		version.NextFileNum = 1
	}
	l := &Log{fs: fs, opts: opts, cur: version}
	if err := l.rotateLocked(); err != nil {
		return nil, nil, err
	}
	return l, version, nil
}

// recoverVersion membangun versi dengan me-replay manifest yang ditunjuk
// CURRENT. Torn tail = crash biasa (edit terakhir hilang, file yatim akan
// dibersihkan GC); korupsi tengah = IC1003 fatal.
func recoverVersion(fs vfs.FS, opts Options) (*Version, error) {
	name, err := readCurrent(fs)
	if errors.Is(err, vfs.ErrNotExist) {
		return NewVersion(), nil // database baru
	}
	if err != nil {
		return nil, err
	}
	f, err := fs.Open(name)
	if err != nil {
		return nil, errs.Wrap(err, "IC1003", "buka "+name)
	}
	defer func() { _ = f.Close() }()

	hdr, err := decodeHeader(f, name)
	if err != nil {
		return nil, err
	}
	if opts.DBUUID != ([16]byte{}) && hdr.DBUUID != opts.DBUUID {
		return nil, errs.New("IC1003", "db_uuid manifest tidak cocok dengan IDENTITY", nil)
	}

	rr := wal.NewRecordReaderAt(f, name, headerSize)
	version := NewVersion()
	for {
		payload, err := rr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, errs.Wrap(err, "IC1003", "replay "+name)
		}
		e, err := decodeEdit(payload)
		if err != nil {
			return nil, errs.Wrap(err, "IC1003", "edit "+name)
		}
		version, err = version.Apply(e)
		if err != nil {
			return nil, errs.Wrap(err, "IC1003", "terapkan edit "+name)
		}
	}
	_ = hdr // uuid sudah dicek di atas
	return version, nil
}

// ErrAppendAmbiguous menandai Append gagal setelah record edit mungkin
// sudah tertulis penuh/di-sync (mis. fsync manifest gagal atau rotasi
// checkpoint gagal). Pemanggil tidak boleh menghapus file output yang
// mungkin sudah dirujuk edit itu; buka ulang memulihkan versi final dan
// sweep yatim menangani edit yang ternyata tidak tersimpan.
var ErrAppendAmbiguous = errors.New("manifest: edit mungkin sudah tertulis")

type ambiguousAppendError struct{ err error }

func (e ambiguousAppendError) Error() string { return e.err.Error() }
func (e ambiguousAppendError) Unwrap() error { return e.err }
func (e ambiguousAppendError) Is(target error) bool {
	return target == ErrAppendAmbiguous || errors.Is(e.err, target)
}

// Append memvalidasi edit lalu menuliskannya; versi internal maju hanya
// bila penulisan berhasil. Edit kosong = no-op.
func (l *Log) Append(e *Edit) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return errs.New("IC4002", "manifest sudah ditutup", nil)
	}
	if isEmpty(e) {
		return nil
	}
	nv, err := l.cur.Apply(e)
	if err != nil {
		return err
	}
	if err := l.rw.Append(encodeEdit(e)); err != nil {
		return err
	}
	if l.opts.SyncAlways {
		if err := l.f.Sync(); err != nil {
			return ambiguousAppendError{err: errs.Wrap(err, "IC1003", "fsync manifest")}
		}
	}
	if l.rw.Offset() >= l.opts.CheckpointSize {
		if err := l.rotateTo(nv); err != nil {
			return ambiguousAppendError{err: err}
		}
		return nil
	}
	l.cur = nv
	return nil
}

// Version versi mutakhir (immutable — jangan dimodifikasi).
func (l *Log) Version() *Version {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cur
}

// Name nama file manifest aktif.
func (l *Log) Name() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.name
}

// Close men-sync lalu menutup manifest aktif.
func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if l.f != nil {
		_ = l.f.Sync()
		_ = l.f.Close()
		l.f = nil
	}
	return nil
}

// rotateLocked membuat manifest baru berisi checkpoint versi saat ini,
// menukar CURRENT secara atomik, lalu menghapus manifest lama.
func (l *Log) rotateLocked() error {
	return l.rotateTo(l.cur)
}

func (l *Log) rotateTo(v *Version) error {
	num, err := nextManifestNum(l.fs)
	if err != nil {
		return err
	}
	name := manifestName(num)
	f, err := l.fs.Create(name)
	if err != nil {
		return errs.Wrap(err, "IC1003", "buat "+name)
	}
	hdr := l.buildHeader(num)
	if _, err := f.WriteAt(hdr[:], 0); err != nil {
		_ = f.Close()
		return errs.Wrap(err, "IC1003", "header "+name)
	}
	rw := wal.NewRecordWriterAt(f, headerSize)
	if err := rw.Append(encodeEdit(v.CheckpointEdit())); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return errs.Wrap(err, "IC1003", "fsync "+name)
	}

	oldFile := l.f
	if err := writeCurrent(l.fs, name); err != nil {
		_ = f.Close()
		return err
	}

	l.f, l.rw, l.name, l.cur = f, rw, name, v
	if oldFile != nil {
		_ = oldFile.Close()
	}
	return l.removeStale(name)
}

// writeCurrent menulis CURRENT lewat CURRENT.tmp + rename + fsync dir:
// pembaca melihat nama lama ATAU baru, tidak pernah setengah tertulis.
func writeCurrent(fs vfs.FS, name string) error {
	f, err := fs.Create("CURRENT.tmp")
	if err != nil {
		return errs.Wrap(err, "IC1003", "buat CURRENT.tmp")
	}
	if _, err := f.WriteAt([]byte(name), 0); err != nil {
		_ = f.Close()
		return errs.Wrap(err, "IC1003", "tulis CURRENT.tmp")
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return errs.Wrap(err, "IC1003", "fsync CURRENT.tmp")
	}
	if err := f.Close(); err != nil {
		return errs.Wrap(err, "IC1003", "tutup CURRENT.tmp")
	}
	if err := fs.Rename("CURRENT.tmp", "CURRENT"); err != nil {
		return errs.Wrap(err, "IC1003", "rename CURRENT")
	}
	if err := fs.SyncDir(""); err != nil {
		return errs.Wrap(err, "IC1003", "fsync dir CURRENT")
	}
	return nil
}

// removeStale menghapus manifest selain yang aktif — manifest lama tidak
// lagi dirujuk CURRENT setelah penukaran atomik.
func (l *Log) removeStale(active string) error {
	names, err := l.fs.List("")
	if err != nil {
		return errs.Wrap(err, "IC1003", "list manifest")
	}
	for _, n := range names {
		if n == active || !strings.HasPrefix(n, manifestPrefix) {
			continue
		}
		if err := l.fs.Remove(n); err != nil && !errors.Is(err, vfs.ErrNotExist) {
			return errs.Wrap(err, "IC1003", "hapus manifest lama "+n)
		}
	}
	return nil
}

// readCurrent membaca nama manifest aktif; vfs.ErrNotExist = database baru.
func readCurrent(fs vfs.FS) (string, error) {
	f, err := fs.Open("CURRENT")
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return "", errs.Wrap(err, "IC1003", "stat CURRENT")
	}
	buf := make([]byte, st.Size)
	if _, err := f.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		return "", errs.Wrap(err, "IC1003", "baca CURRENT")
	}
	name := strings.TrimSpace(string(buf))
	if name == "" {
		return "", errs.New("IC1003", "CURRENT kosong", nil)
	}
	if !strings.HasPrefix(name, manifestPrefix) {
		return "", errs.New("IC1003", "CURRENT tidak menunjuk manifest", nil)
	}
	return name, nil
}

// nextManifestNum nomor manifest berikutnya = terbesar yang ada + 1.
func nextManifestNum(fs vfs.FS) (uint64, error) {
	names, err := fs.List("")
	if errors.Is(err, vfs.ErrNotExist) {
		return 1, nil
	}
	if err != nil {
		return 0, errs.Wrap(err, "IC1003", "list manifest")
	}
	var max uint64
	for _, n := range names {
		if !strings.HasPrefix(n, manifestPrefix) {
			continue
		}
		v, err := strconv.ParseUint(n[len(manifestPrefix):], 10, 64)
		if err != nil {
			continue // bukan manifest kita (CURRENT.tmp dsb.)
		}
		if v > max {
			max = v
		}
	}
	return max + 1, nil
}

func manifestName(n uint64) string {
	return fmt.Sprintf("%s%06d", manifestPrefix, n)
}

func isEmpty(e *Edit) bool {
	return e != nil && !e.Snapshot && e.Comparator == "" && e.LogNumber == 0 &&
		e.NextFileNum == 0 && e.LastSeq == 0 && len(e.NewFiles) == 0 &&
		len(e.DeletedFiles) == 0 && len(e.NewBlobs) == 0 &&
		len(e.DeletedBlobs) == 0 && len(e.CompactPtrs) == 0 &&
		!e.HasGCWatermark && !e.HasFormatUpgrade
}

// buildHeader menyusun 64 byte header umum (ON_DISK_FORMAT §3), mode
// tanpa enkripsi (suite_id=0).
// ponytail: duplikat buildHeader sstable — format terkunci §3; satukan
// saat enkripsi header dibangun (internal/crypto).
func (l *Log) buildHeader(num uint64) [headerSize]byte {
	var h [headerSize]byte
	copy(h[0:4], magicHeader)
	h[4] = FileTypeManifest
	h[5] = 0 // flags
	binary.LittleEndian.PutUint16(h[6:8], FormatVersion)
	// suite_id=0, kek_ver=0 (byte 8..15)
	binary.LittleEndian.PutUint64(h[16:24], num)
	binary.LittleEndian.PutUint64(h[24:32], l.opts.HLC)
	// nonce_prefix (8): deterministik dari nomor bila rnd nil
	if l.opts.Rnd != nil {
		binary.LittleEndian.PutUint64(h[32:40], l.opts.Rnd.Uint64())
	} else {
		binary.LittleEndian.PutUint64(h[32:40], num*0x9E3779B97F4A7C15)
	}
	// wrapped_dek_len=0 (byte 40..44)
	copy(h[44:60], l.opts.DBUUID[:])
	binary.LittleEndian.PutUint32(h[60:64], crc32c.Checksum(h[:60]))
	return h
}

// manifestHeader hasil dekode header manifest.
type manifestHeader struct {
	FileID     uint64
	CreatedHLC uint64
	DBUUID     [16]byte
}

// decodeHeader memvalidasi header file manifest (magic, tipe, versi,
// CRC). Posisi baca file tidak berubah (ReadAt).
func decodeHeader(f vfs.File, name string) (manifestHeader, error) {
	var raw [headerSize]byte
	if _, err := f.ReadAt(raw[:], 0); err != nil && !errors.Is(err, io.EOF) {
		return manifestHeader{}, errs.Wrap(err, "IC1003", "baca header "+name)
	}
	if string(raw[0:4]) != string(magicHeader) {
		return manifestHeader{}, errs.New("IC1003", "magic manifest salah", nil)
	}
	if raw[4] != FileTypeManifest {
		return manifestHeader{}, errs.New("IC1003", "file_type bukan manifest", nil)
	}
	if raw[5]&0x01 != 0 {
		return manifestHeader{}, errs.New("IC1003", "manifest terenkripsi belum didukung", nil)
	}
	if ver := binary.LittleEndian.Uint16(raw[6:8]); ver > FormatVersion {
		return manifestHeader{}, errs.New("IC1003", "format manifest lebih baru dari binary", nil)
	}
	if suite := binary.LittleEndian.Uint16(raw[8:10]); suite != 0 {
		return manifestHeader{}, errs.New("IC1003", "suite enkripsi tidak dikenal", nil)
	}
	if want := crc32c.Checksum(raw[:60]); binary.LittleEndian.Uint32(raw[60:64]) != want {
		return manifestHeader{}, errs.New("IC1003", "header_crc manifest salah", nil)
	}
	var h manifestHeader
	h.FileID = binary.LittleEndian.Uint64(raw[16:24])
	h.CreatedHLC = binary.LittleEndian.Uint64(raw[24:32])
	copy(h.DBUUID[:], raw[44:60])
	return h, nil
}
