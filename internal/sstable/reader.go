package sstable

import (
	"encoding/binary"
	"errors"
	"io"

	"github.com/Olyssara/IcoriaDB/internal/crc32c"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// Reader membaca satu file SST. Thread-safe setelah konstruksi (satu
// handle file, ReadAt aman konkuren). Iterator tidak thread-safe.
type Reader struct {
	f      vfs.File
	size   int64
	meta   BlockHandle // metaindex
	index  BlockHandle // index
	props  BlockHandle // properties
	filter *Filter     // nil bila file tanpa filter
}

// OpenReader membuka file SST: validasi header, footer, file CRC, lalu
// baca metaindex → properties.
func OpenReader(fs vfs.FS, name string) (*Reader, error) {
	f, err := fs.Open(name)
	if err != nil {
		return nil, errs.Wrap(err, "IC1001", "buka sst")
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, errs.Wrap(err, "IC1001", "stat sst")
	}
	r := &Reader{f: f, size: st.Size}
	if err := r.load(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return r, nil
}

// Close menutup handle file.
func (r *Reader) Close() error {
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

// Entries jumlah entri data (dari properties).
func (r *Reader) Entries() uint64 {
	raw, err := r.readBlock(r.props)
	if err != nil {
		return 0
	}
	it, err := newBlockIter(raw)
	if err != nil {
		return 0
	}
	defer it.release()
	if !it.seekFirst() {
		return 0
	}
	for ; it.Valid(); it.Next() {
		if string(it.Key()) == "icoria.entries" {
			v, _ := binary.Uvarint(it.Value())
			return v
		}
	}
	return 0
}

// readAt membaca n byte pada off dengan pemeriksaan batas.
func (r *Reader) readAt(off, n uint64) ([]byte, error) {
	if off+n > uint64(r.size) {
		return nil, errs.New("IC1001", "baca melewati akhir file", nil)
	}
	buf := make([]byte, n)
	if _, err := r.f.ReadAt(buf, int64(off)); err != nil {
		return nil, errs.Wrap(err, "IC1001", "readat sst")
	}
	return buf, nil
}

// load memvalidasi footer + CRC file + header, lalu memuat handle.
func (r *Reader) load() error {
	if r.size < headerSize+footerSize {
		return errs.New("IC1001", "sst terpendek", nil)
	}
	footerRaw, err := r.readAt(uint64(r.size)-footerSize, footerSize)
	if err != nil {
		return err
	}
	meta, index, fileCRC, err := DecodeFooter(footerRaw)
	if err != nil {
		return err
	}

	// file CRC atas seluruh byte sebelum footer
	crc := uint32(0)
	buf := make([]byte, 64<<10)
	total := r.size - footerSize
	for off := int64(0); off < total; {
		chunk := buf
		if rem := total - off; rem < int64(len(chunk)) {
			chunk = buf[:rem]
		}
		n, rerr := r.f.ReadAt(chunk, off)
		crc = crc32c.Sum(crc, chunk[:n])
		off += int64(n)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return errs.Wrap(rerr, "IC1001", "baca sst utk crc")
		}
	}
	if crc != fileCRC {
		return errs.New("IC1001", "file CRC sst gagal", nil)
	}

	// header
	hdr, err := r.readAt(0, headerSize)
	if err != nil {
		return err
	}
	if string(hdr[0:4]) != string(magicHeader) || hdr[4] != FileTypeSST {
		return errs.New("IC1001", "header sst salah", nil)
	}
	if binary.LittleEndian.Uint32(hdr[60:64]) != crc32c.Checksum(hdr[:60]) {
		return errs.New("IC1001", "CRC header sst gagal", nil)
	}
	if binary.LittleEndian.Uint16(hdr[6:8]) > FormatVersion {
		return errs.New("IC1001", "format sst lebih baru", nil)
	}

	r.meta, r.index = meta, index

	// metaindex → properties
	metaRaw, err := r.readBlock(r.meta)
	if err != nil {
		return err
	}
	it, err := newBlockIter(metaRaw)
	if err != nil {
		return err
	}
	defer it.release()
	if !it.seekFirst() {
		return errs.New("IC1001", "metaindex kosong", nil)
	}
	for ; it.Valid(); it.Next() {
		switch string(it.Key()) {
		case "icoria.props":
			off, n1 := binary.Uvarint(it.Value())
			if n1 <= 0 {
				return errs.New("IC1001", "handle props rusak", nil)
			}
			sz, n2 := binary.Uvarint(it.Value()[n1:])
			if n2 <= 0 {
				return errs.New("IC1001", "handle props rusak", nil)
			}
			r.props = BlockHandle{Offset: off, Size: sz}
		case "icoria.filter":
			off, n1 := binary.Uvarint(it.Value())
			if n1 <= 0 {
				return errs.New("IC1001", "handle filter rusak", nil)
			}
			sz, n2 := binary.Uvarint(it.Value()[n1:])
			if n2 <= 0 {
				return errs.New("IC1001", "handle filter rusak", nil)
			}
			fraw, err := r.readBlock(BlockHandle{Offset: off, Size: sz})
			if err != nil {
				return err
			}
			flt, err := newFilter(fraw)
			if err != nil {
				return err
			}
			r.filter = flt
		}
	}
	if r.props.Size == 0 {
		return errs.New("IC1001", "metaindex tanpa props", nil)
	}
	return nil
}

// readBlock membaca + memvalidasi satu blok pada handle.
func (r *Reader) readBlock(h BlockHandle) ([]byte, error) {
	raw, err := r.readAt(h.Offset, h.Size)
	if err != nil {
		return nil, err
	}
	return decodeBlock(raw)
}
