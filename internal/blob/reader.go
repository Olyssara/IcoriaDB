package blob

import (
	"bytes"
	"encoding/binary"
	"math"

	"github.com/Olyssara/IcoriaDB/internal/crc32c"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// Reader membaca satu file blob. Thread-safe setelah konstruksi
// (ReadAt aman untuk akses konkuren).
type Reader struct {
	f      vfs.File
	size   uint64
	fileID uint64
	start  uint64
	enc    bool
	dek    crypto.DEK
	pfx    uint64
	hdr    [HeaderSize]byte
}

// OpenReader membuka file blob, memvalidasi header, dan membuka DEK bila
// terenkripsi. File terenkripsi tanpa keyring ditolak IC7002.
func OpenReader(fs vfs.FS, name string, keyring *crypto.Keyring) (*Reader, error) {
	f, err := fs.Open(name)
	if err != nil {
		return nil, errs.Wrap(err, "IC1001", "buka blob")
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, errs.Wrap(err, "IC1001", "stat blob")
	}
	if st.Size < HeaderSize {
		_ = f.Close()
		return nil, errs.New("IC1001", "blob terpendek", nil)
	}
	r := &Reader{f: f, size: uint64(st.Size)}
	if err := r.load(keyring); err != nil {
		_ = f.Close()
		r.dek.Zero()
		return nil, err
	}
	return r, nil
}

func (r *Reader) load(kr *crypto.Keyring) error {
	hdr := make([]byte, HeaderSize)
	if _, err := r.f.ReadAt(hdr, 0); err != nil {
		return errs.Wrap(err, "IC1001", "baca header blob")
	}
	if !bytes.Equal(hdr[:4], magicHeader) || hdr[4] != FileTypeBlob {
		return errs.New("IC1001", "header blob salah", nil)
	}
	if binary.LittleEndian.Uint32(hdr[60:64]) != crc32c.Checksum(hdr[:60]) {
		return errs.New("IC1001", "CRC header blob gagal", nil)
	}
	ver := binary.LittleEndian.Uint16(hdr[6:8])
	if ver == 0 || ver > FormatVersion {
		return errs.New("IC1001", "format blob lebih baru", nil)
	}
	if hdr[5]&^byte(1) != 0 {
		return errs.New("IC1001", "flags header blob tidak dikenal", nil)
	}
	if binary.LittleEndian.Uint16(hdr[10:12]) != 0 {
		return errs.New("IC1001", "reserved header blob tidak nol", nil)
	}
	fileID := binary.LittleEndian.Uint64(hdr[16:24])
	if fileID == 0 {
		return errs.New("IC1001", "file_id blob 0", nil)
	}
	copy(r.hdr[:], hdr)
	r.fileID = fileID
	r.start = HeaderSize
	if hdr[5]&1 != 0 {
		suite := binary.LittleEndian.Uint16(hdr[8:10])
		if suite != crypto.SuiteAESGCM {
			return errs.New("IC7001", "suite enkripsi blob tidak dikenal", nil)
		}
		wlen := binary.LittleEndian.Uint32(hdr[40:44])
		if wlen != 60 {
			return errs.New("IC7001", "wrapped_dek blob harus 60 byte", nil)
		}
		if binary.LittleEndian.Uint64(hdr[32:40]) == 0 {
			return errs.New("IC7001", "nonce_prefix blob nol tidak sah", nil)
		}
		if r.size < HeaderPad {
			return errs.New("IC1001", "blob terenkripsi terlalu pendek", nil)
		}
		pad := make([]byte, HeaderPad-HeaderSize-int(wlen))
		if _, err := r.f.ReadAt(pad, int64(HeaderSize+int(wlen))); err != nil {
			return errs.Wrap(err, "IC1001", "baca padding header blob")
		}
		for _, b := range pad {
			if b != 0 {
				return errs.New("IC1001", "padding header blob tidak nol", nil)
			}
		}
		if kr == nil {
			return errs.New("IC7002", "blob terenkripsi tanpa keyring", nil)
		}
		wrapped := make([]byte, wlen)
		if _, err := r.f.ReadAt(wrapped, HeaderSize); err != nil {
			return errs.Wrap(err, "IC1001", "baca wrapped_dek blob")
		}
		dek, err := kr.UnwrapDEK(wrapped, fileID, binary.LittleEndian.Uint32(hdr[12:16]))
		if err != nil {
			return err
		}
		r.enc, r.dek, r.pfx = true, dek, binary.LittleEndian.Uint64(hdr[32:40])
		r.start = HeaderPad
	} else if binary.LittleEndian.Uint16(hdr[8:10]) != 0 ||
		binary.LittleEndian.Uint32(hdr[12:16]) != 0 ||
		binary.LittleEndian.Uint32(hdr[40:44]) != 0 ||
		binary.LittleEndian.Uint64(hdr[32:40]) != 0 {
		return errs.New("IC1001", "metadata enkripsi blob ada tanpa flag", nil)
	}
	return nil
}

// FileID identifier file blob.
func (r *Reader) FileID() uint64 { return r.fileID }

// Size ukuran file blob.
func (r *Reader) Size() uint64 { return r.size }

// Encrypted melaporkan apakah file blob terenkripsi.
func (r *Reader) Encrypted() bool { return r.enc }

// VerifyAll memindai seluruh record dari awal sampai akhir file,
// memverifikasi CRC, panjang, dan tag AEAD setiap record (bila
// terenkripsi). Mengembalikan jumlah record yang tervalidasi.
func (r *Reader) VerifyAll() (uint64, error) {
	var count uint64
	off := r.start
	if off < HeaderSize || off > r.size {
		return 0, errs.New("IC1001", "offset data blob di luar file", nil)
	}
	for off < r.size {
		// Baca header record minimal untuk mengetahui panjang varint.
		probeLen := uint64(4 + 2*5 + 64) // crc + 2 varint + key minimum
		if probeLen > r.size-off {
			probeLen = r.size - off
		}
		probe := make([]byte, probeLen)
		if _, err := r.f.ReadAt(probe, int64(off)); err != nil {
			return count, errs.Wrap(err, "IC1001", "baca header record blob")
		}
		if len(probe) < 6 {
			return count, errs.New("IC1001", "record blob terlalu pendek", nil)
		}
		keyLen, n1 := binary.Uvarint(probe[4:])
		if n1 <= 0 || keyLen == 0 || keyLen > MaxRecordBytes {
			return count, errs.New("IC1001", "key_len record blob rusak", nil)
		}
		valLen, n2 := binary.Uvarint(probe[4+n1:])
		if n2 <= 0 || valLen > MaxRecordBytes {
			return count, errs.New("IC1001", "value_len record blob rusak", nil)
		}
		total := uint64(4 + n1 + n2)
		if keyLen > r.size-off-total {
			return count, errs.New("IC1001", "key record blob terpotong", nil)
		}
		total += keyLen
		needVal := valLen
		if r.enc {
			if needVal > (1<<63)-16 {
				return count, errs.New("IC1001", "value_len record blob tidak sah", nil)
			}
			needVal += 16
		}
		if needVal > r.size-off-total {
			return count, errs.New("IC1001", "nilai record blob terpotong", nil)
		}
		total += needVal
		if total > MaxRecordBytes+4+64 {
			return count, errs.New("IC1001", "record blob melebihi batas", nil)
		}
		buf := make([]byte, total)
		if _, err := r.f.ReadAt(buf, int64(off)); err != nil {
			return count, errs.Wrap(err, "IC1001", "baca record blob")
		}
		key, value, err := r.decodeRecord(buf, off)
		if err != nil {
			return count, err
		}
		_ = key
		_ = value
		count++
		off += total
	}
	if count == 0 {
		return 0, errs.New("IC1001", "blob tanpa record", nil)
	}
	return count, nil
}

// Close menutup handle dan menghapus DEK dari memori.
func (r *Reader) Close() error {
	r.dek.Zero()
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

// ReadValue membaca record pada ptr, memverifikasi CRC/panjang/opsional
// tag AEAD, dan memastikan key record cocok dengan expectedKey.
func (r *Reader) ReadValue(ptr Ptr, expectedKey []byte) ([]byte, error) {
	if ptr.FileID != r.fileID {
		return nil, errs.New("IC1001", "pointer blob menunjuk file lain", nil)
	}
	if ptr.Offset < r.start || ptr.Offset > r.size || ptr.Length > r.size-ptr.Offset {
		return nil, errs.New("IC1001", "pointer blob di luar file", nil)
	}
	if ptr.Length > MaxRecordBytes {
		return nil, errs.New("IC1001", "record blob terlalu besar", nil)
	}
	if r.enc && (ptr.Offset >= 1<<32 || ptr.Offset > math.MaxUint32) {
		return nil, errs.New("IC1001", "offset blob melewati batas nonce", nil)
	}
	buf := make([]byte, ptr.Length)
	if _, err := r.f.ReadAt(buf, int64(ptr.Offset)); err != nil {
		return nil, errs.Wrap(err, "IC1001", "baca record blob")
	}
	key, value, err := r.decodeRecord(buf, ptr.Offset)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(key, expectedKey) {
		return nil, errs.New("IC1001", "key record blob tidak cocok", nil)
	}
	return value, nil
}

func (r *Reader) decodeRecord(rec []byte, off uint64) ([]byte, []byte, error) {
	if len(rec) < 4+2 {
		return nil, nil, errs.New("IC1001", "record blob terlalu pendek", nil)
	}
	wantCRC := binary.LittleEndian.Uint32(rec[:4])
	body := rec[4:]
	if crc32c.Checksum(body) != wantCRC {
		return nil, nil, errs.New("IC1001", "CRC record blob gagal", nil)
	}
	keyLen, n := binary.Uvarint(body)
	if n <= 0 || keyLen == 0 || keyLen > MaxRecordBytes {
		return nil, nil, errs.New("IC1001", "key_len record blob rusak", nil)
	}
	body = body[n:]
	valLen, n := binary.Uvarint(body)
	if n <= 0 || valLen > MaxRecordBytes {
		return nil, nil, errs.New("IC1001", "value_len record blob rusak", nil)
	}
	body = body[n:]
	if keyLen > uint64(len(body)) {
		return nil, nil, errs.New("IC1001", "key record blob terpotong", nil)
	}
	key := body[:keyLen]
	rest := body[keyLen:]
	if r.enc {
		if valLen > uint64(len(rest)) || uint64(len(rest)) != valLen+16 {
			return nil, nil, errs.New("IC1001", "ciphertext record blob terpotong", nil)
		}
		plain, err := crypto.Decrypt(&r.dek, r.pfx, uint32(off), recordAAD(r.hdr[:], r.fileID, off, key), rest)
		if err != nil {
			return nil, nil, err
		}
		if uint64(len(plain)) != valLen {
			return nil, nil, errs.New("IC1001", "panjang plaintext blob salah", nil)
		}
		return key, plain, nil
	}
	if uint64(len(rest)) != valLen {
		return nil, nil, errs.New("IC1001", "nilai record blob terpotong", nil)
	}
	return key, rest, nil
}
