package crypto

import (
	"encoding/binary"

	"github.com/Olyssara/IcoriaDB/internal/crc32c"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// Ukuran header file umum (ON_DISK_FORMAT §3).
const (
	HeaderSize     = 64
	HeaderPad      = 4096
	WrappedDEKLen  = 60 // nonce 12 + DEK 32 + tag 16 (suite 1)
	FlagEncrypted  = 1 << 0
	FlagWholeFile  = 1 << 1
	FileTypeWAL    = 1
	FileTypeSST    = 2
	FileTypeMan    = 3
	FileTypeBlob   = 4
	FileTypeKey    = 5
	FileTypeAudit  = 6
	FileTypeBackup = 7
	FileTypeSpill  = 8
)

// FileHeader field header 64 byte yang sama untuk semua file IcoriaDB
// (ON_DISK_FORMAT §3). Wrapped DEK disimpan setelah header, bukan di
// dalam struct ini.
type FileHeader struct {
	FileType      byte
	Flags         byte
	FormatVer     uint16
	SuiteID       uint16
	KekVer        uint32
	FileID        uint64
	HLC           uint64
	NoncePrefix   uint64
	WrappedDEKLen uint32
	DBUUID        [16]byte
}

// Encrypted melaporkan apakah flag bit0 terpasang.
func (h FileHeader) Encrypted() bool { return h.Flags&FlagEncrypted != 0 }

// BuildHeader menyusun header 64 byte kanonik beserta CRC32C byte 0-59.
func BuildHeader(h FileHeader) [HeaderSize]byte {
	var raw [HeaderSize]byte
	copy(raw[0:4], []byte{'I', 'C', 'D', 'B'})
	raw[4] = h.FileType
	raw[5] = h.Flags
	binary.LittleEndian.PutUint16(raw[6:8], h.FormatVer)
	binary.LittleEndian.PutUint16(raw[8:10], h.SuiteID)
	// byte 10..12 reserved = 0
	binary.LittleEndian.PutUint32(raw[12:16], h.KekVer)
	binary.LittleEndian.PutUint64(raw[16:24], h.FileID)
	binary.LittleEndian.PutUint64(raw[24:32], h.HLC)
	binary.LittleEndian.PutUint64(raw[32:40], h.NoncePrefix)
	binary.LittleEndian.PutUint32(raw[40:44], h.WrappedDEKLen)
	copy(raw[44:60], h.DBUUID[:])
	binary.LittleEndian.PutUint32(raw[60:64], crc32c.Checksum(raw[:60]))
	return raw
}

// ParseHeader memvalidasi magic, reserved, dan CRC header umum.
// Kode error mengikuti pemanggil (mis. IC1003 untuk manifest).
func ParseHeader(raw []byte, code string) (FileHeader, error) {
	var h FileHeader
	if len(raw) < HeaderSize {
		return h, errs.New(code, "header file terpendek 64 byte", nil)
	}
	if string(raw[0:4]) != "ICDB" {
		return h, errs.New(code, "magic header salah", nil)
	}
	if binary.LittleEndian.Uint16(raw[10:12]) != 0 {
		return h, errs.New(code, "reserved header tidak nol", nil)
	}
	if binary.LittleEndian.Uint32(raw[60:64]) != crc32c.Checksum(raw[:60]) {
		return h, errs.New(code, "header_crc salah", nil)
	}
	h.FileType = raw[4]
	h.Flags = raw[5]
	h.FormatVer = binary.LittleEndian.Uint16(raw[6:8])
	h.SuiteID = binary.LittleEndian.Uint16(raw[8:10])
	h.KekVer = binary.LittleEndian.Uint32(raw[12:16])
	h.FileID = binary.LittleEndian.Uint64(raw[16:24])
	h.HLC = binary.LittleEndian.Uint64(raw[24:32])
	h.NoncePrefix = binary.LittleEndian.Uint64(raw[32:40])
	h.WrappedDEKLen = binary.LittleEndian.Uint32(raw[40:44])
	copy(h.DBUUID[:], raw[44:60])
	return h, nil
}
