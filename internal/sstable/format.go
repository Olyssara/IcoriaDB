// Package sstable mengimplementasikan format Sorted String Table
// sesuai docs/ON_DISK_FORMAT.md §5:
//
//	[header 64B][wrapped_dek pad 4KB bila terenkripsi][data block]*[filter][index]
//	[properties][metaindex][footer 64B]
//
// Blok plaintext: payload | compression(1) | crc32c(4).
// Blok terenkripsi: ciphertext(payload) | compression(1) | crc32c(4) | tag(16).
//
// Enkripsi: suite 1 AES-256-GCM, nonce = prefix‖offset,
// AAD = header‖file_id‖offset‖compression; CRC atas ciphertext‖compression.
//
// Internal key = user_key ‖ ts_inv(8) ‖ kind(1); ts_inv = ^commit_ts
// big-endian sehingga versi terbaru terurut pertama.
package sstable

import (
	"encoding/binary"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// FormatVersion versi format file SST yang ditulis. v3 memakai layout byte
// v2, tetapi entri diurutkan menurut user key lalu versi (compareInternal).
// File v1/v2 naik menurut kedua urutan sehingga dibaca dengan cara yang sama.
const FormatVersion = 3

// Magic footer: "ICDBSST\0" (8 byte).
var magic = []byte{'I', 'C', 'D', 'B', 'S', 'S', 'T', 0}

// magicHeader 4 byte pertama header file: "ICDB".
var magicHeader = []byte{'I', 'C', 'D', 'B'}

// FileTypeSST tipe file di header umum (ON_DISK_FORMAT §3).
const FileTypeSST = 2

// Jenis kompresi blok SST (ON_DISK_FORMAT §5).
const (
	// CompressionNone tanpa kompresi.
	CompressionNone byte = 0
	// CompressionLZ4 kompresi blok LZ4 (github.com/pierrec/lz4/v4).
	CompressionLZ4 byte = 1
	// CompressionZSTD kompresi zstd (github.com/klauspost/compress/zstd).
	CompressionZSTD byte = 2
)

const compressionNone = CompressionNone

// Jenis entri dalam internal key (ON_DISK_FORMAT §5).
const (
	// KindValue nilai inline.
	KindValue = 1
	// KindTombstone penanda penghapusan.
	KindTombstone = 2
	// KindBlobPtr nilai berupa pointer blob (blob.Ptr.Encode).
	KindBlobPtr = 3

	kindValue     = KindValue
	kindTombstone = KindTombstone
	kindBlobPtr   = KindBlobPtr
)

// BlockHandle posisi blok dalam file: offset + panjang on-disk.
type BlockHandle struct {
	Offset uint64
	Size   uint64 // payload + trailer, termasuk tag AEAD jika ada
}

// footerSize ukuran footer tetap 64 byte.
const footerSize = 64

// headerSize ukuran header file umum.
const headerSize = 64

// EncodeFooter menulis footer 64 byte:
// metaindex_handle(20) | index_handle(20) | format_ver(2) | reserved(2) |
// file_crc(4) | magic(8). Handle dipad-encode 20 byte: varint lalu nol.
func EncodeFooter(dst []byte, meta, index BlockHandle, fileCRC uint32) []byte {
	// 20 byte per handle: offset varint + size varint + pad nol
	dst = appendPaddedHandle(dst, meta)
	dst = appendPaddedHandle(dst, index)
	var b [8]byte
	b[0] = byte(FormatVersion)
	b[1] = byte(FormatVersion >> 8)
	// b[2..3] reserved = 0
	dst = append(dst, b[:4]...)
	dst = leU32(dst, fileCRC)
	dst = append(dst, 0, 0, 0, 0, 0, 0, 0, 0) // reserved agar 64 byte
	dst = append(dst, magic...)
	if len(dst) != footerSize {
		panic("internal/sstable: panjang footer tidak 64")
	}
	return dst
}

func appendPaddedHandle(dst []byte, h BlockHandle) []byte {
	start := len(dst)
	dst = uvarint(dst, h.Offset)
	dst = uvarint(dst, h.Size)
	for len(dst)-start < 20 {
		dst = append(dst, 0)
	}
	return dst
}

// DecodeFooter membaca footer 64 byte; memvalidasi magic dan format_ver.
func DecodeFooter(b []byte) (meta, index BlockHandle, fileCRC uint32, err error) {
	if len(b) < footerSize {
		return BlockHandle{}, BlockHandle{}, 0, errs.New("IC1001", "footer terpendek 64 byte", nil)
	}
	b = b[len(b)-footerSize:]
	if string(b[56:64]) != string(magic) {
		return BlockHandle{}, BlockHandle{}, 0, errs.New("IC1001", "footer magic salah", nil)
	}
	ver := int(b[40]) | int(b[41])<<8
	if ver == 0 || ver > FormatVersion {
		return BlockHandle{}, BlockHandle{}, 0, errs.New("IC1001",
			"format_ver lebih baru dari binary", nil)
	}
	if b[42] != 0 || b[43] != 0 {
		return BlockHandle{}, BlockHandle{}, 0, errs.New("IC1001", "reserved footer tidak nol", nil)
	}
	for _, v := range b[48:56] {
		if v != 0 {
			return BlockHandle{}, BlockHandle{}, 0, errs.New("IC1001", "padding footer tidak nol", nil)
		}
	}
	meta, ok := readPaddedHandle(b[0:20])
	if !ok {
		return BlockHandle{}, BlockHandle{}, 0, errs.New("IC1001", "metaindex handle rusak", nil)
	}
	index, ok = readPaddedHandle(b[20:40])
	if !ok {
		return BlockHandle{}, BlockHandle{}, 0, errs.New("IC1001", "index handle rusak", nil)
	}
	fileCRC = binary.LittleEndian.Uint32(b[44:48])
	return meta, index, fileCRC, nil
}

func readPaddedHandle(b []byte) (BlockHandle, bool) {
	if len(b) != 20 {
		return BlockHandle{}, false
	}
	off, n := binaryUvarint(b)
	if n <= 0 {
		return BlockHandle{}, false
	}
	size, n2 := binaryUvarint(b[n:])
	if n2 <= 0 || n+n2 > 20 {
		return BlockHandle{}, false
	}
	// sisanya harus nol (reserved)
	for _, c := range b[n+n2 : 20] {
		if c != 0 {
			return BlockHandle{}, false
		}
	}
	return BlockHandle{Offset: off, Size: size}, true
}

// leU32 append uint32 little-endian.
func leU32(dst []byte, v uint32) []byte {
	return append(dst, byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
}

func binaryUvarint(b []byte) (uint64, int) {
	var x, s uint64
	for i, c := range b {
		if c < 0x80 {
			if i > 9 || (i == 9 && c > 1) {
				return 0, 0
			}
			return x | uint64(c)<<s, i + 1
		}
		x |= uint64(c&0x7f) << s
		s += 7
	}
	return 0, 0
}

func uvarint(dst []byte, v uint64) []byte {
	for v >= 0x80 {
		dst = append(dst, byte(v)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}
