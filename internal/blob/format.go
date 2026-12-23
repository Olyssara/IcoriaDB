// Package blob mengimplementasikan blob log value separation sesuai
// docs/ON_DISK_FORMAT.md §7: file append-only berisi record
// crc32c | key_len | value_len | key | value [| tag AEAD], dengan pointer
// (file_id, offset, length) yang disimpan sebagai nilai kind BLOB_PTR di SST.
package blob

import (
	"encoding/binary"
	"math"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

const (
	// FileTypeBlob tipe file di header umum (ON_DISK_FORMAT §3).
	FileTypeBlob = 4
	// FormatVersion versi format file blob yang ditulis.
	FormatVersion = 1
	// HeaderSize ukuran header umum 64 byte.
	HeaderSize = 64
	// HeaderPad offset data pertama untuk file terenkripsi (header + wrapped DEK).
	HeaderPad = 4096
	// MaxRecordBytes batas keras satu record blob agar pointer/panjang rusak
	// tidak memicu alokasi tak terbatas.
	MaxRecordBytes = 256 << 20
)

var magicHeader = []byte{'I', 'C', 'D', 'B'}

// Ptr pointer nilai blob yang disimpan di SST (kind 3):
// file_id(varint) | offset(varint) | length(varint).
type Ptr struct {
	FileID uint64
	Offset uint64
	Length uint64
}

// Encode menyusun byte pointer kanonik.
func (p Ptr) Encode() []byte {
	out := make([]byte, 0, 20)
	out = binary.AppendUvarint(out, p.FileID)
	out = binary.AppendUvarint(out, p.Offset)
	out = binary.AppendUvarint(out, p.Length)
	return out
}

// DecodePtr membaca pointer kanonik; menolak field nol, overflow, atau
// byte sisa.
func DecodePtr(b []byte) (Ptr, error) {
	var p Ptr
	if len(b) == 0 {
		return p, errs.New("IC1001", "pointer blob kosong", nil)
	}
	fileID, n := binary.Uvarint(b)
	if n <= 0 {
		return p, errs.New("IC1001", "file_id pointer blob rusak", nil)
	}
	b = b[n:]
	offset, n := binary.Uvarint(b)
	if n <= 0 {
		return p, errs.New("IC1001", "offset pointer blob rusak", nil)
	}
	b = b[n:]
	length, n := binary.Uvarint(b)
	if n <= 0 || n != len(b) {
		return p, errs.New("IC1001", "length pointer blob rusak", nil)
	}
	if fileID == 0 || offset == 0 || length == 0 {
		return p, errs.New("IC1001", "pointer blob berisi field nol", nil)
	}
	if length > MaxRecordBytes || offset > math.MaxInt64 || length > math.MaxInt64 || offset > math.MaxInt64-length {
		return p, errs.New("IC1001", "pointer blob di luar batas", nil)
	}
	p.FileID, p.Offset, p.Length = fileID, offset, length
	return p, nil
}

func appendUvarint(dst []byte, v uint64) []byte {
	return binary.AppendUvarint(dst, v)
}

func parentDir(name string) string {
	for i := len(name) - 1; i >= 0; i-- {
		if name[i] == '/' {
			return name[:i]
		}
	}
	return "."
}
