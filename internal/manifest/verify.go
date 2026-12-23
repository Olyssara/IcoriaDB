package manifest

import (
	"errors"
	"io"

	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// VerifyInfo hasil pemeriksaan read-only manifest aktif.
type VerifyInfo struct {
	Name      string
	Version   *Version
	Encrypted bool
	FileID    uint64
	DBUUID    [16]byte
	HLC       uint64
}

// Verify membaca manifest aktif tanpa rotasi/menulis apa pun, memvalidasi
// header + seluruh record (termasuk tag AEAD bila terenkripsi), lalu
// mengembalikan versi hasil replay. Database baru tanpa CURRENT
// menghasilkan versi kosong.
func Verify(fs vfs.FS, opts Options) (*VerifyInfo, error) {
	opts.Strict = true
	name, err := readCurrent(fs)
	if errors.Is(err, vfs.ErrNotExist) {
		return &VerifyInfo{Version: NewVersion()}, nil
	}
	if err != nil {
		return nil, err
	}
	f, err := fs.Open(name)
	if err != nil {
		return nil, errs.Wrap(err, "IC1003", "buka "+name)
	}
	var raw [headerSize]byte
	n, rerr := f.ReadAt(raw[:], 0)
	_ = f.Close()
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return nil, errs.Wrap(rerr, "IC1003", "baca header "+name)
	}
	if n < headerSize {
		return nil, errs.New("IC1003", "header manifest terpendek 64 byte", nil)
	}
	fh, err := crypto.ParseHeader(raw[:], "IC1003")
	if err != nil {
		return nil, err
	}
	if fh.FileType != FileTypeManifest {
		return nil, errs.New("IC1003", "file_type bukan manifest", nil)
	}
	version, err := recoverVersion(fs, opts)
	if err != nil {
		return nil, err
	}
	return &VerifyInfo{
		Name:      name,
		Version:   version,
		Encrypted: fh.Encrypted(),
		FileID:    fh.FileID,
		DBUUID:    fh.DBUUID,
		HLC:       fh.HLC,
	}, nil
}
