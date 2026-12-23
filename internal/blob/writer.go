package blob

import (
	"encoding/binary"
	"math"

	"github.com/Olyssara/IcoriaDB/internal/crc32c"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// Options pembangunan file blob.
type Options struct {
	FileID  uint64
	DBUUID  [16]byte
	HLC     uint64
	Rnd     env.Rand
	Keyring *crypto.Keyring
}

// Writer menulis satu file blob append-only. Satu pemilik; sekuens
// Append()* → Finish/Abort. File belum durable sampai Finish sukses.
type Writer struct {
	f        vfs.File
	fs       vfs.FS
	name     string
	opts     Options
	off      uint64
	enc      bool
	dek      crypto.DEK
	pfx      uint64
	wrapped  []byte
	hdr      [HeaderSize]byte
	records  int
	finished bool
	failed   bool
}

// OpenWriter membuat file blob baru dan menulis header umum.
func OpenWriter(fs vfs.FS, name string, opts Options) (*Writer, error) {
	if opts.FileID == 0 {
		return nil, errs.New("IC1001", "file_id blob 0 tidak sah", nil)
	}
	if opts.Keyring != nil && opts.Rnd == nil {
		var err error
		opts.Rnd, err = env.NewCryptoRand()
		if err != nil {
			return nil, errs.Wrap(err, "IC7002", "buat sumber acak blob")
		}
	}
	if err := fs.MkdirAll(parentDir(name)); err != nil {
		return nil, errs.Wrap(err, "IC1001", "mkdir blob")
	}
	f, err := fs.Create(name)
	if err != nil {
		return nil, errs.Wrap(err, "IC1001", "buat file blob")
	}
	w := &Writer{f: f, fs: fs, name: name, opts: opts}
	if opts.Keyring != nil {
		if err := w.initCrypto(); err != nil {
			_ = f.Close()
			w.dek.Zero()
			_ = fs.Remove(name)
			return nil, err
		}
	}
	hdr := w.buildHeader()
	w.hdr = hdr
	buf := make([]byte, HeaderSize)
	copy(buf, hdr[:])
	if w.enc {
		buf = make([]byte, HeaderPad)
		copy(buf, hdr[:])
		copy(buf[HeaderSize:], w.wrapped)
	}
	if _, err := f.WriteAt(buf, 0); err != nil {
		_ = f.Close()
		w.dek.Zero()
		_ = fs.Remove(name)
		return nil, errs.Wrap(err, "IC1001", "tulis header blob")
	}
	w.off = uint64(len(buf))
	return w, nil
}

func (w *Writer) initCrypto() error {
	pfx, err := crypto.NewNoncePrefix(w.opts.Rnd)
	if err != nil {
		return err
	}
	dek, err := crypto.NewDEK(w.opts.Rnd)
	if err != nil {
		return err
	}
	wrapped, err := w.opts.Keyring.WrapDEK(&dek, w.opts.FileID)
	if err != nil {
		dek.Zero()
		return err
	}
	w.enc, w.dek, w.pfx, w.wrapped = true, dek, pfx, wrapped
	return nil
}

func (w *Writer) buildHeader() [HeaderSize]byte {
	var h [HeaderSize]byte
	copy(h[0:4], magicHeader)
	h[4] = FileTypeBlob
	binary.LittleEndian.PutUint16(h[6:8], FormatVersion)
	if w.enc {
		h[5] = 1
		binary.LittleEndian.PutUint16(h[8:10], crypto.SuiteAESGCM)
		binary.LittleEndian.PutUint32(h[12:16], w.opts.Keyring.KekVer())
		binary.LittleEndian.PutUint64(h[32:40], w.pfx)
		binary.LittleEndian.PutUint32(h[40:44], uint32(len(w.wrapped)))
	}
	binary.LittleEndian.PutUint64(h[16:24], w.opts.FileID)
	binary.LittleEndian.PutUint64(h[24:32], w.opts.HLC)
	copy(h[44:60], w.opts.DBUUID[:])
	binary.LittleEndian.PutUint32(h[60:64], crc32c.Checksum(h[:60]))
	return h
}

func recordAAD(hdr []byte, fileID, off uint64, key []byte) []byte {
	aad := crypto.AAD(hdr, fileID, off, 0)
	aad = appendUvarint(aad, uint64(len(key)))
	return append(aad, key...)
}

// Append menambahkan satu record (key, value) dan mengembalikan pointer
// yang dapat disimpan di SST. Offset/length mencakup seluruh record on-disk.
func (w *Writer) Append(key, value []byte) (Ptr, error) {
	var p Ptr
	if w.finished {
		return p, errs.New("IC1001", "blob writer sudah selesai", nil)
	}
	if w.failed {
		return p, errs.New("IC1001", "blob writer gagal; wajib Abort", nil)
	}
	if w.f == nil {
		return p, errs.New("IC1001", "blob writer sudah ditutup", nil)
	}
	if len(key) == 0 {
		return p, errs.New("IC1001", "key blob kosong", nil)
	}
	if len(value) > MaxRecordBytes {
		return p, errs.New("IC1001", "nilai blob melebihi batas record", nil)
	}
	if w.enc && (w.off >= 1<<32 || uint64(len(value))+16 > (1<<32)-w.off) {
		return p, errs.New("IC1004", "file blob terenkripsi melewati 4 GiB", nil)
	}
	body := make([]byte, 0, 2*binary.MaxVarintLen64+len(key)+len(value)+16)
	body = appendUvarint(body, uint64(len(key)))
	body = appendUvarint(body, uint64(len(value)))
	body = append(body, key...)
	if w.enc {
		ct, err := crypto.Encrypt(&w.dek, w.pfx, uint32(w.off), recordAAD(w.hdr[:], w.opts.FileID, w.off, key), value)
		if err != nil {
			w.failed = true
			return p, errs.Wrap(err, "IC7001", "enkripsi record blob")
		}
		body = append(body, ct...)
	} else {
		body = append(body, value...)
	}
	if len(body) > MaxRecordBytes-4 {
		return p, errs.New("IC1001", "record blob melebihi batas", nil)
	}
	rec := make([]byte, 4+len(body))
	binary.LittleEndian.PutUint32(rec[:4], crc32c.Checksum(body))
	copy(rec[4:], body)
	if w.off > math.MaxInt64-uint64(len(rec)) {
		return p, errs.New("IC1001", "offset blob melewati batas", nil)
	}
	if _, err := w.f.WriteAt(rec, int64(w.off)); err != nil {
		w.failed = true
		return p, errs.Wrap(err, "IC1001", "tulis record blob")
	}
	p = Ptr{FileID: w.opts.FileID, Offset: w.off, Length: uint64(len(rec))}
	w.off += uint64(len(rec))
	w.records++
	return p, nil
}

// Finish men-sync dan menutup file blob. Ukuran file dikembalikan untuk
// metadata manifest NEW_BLOB.
func (w *Writer) Finish() (uint64, error) {
	if w.finished {
		return 0, errs.New("IC1001", "blob writer sudah selesai", nil)
	}
	if w.failed {
		return 0, errs.New("IC1001", "blob writer gagal", nil)
	}
	if w.records == 0 {
		w.Abort()
		return 0, errs.New("IC1001", "blob tanpa record", nil)
	}
	w.finished = true
	defer w.dek.Zero()
	if err := w.f.Sync(); err != nil {
		w.failed = true
		_ = w.f.Close()
		w.f = nil
		return 0, errs.Wrap(err, "IC1001", "fsync blob")
	}
	if err := w.f.Close(); err != nil {
		w.failed = true
		w.f = nil
		return 0, errs.Wrap(err, "IC1001", "tutup blob")
	}
	w.f = nil
	return w.off, nil
}

// Abort menutup dan menghapus file blob.
func (w *Writer) Abort() {
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
	w.dek.Zero()
	w.failed = true
	if w.fs != nil && w.name != "" {
		_ = w.fs.Remove(w.name)
	}
}
