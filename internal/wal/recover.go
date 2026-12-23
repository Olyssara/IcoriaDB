package wal

import (
	"bytes"
	"errors"
	"io"
	"sort"

	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// Recovery hasil pembacaan ulang WAL.
type Recovery struct {
	// Batches semua batch utuh dalam urutan seq naik.
	Batches []Batch
	// TornBytes jumlah byte di ekor TornSegment yang harus dipotong
	// (0 = ekor bersih). Truncate diputuskan pemanggil.
	TornBytes int
	// TornSegment nama segmen (di dir wal) yang ekornya rusak.
	TornSegment string
	// LastSeq seq batch terakhir yang valid (0 = kosong).
	LastSeq uint64
}

// ReaderOptions konfigurasi pembaca recovery WAL.
type ReaderOptions struct {
	// Keyring membuka DEK segmen terenkripsi.
	Keyring *crypto.Keyring
	// DBUUID mengikat segmen terenkripsi ke identitas database (nol = lewati).
	DBUUID [16]byte
	// RequireEncryption menolak segmen plaintext (mode required engine).
	RequireEncryption bool
	// RejectTorn melaporkan ekor rusak/tag gagal sebagai error (dipakai
	// verifikasi read-only alih-alih toleransi crash biasa).
	RejectTorn bool
}

// Reader membaca semua record logis dari semua segmen di dir (urut nomor).
type Reader struct {
	fs   vfs.FS
	dir  string
	opts ReaderOptions
}

// OpenReader membuka reader recovery mode plaintext/kompatibel lama.
func OpenReader(dir string, fs vfs.FS) *Reader {
	return &Reader{fs: fs, dir: dir}
}

// OpenReaderWithOptions membuka reader recovery dengan keyring/kebijakan.
func OpenReaderWithOptions(dir string, fs vfs.FS, opts ReaderOptions) *Reader {
	return &Reader{fs: fs, dir: dir, opts: opts}
}

// Recover membaca seluruh riwayat. Kebijakan (ON_DISK_FORMAT §4):
//   - ekor rusak (CRC salah dengan sisa nol / record terpotong di akhir
//     file / header tak masuk akal di akhir) = crash biasa → catat
//     TornBytes untuk dipotong, recovery sukses;
//   - CRC salah diikuti data non-nol = korupsi tengah → error IC1001,
//     tidak pernah dipotong diam-diam.
func (r *Reader) Recover() (*Recovery, error) {
	names, err := r.fs.List("wal")
	if err != nil {
		if errors.Is(err, vfs.ErrNotExist) {
			return &Recovery{}, nil
		}
		return nil, errs.Wrap(err, "IC1004", "list wal")
	}
	segs := filterSegmen(names)
	if len(segs) == 0 {
		return &Recovery{}, nil
	}

	rec := &Recovery{}
	for _, name := range segs {
		if err := r.recoverSegment(name, rec); err != nil {
			return nil, err
		}
	}
	sort.SliceStable(rec.Batches, func(i, j int) bool {
		return rec.Batches[i].Seq < rec.Batches[j].Seq
	})
	if len(rec.Batches) > 0 {
		rec.LastSeq = rec.Batches[len(rec.Batches)-1].Seq
	}
	return rec, nil
}

// recoverSegment memproses satu segmen: framing record fisik diurai
// RecordReader (blok 32 KB, fragmentasi FIRST/MIDDLE/LAST disusun ulang),
// payload tiap record logis didekode jadi Batch.
func (r *Reader) recoverSegment(name string, rec *Recovery) error {
	path := "wal/" + name
	f, err := r.fs.Open(path)
	if errors.Is(err, vfs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errs.Wrap(err, "IC1004", "buka "+path)
	}
	defer func() { _ = f.Close() }()

	rr, err := r.openSegment(f, path, name)
	if err != nil {
		return err
	}
	defer rr.ClearEncryption()
	for {
		payload, err := rr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		b, err := decodeRecord(payload)
		if err != nil {
			return err
		}
		rec.Batches = append(rec.Batches, b)
	}
	if rr.Torn && r.opts.RejectTorn {
		if rr.crypt != nil {
			return errs.New("IC7001", "ekor WAL rusak/tag AEAD tidak valid: "+path, nil)
		}
		return errs.New("IC1001", "ekor WAL rusak: "+path, nil)
	}
	if rr.Torn {
		// TornBytes milik segmen tempat ekornya rusak: pemanggil memotong
		// ekor segmen itu, bukan segmen lain.
		rec.TornBytes = rr.TornBytes
		rec.TornSegment = name
	}
	return nil
}

// openSegment mendeteksi format segmen: header ICDB terenkripsi (data mulai
// offset 4096) atau segmen plaintext lama (data mulai offset 0).
func (r *Reader) openSegment(f vfs.File, path, name string) (*RecordReader, error) {
	st, err := f.Stat()
	if err != nil {
		return nil, errs.Wrap(err, "IC1001", "stat "+path)
	}
	var raw [crypto.HeaderSize]byte
	n, rerr := f.ReadAt(raw[:], 0)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return nil, errs.Wrap(rerr, "IC1001", "baca header "+path)
	}
	if n >= 4 && bytes.Equal(raw[:4], []byte("ICDB")) {
		hdr, err := crypto.ParseHeader(raw[:], "IC7001")
		if err != nil {
			return nil, err
		}
		if hdr.FileType != crypto.FileTypeWAL {
			return nil, errs.New("IC1001", "file_type bukan WAL: "+path, nil)
		}
		if hdr.FormatVer == 0 || hdr.FormatVer > FormatVersion {
			return nil, errs.New("IC1001", "format WAL lebih baru dari binary", nil)
		}
		if !hdr.Encrypted() {
			if r.opts.RequireEncryption {
				return nil, errs.New("IC7002", "segmen WAL plaintext ditolak pada mode wajib-enkripsi", nil)
			}
			return nil, errs.New("IC1001", "header WAL plaintext tidak didukung", nil)
		}
		if hdr.Flags&^byte(crypto.FlagEncrypted) != 0 {
			return nil, errs.New("IC7001", "flags header WAL tidak dikenal", nil)
		}
		if hdr.SuiteID != crypto.SuiteAESGCM {
			return nil, errs.New("IC7001", "suite enkripsi WAL tidak dikenal", nil)
		}
		if hdr.WrappedDEKLen != crypto.WrappedDEKLen {
			return nil, errs.New("IC7001", "wrapped_dek WAL harus 60 byte", nil)
		}
		if hdr.NoncePrefix == 0 {
			return nil, errs.New("IC7001", "nonce_prefix WAL nol tidak sah", nil)
		}
		if hdr.FileID != segNum(name) {
			return nil, errs.New("IC7001", "file_id segmen WAL tidak cocok dengan nama", nil)
		}
		if r.opts.DBUUID != ([16]byte{}) && hdr.DBUUID != r.opts.DBUUID {
			return nil, errs.New("IC1001", "db_uuid WAL tidak cocok dengan IDENTITY", nil)
		}
		if st.Size < HeaderPad {
			return nil, errs.New("IC1001", "segmen WAL terenkripsi terlalu pendek", nil)
		}
		pad := make([]byte, HeaderPad-crypto.HeaderSize-crypto.WrappedDEKLen)
		if _, err := f.ReadAt(pad, crypto.HeaderSize+crypto.WrappedDEKLen); err != nil {
			return nil, errs.Wrap(err, "IC1001", "baca padding header WAL")
		}
		for _, b := range pad {
			if b != 0 {
				return nil, errs.New("IC7001", "padding header WAL tidak nol", nil)
			}
		}
		if r.opts.Keyring == nil {
			return nil, errs.New("IC7002", "segmen WAL terenkripsi tanpa keyring", nil)
		}
		wrapped := make([]byte, crypto.WrappedDEKLen)
		if _, err := f.ReadAt(wrapped, crypto.HeaderSize); err != nil {
			return nil, errs.Wrap(err, "IC1001", "baca wrapped_dek WAL")
		}
		dek, err := r.opts.Keyring.UnwrapDEK(wrapped, hdr.FileID, hdr.KekVer)
		if err != nil {
			return nil, err
		}
		rr := NewRecordReaderAt(f, path, HeaderPad)
		rr.EnableEncryption(Crypt{
			Header: raw,
			FileID: hdr.FileID,
			Prefix: hdr.NoncePrefix,
			DEK:    dek,
		})
		return rr, nil
	}
	if r.opts.RequireEncryption {
		return nil, errs.New("IC7002", "segmen WAL plaintext ditolak pada mode wajib-enkripsi: "+path, nil)
	}
	return NewRecordReader(f, path), nil
}

func filterSegmen(names []string) []string {
	var out []string
	for _, n := range names {
		if len(n) >= 5 && n[len(n)-4:] == ".wal" {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return segNum(out[i]) < segNum(out[j])
	})
	return out
}

func segNum(n string) uint64 {
	var v uint64
	for _, c := range n[:len(n)-4] {
		if c < '0' || c > '9' {
			return 0
		}
		v = v*10 + uint64(c-'0')
	}
	return v
}
