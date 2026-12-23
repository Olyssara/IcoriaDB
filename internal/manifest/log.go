package manifest

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"

	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

// FileTypeManifest tipe file di header umum (ON_DISK_FORMAT §3).
const FileTypeManifest = crypto.FileTypeMan

// FormatVersion versi format manifest yang ditulis.
const FormatVersion = 2

const (
	headerSize     = crypto.HeaderSize
	headerPad      = crypto.HeaderPad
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
	// Rnd untuk nonce/dek header (deterministik pada simulasi).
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
	// Keyring tidak nil = manifest ditulis terenkripsi (DEK per manifest).
	// nil = plaintext kompatibel lama (paket rendah/uji; engine menegakkan
	// kebijakan wajib-enkripsi).
	Keyring *crypto.Keyring
	// AllowPlaintext mengizinkan membaca manifest plaintext lama walaupun
	// Keyring tersedia (jalur migrasi eksplisit). Engine mode required
	// tidak mengaktifkan ini.
	AllowPlaintext bool
	// Strict memakai toleransi ekor rusak dimatikan (dipakai verifikasi
	// read-only: ekor yang rusak/tag gagal dilaporkan sebagai error).
	Strict bool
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
	if opts.Keyring != nil && opts.Rnd == nil {
		rnd, err := env.NewCryptoRand()
		if err != nil {
			return nil, nil, errs.Wrap(err, "IC7002", "buat sumber acak manifest")
		}
		opts.Rnd = rnd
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

	hdr, err := decodeHeader(f, name, opts)
	if err != nil {
		return nil, err
	}
	defer hdr.DEK.Zero()
	if opts.DBUUID != ([16]byte{}) && hdr.DBUUID != opts.DBUUID {
		return nil, errs.New("IC1003", "db_uuid manifest tidak cocok dengan IDENTITY", nil)
	}

	rr := wal.NewRecordReaderAt(f, name, hdr.DataStart)
	if hdr.Encrypted {
		rr.EnableEncryption(wal.Crypt{
			Header: hdr.Raw,
			FileID: hdr.FileID,
			Prefix: hdr.Prefix,
			DEK:    hdr.DEK,
		})
		defer rr.ClearEncryption()
	}
	version := NewVersion()
	for {
		payload, err := rr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if errs.Is(err, "IC7001") || errs.Is(err, "IC7002") {
				return nil, err
			}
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
	if rr.Torn && opts.Strict {
		if hdr.Encrypted {
			return nil, errs.New("IC7001", "ekor manifest rusak/tag AEAD tidak valid: "+name, nil)
		}
		return nil, errs.New("IC1003", "ekor manifest rusak: "+name, nil)
	}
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
	if l.rw != nil {
		l.rw.ClearEncryption()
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
	cleanup := func() {
		_ = f.Close()
		_ = l.fs.Remove(name)
	}

	hdr, wrapped, crypt, herr := l.buildHeader(num)
	if herr != nil {
		_ = f.Close()
		_ = l.fs.Remove(name)
		return herr
	}
	if crypt != nil {
		defer crypt.DEK.Zero()
	}
	dataStart := int64(headerSize)
	prefix := hdr[:]
	if wrapped != nil {
		prefix = make([]byte, headerPad)
		copy(prefix, hdr[:])
		copy(prefix[headerSize:], wrapped)
		dataStart = headerPad
	}
	if _, err := f.WriteAt(prefix, 0); err != nil {
		cleanup()
		return errs.Wrap(err, "IC1003", "header "+name)
	}
	rw := wal.NewRecordWriterAt(f, dataStart)
	if crypt != nil {
		rw.EnableEncryption(*crypt)
	}
	if err := rw.Append(encodeEdit(v.CheckpointEdit())); err != nil {
		rw.ClearEncryption()
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		rw.ClearEncryption()
		cleanup()
		return errs.Wrap(err, "IC1003", "fsync "+name)
	}

	oldFile := l.f
	oldRW := l.rw
	if err := writeCurrent(l.fs, name); err != nil {
		rw.ClearEncryption()
		cleanup()
		return err
	}

	l.f, l.rw, l.name, l.cur = f, rw, name, v
	if oldFile != nil {
		_ = oldFile.Close()
	}
	if oldRW != nil {
		oldRW.ClearEncryption()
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

// buildHeader menyusun header umum 64 byte (ON_DISK_FORMAT §3) dan,
// bila Keyring aktif, DEK + wrapped_dek manifest baru.
func (l *Log) buildHeader(num uint64) ([headerSize]byte, []byte, *wal.Crypt, error) {
	fh := crypto.FileHeader{
		FileType:  FileTypeManifest,
		FormatVer: FormatVersion,
		FileID:    num,
		HLC:       l.opts.HLC,
		DBUUID:    l.opts.DBUUID,
	}
	if l.opts.Keyring == nil {
		return crypto.BuildHeader(fh), nil, nil, nil
	}
	pfx, err := crypto.NewNoncePrefix(l.opts.Rnd)
	if err != nil {
		return [headerSize]byte{}, nil, nil, err
	}
	dek, err := crypto.NewDEK(l.opts.Rnd)
	if err != nil {
		return [headerSize]byte{}, nil, nil, err
	}
	wrapped, err := l.opts.Keyring.WrapDEK(&dek, num)
	if err != nil {
		dek.Zero()
		return [headerSize]byte{}, nil, nil, err
	}
	fh.Flags = crypto.FlagEncrypted
	fh.SuiteID = crypto.SuiteAESGCM
	fh.KekVer = l.opts.Keyring.KekVer()
	fh.NoncePrefix = pfx
	fh.WrappedDEKLen = uint32(len(wrapped))
	hdr := crypto.BuildHeader(fh)
	crypt := &wal.Crypt{Header: hdr, FileID: num, Prefix: pfx, DEK: dek}
	return hdr, wrapped, crypt, nil
}

// manifestHeader hasil dekode header manifest.
type manifestHeader struct {
	FileID     uint64
	CreatedHLC uint64
	DBUUID     [16]byte
	Encrypted  bool
	Prefix     uint64
	DEK        crypto.DEK
	Raw        [headerSize]byte
	DataStart  int64
}

// decodeHeader memvalidasi header file manifest (magic, tipe, versi,
// CRC) dan membuka DEK bila terenkripsi.
func decodeHeader(f vfs.File, name string, opts Options) (manifestHeader, error) {
	var h manifestHeader
	var raw [headerSize]byte
	n, err := f.ReadAt(raw[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return h, errs.Wrap(err, "IC1003", "baca header "+name)
	}
	if n < headerSize {
		return h, errs.New("IC1003", "header manifest terpendek 64 byte", nil)
	}
	fh, err := crypto.ParseHeader(raw[:], "IC1003")
	if err != nil {
		return h, err
	}
	if fh.FileType != FileTypeManifest {
		return h, errs.New("IC1003", "file_type bukan manifest", nil)
	}
	if fh.FormatVer == 0 || fh.FormatVer > FormatVersion {
		return h, errs.New("IC1003", "format manifest tidak didukung", nil)
	}
	h.FileID = fh.FileID
	h.CreatedHLC = fh.HLC
	h.DBUUID = fh.DBUUID
	h.Raw = raw
	h.DataStart = headerSize
	if fh.Encrypted() {
		if fh.Flags&^byte(crypto.FlagEncrypted) != 0 {
			return h, errs.New("IC1003", "flags header manifest tidak dikenal", nil)
		}
		if fh.SuiteID != crypto.SuiteAESGCM {
			return h, errs.New("IC7001", "suite enkripsi manifest tidak dikenal", nil)
		}
		if fh.WrappedDEKLen != crypto.WrappedDEKLen {
			return h, errs.New("IC7001", "wrapped_dek manifest harus 60 byte", nil)
		}
		if fh.NoncePrefix == 0 {
			return h, errs.New("IC7001", "nonce_prefix manifest nol tidak sah", nil)
		}
		if fh.FileID == 0 {
			return h, errs.New("IC1003", "file_id manifest 0", nil)
		}
		st, serr := f.Stat()
		if serr != nil {
			return h, errs.Wrap(serr, "IC1003", "stat "+name)
		}
		if st.Size < headerPad {
			return h, errs.New("IC1003", "manifest terenkripsi terlalu pendek", nil)
		}
		pad := make([]byte, headerPad-headerSize-crypto.WrappedDEKLen)
		if _, perr := f.ReadAt(pad, headerSize+crypto.WrappedDEKLen); perr != nil {
			return h, errs.Wrap(perr, "IC1003", "baca padding header "+name)
		}
		for _, b := range pad {
			if b != 0 {
				return h, errs.New("IC7001", "padding header manifest tidak nol", nil)
			}
		}
		if opts.Keyring == nil {
			return h, errs.New("IC7002", "manifest terenkripsi tanpa keyring", nil)
		}
		wrapped := make([]byte, crypto.WrappedDEKLen)
		if _, werr := f.ReadAt(wrapped, headerSize); werr != nil {
			return h, errs.Wrap(werr, "IC1003", "baca wrapped_dek "+name)
		}
		dek, uerr := opts.Keyring.UnwrapDEK(wrapped, fh.FileID, fh.KekVer)
		if uerr != nil {
			return h, uerr
		}
		h.Encrypted = true
		h.Prefix = fh.NoncePrefix
		h.DEK = dek
		h.DataStart = headerPad
		return h, nil
	}
	if fh.Flags != 0 || fh.SuiteID != 0 || fh.KekVer != 0 || fh.WrappedDEKLen != 0 {
		return h, errs.New("IC1003", "metadata enkripsi manifest ada tanpa flag", nil)
	}
	if opts.Keyring != nil && !opts.AllowPlaintext {
		return h, errs.New("IC7002", "manifest plaintext ditolak pada mode wajib-enkripsi", nil)
	}
	return h, nil
}
