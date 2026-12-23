// Package spill menyediakan file sementara terenkripsi (sort/hash spill ke
// disk) dengan DEK efemeral khusus sesi/proses yang hanya hidup di RAM.
//
// Format file (ON_DISK_FORMAT §13):
//
//	[header 64B file_type=8][padding nol hingga 4096][record*]
//
// Header memakai header umum §3 dengan flags.bit0, suite_id=1, kek_ver=0,
// wrapped_dek_len=0: DEK tidak pernah ditulis ke disk maupun dibungkus KEK.
// Nonce = nonce_prefix(file, acak) ‖ uint32(offset record); AAD =
// header‖file_id‖offset. Record memakai framing blok 32 KB internal/wal.
// Setelah proses berhenti DEK musnah sehingga file spill tidak dapat dibaca.
package spill

import (
	"bytes"
	"errors"
	"io"

	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

const (
	// FileTypeSpill tipe file di header umum §3.
	FileTypeSpill = crypto.FileTypeSpill
	// FormatVersion versi format file spill.
	FormatVersion = 1
	// HeaderSize ukuran header umum 64 byte.
	HeaderSize = crypto.HeaderSize
	// HeaderPad offset record pertama (header + padding nol 4 KB).
	HeaderPad = crypto.HeaderPad
)

// Manager memegang DEK efemeral sesi dan membuka/membuat file spill.
type Manager struct {
	fs     vfs.FS
	rnd    env.Rand
	dek    crypto.DEK
	nextID uint64
	closed bool
}

// NewManager membuat sesi spill dengan DEK efemeral acak di memori.
func NewManager(fs vfs.FS, rnd env.Rand) (*Manager, error) {
	if fs == nil {
		return nil, errs.New("IC7002", "spill memerlukan filesystem", nil)
	}
	if rnd == nil {
		var err error
		rnd, err = env.NewCryptoRand()
		if err != nil {
			return nil, errs.Wrap(err, "IC7002", "buat sumber acak spill")
		}
	}
	dek, err := crypto.NewDEK(rnd)
	if err != nil {
		return nil, err
	}
	return &Manager{fs: fs, rnd: rnd, dek: dek, nextID: 1}, nil
}

// Close memusnahkan DEK sesi; file spill yang tersisa tidak dapat dibaca lagi.
func (m *Manager) Close() {
	if m.closed {
		return
	}
	m.closed = true
	m.dek.Zero()
}

func (m *Manager) mkdir(name string) error {
	dir := ""
	for i := len(name) - 1; i >= 0; i-- {
		if name[i] == '/' {
			dir = name[:i]
			break
		}
	}
	if dir == "" {
		return nil
	}
	return m.fs.MkdirAll(dir)
}

// Writer menulis satu file spill terenkripsi. Satu pemilik.
type Writer struct {
	m      *Manager
	fs     vfs.FS
	f      vfs.File
	name   string
	rw     *wal.RecordWriter
	closed bool
}

// Create membuat file spill baru dan menulis header + padding 4 KB.
func (m *Manager) Create(name string) (*Writer, error) {
	if m.closed {
		return nil, errs.New("IC7002", "sesi spill sudah ditutup", nil)
	}
	if err := m.mkdir(name); err != nil {
		return nil, errs.Wrap(err, "IC1001", "mkdir spill")
	}
	f, err := m.fs.Create(name)
	if err != nil {
		return nil, errs.Wrap(err, "IC1001", "buat file spill")
	}
	id := m.nextID
	m.nextID++
	pfx, err := crypto.NewNoncePrefix(m.rnd)
	if err != nil {
		_ = f.Close()
		_ = m.fs.Remove(name)
		return nil, err
	}
	hdr := crypto.BuildHeader(crypto.FileHeader{
		FileType:  FileTypeSpill,
		Flags:     crypto.FlagEncrypted,
		FormatVer: FormatVersion,
		SuiteID:   crypto.SuiteAESGCM,
		FileID:    id,
		// kek_ver=0, wrapped_dek_len=0: kunci efemeral tidak pernah
		// ditulis/dibungkus; semua byte 64..4096 padding nol.
		NoncePrefix: pfx,
	})
	prefix := make([]byte, HeaderPad)
	copy(prefix, hdr[:])
	if _, err := f.WriteAt(prefix, 0); err != nil {
		_ = f.Close()
		_ = m.fs.Remove(name)
		return nil, errs.Wrap(err, "IC1001", "tulis header spill")
	}
	rw := wal.NewRecordWriterAt(f, HeaderPad)
	rw.EnableEncryption(wal.Crypt{Header: hdr, FileID: id, Prefix: pfx, DEK: m.dek})
	return &Writer{m: m, fs: m.fs, f: f, name: name, rw: rw}, nil
}

// Append menulis satu record logis terenkripsi.
func (w *Writer) Append(payload []byte) error {
	if w.closed {
		return errs.New("IC1001", "spill writer sudah ditutup", nil)
	}
	return w.rw.Append(payload)
}

// Finish men-sync dan menutup file spill.
func (w *Writer) Finish() error {
	if w.closed {
		return nil
	}
	w.closed = true
	w.rw.ClearEncryption()
	if err := w.f.Sync(); err != nil {
		_ = w.f.Close()
		return errs.Wrap(err, "IC1001", "fsync spill")
	}
	if err := w.f.Close(); err != nil {
		return errs.Wrap(err, "IC1001", "tutup spill")
	}
	return nil
}

// Abort menutup dan menghapus file spill.
func (w *Writer) Abort() {
	if w == nil {
		return
	}
	if !w.closed {
		w.closed = true
		w.rw.ClearEncryption()
		_ = w.f.Close()
	}
	if w.fs != nil && w.name != "" {
		_ = w.fs.Remove(w.name)
	}
}

// Reader membaca satu file spill terenkripsi.
type Reader struct {
	f      vfs.File
	name   string
	rw     *wal.RecordReader
	closed bool
}

// OpenReader membuka file spill; manager wajib memegang DEK sesi yang sama.
func (m *Manager) OpenReader(name string) (*Reader, error) {
	if m.closed {
		return nil, errs.New("IC7002", "sesi spill sudah ditutup", nil)
	}
	f, err := m.fs.Open(name)
	if err != nil {
		return nil, errs.Wrap(err, "IC1001", "buka spill")
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, errs.Wrap(err, "IC1001", "stat spill")
	}
	if st.Size < HeaderPad {
		_ = f.Close()
		return nil, errs.New("IC1001", "file spill terpendek", nil)
	}
	var raw [HeaderSize]byte
	if _, err := f.ReadAt(raw[:], 0); err != nil {
		_ = f.Close()
		return nil, errs.Wrap(err, "IC1001", "baca header spill")
	}
	fh, err := crypto.ParseHeader(raw[:], "IC7001")
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if fh.FileType != FileTypeSpill {
		_ = f.Close()
		return nil, errs.New("IC1001", "file_type bukan spill", nil)
	}
	if fh.FormatVer == 0 || fh.FormatVer > FormatVersion {
		_ = f.Close()
		return nil, errs.New("IC1001", "format spill lebih baru", nil)
	}
	if !fh.Encrypted() || fh.Flags != crypto.FlagEncrypted {
		_ = f.Close()
		return nil, errs.New("IC7001", "spill wajib terenkripsi", nil)
	}
	if fh.SuiteID != crypto.SuiteAESGCM || fh.FileID == 0 || fh.NoncePrefix == 0 ||
		fh.KekVer != 0 || fh.WrappedDEKLen != 0 {
		_ = f.Close()
		return nil, errs.New("IC7001", "metadata enkripsi spill tidak sah", nil)
	}
	pad := make([]byte, HeaderPad-HeaderSize)
	if _, err := f.ReadAt(pad, HeaderSize); err != nil {
		_ = f.Close()
		return nil, errs.Wrap(err, "IC1001", "baca padding spill")
	}
	if !bytes.Equal(pad, make([]byte, len(pad))) {
		_ = f.Close()
		return nil, errs.New("IC7001", "padding header spill tidak nol", nil)
	}
	rr := wal.NewRecordReaderAt(f, name, HeaderPad)
	rr.EnableEncryption(wal.Crypt{
		Header: raw,
		FileID: fh.FileID,
		Prefix: fh.NoncePrefix,
		DEK:    m.dek,
	})
	return &Reader{f: f, name: name, rw: rr}, nil
}

// Next mengembalikan record logis berikutnya; io.EOF di akhir file.
func (r *Reader) Next() ([]byte, error) {
	if r.closed {
		return nil, errs.New("IC1001", "spill reader sudah ditutup", nil)
	}
	b, err := r.rw.Next()
	if errors.Is(err, io.EOF) {
		if r.rw.Torn {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, io.EOF
	}
	if err != nil {
		return nil, err
	}
	// Salin karena payload dapat menunjuk buffer internal reader.
	return append([]byte(nil), b...), nil
}

// Close menutup handle dan menghapus salinan DEK pada reader.
func (r *Reader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.rw.ClearEncryption()
	return r.f.Close()
}
