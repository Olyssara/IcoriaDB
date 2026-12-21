// Package codec menyediakan encoding key yang memcomparable (urutan byte
// memcmp == urutan SQL) dan utilitas varint LEB128/zigzag sesuai
// docs/ON_DISK_FORMAT.md bagian 1 dan docs/DATA_ENCODING.md bagian 2.
//
// Konvensi byte: integer tetap little-endian, kecuali komponen key yang
// harus memcomparable (big-endian + transformasi tanda).
package codec

import (
	"encoding/binary"
	"math"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// Varint menandai encoding varint LEB128 (unsigned).
//
// AppendUvarint menulis LEB128 unsigned ke dst.
func AppendUvarint(dst []byte, v uint64) []byte {
	return binary.AppendUvarint(dst, v)
}

// AppendVarint menulis LEB128 signed (zigzag) ke dst.
func AppendVarint(dst []byte, v int64) []byte {
	return binary.AppendVarint(dst, v)
}

// Uvarint membaca LEB128 unsigned; mengembalikan sisa byte.
func Uvarint(b []byte) (v uint64, rest []byte, err error) {
	v, n := binary.Uvarint(b)
	if n <= 0 {
		return 0, nil, errs.New("IC1002", "varint rusak", nil)
	}
	return v, b[n:], nil
}

// Varint membaca LEB128 signed (zigzag); mengembalikan sisa byte.
func Varint(b []byte) (v int64, rest []byte, err error) {
	v, n := binary.Varint(b)
	if n <= 0 {
		return 0, nil, errs.New("IC1002", "varint rusak", nil)
	}
	return v, b[n:], nil
}

// ============================ INTEGER ===================================

// AppendInt memencode int64 memcomparable: big-endian dengan bit tanda
// dibalik (XOR 0x80 pada byte tertinggi). Urutan hasil == urutan nilai.
func AppendInt(dst []byte, v int64) []byte {
	u := uint64(v) ^ 0x8000000000000000
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], u)
	return append(dst, b[:]...)
}

// DecodeInt membalik AppendInt; mengembalikan sisa byte.
func DecodeInt(b []byte) (int64, []byte, error) {
	if len(b) < 8 {
		return 0, nil, errs.New("IC1002", "int terpendek 8 byte", nil)
	}
	u := binary.BigEndian.Uint64(b) ^ 0x8000000000000000
	return int64(u), b[8:], nil
}

// ============================ FLOAT =====================================

// AppendFloat memencode float64 memcomparable (IEEE-754 big-endian;
// positif: bit tanda dibalik, negatif: semua bit dibalik; -0 dinormalisasi
// ke +0; NaN kanonikal terbesar).
func AppendFloat(dst []byte, v float64) []byte {
	if v == 0 {
		v = 0 // normalisasi -0 ke +0
	}
	u := math.Float64bits(v)
	if math.IsNaN(v) {
		u = 0x7FF8000000000001 // kanonikal: NaN selalu paling besar
	} else if u>>63 == 1 {
		u = ^u // negatif: balik semua bit
	} else {
		u ^= 0x8000000000000000 // positif (termasuk +0): balik bit tanda
	}
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], u)
	return append(dst, b[:]...)
}

// DecodeFloat membalik AppendFloat; mengembalikan sisa byte.
func DecodeFloat(b []byte) (float64, []byte, error) {
	if len(b) < 8 {
		return 0, nil, errs.New("IC1002", "float terpendek 8 byte", nil)
	}
	u := binary.BigEndian.Uint64(b)
	switch {
	case u == 0x7FF8000000000001:
		return math.NaN(), b[8:], nil
	case u>>63 == 1:
		u ^= 0x8000000000000000
	default:
		u = ^u
	}
	return math.Float64frombits(u), b[8:], nil
}

// ============================ BOOL ======================================

// AppendBool menulis tag 0x01 (false) / 0x02 (true).
func AppendBool(dst []byte, v bool) []byte {
	if v {
		return append(dst, 0x02)
	}
	return append(dst, 0x01)
}

// DecodeBool membaca tag boolean; mengembalikan sisa byte.
func DecodeBool(b []byte) (bool, []byte, error) {
	if len(b) < 1 {
		return false, nil, errs.New("IC1002", "bool butuh 1 byte", nil)
	}
	switch b[0] {
	case 0x01:
		return false, b[1:], nil
	case 0x02:
		return true, b[1:], nil
	default:
		return false, nil, errs.New("IC1002", "tag bool tidak dikenal", nil)
	}
}

// ============================ BYTEA / TEXT ==============================

// AppendBytes memencode []byte dengan escape 0x00 → 0x00 0xFF dan
// terminator 0x00 0x01 (memcomparable, self-delimiting).
func AppendBytes(dst, v []byte) []byte {
	for _, c := range v {
		if c == 0x00 {
			dst = append(dst, 0x00, 0xFF)
		} else {
			dst = append(dst, c)
		}
	}
	return append(dst, 0x00, 0x01)
}

// DecodeBytes membaca bytes hasil AppendBytes; mengembalikan sisa byte.
func DecodeBytes(b []byte) ([]byte, []byte, error) {
	out := make([]byte, 0, len(b))
	i := 0
	for i < len(b) {
		if b[i] != 0x00 {
			out = append(out, b[i])
			i++
			continue
		}
		if i+1 >= len(b) {
			return nil, nil, errs.New("IC1002", "escape tidak lengkap", nil)
		}
		switch b[i+1] {
		case 0xFF:
			out = append(out, 0x00)
			i += 2
		case 0x01:
			if i+2 > len(b) {
				return nil, nil, errs.New("IC1002", "escape tidak lengkap", nil)
			}
			return out, b[i+2:], nil
		default:
			return nil, nil, errs.New("IC1002", "escape tidak valid", nil)
		}
	}
	return nil, nil, errs.New("IC1002", "terminator hilang", nil)
}

// ============================ UINT ======================================

// AppendUint memencode uint64 memcomparable: big-endian murni.
func AppendUint(dst []byte, v uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	return append(dst, b[:]...)
}

// DecodeUint membalik AppendUint; mengembalikan sisa byte.
func DecodeUint(b []byte) (uint64, []byte, error) {
	if len(b) < 8 {
		return 0, nil, errs.New("IC1002", "uint terpendek 8 byte", nil)
	}
	return binary.BigEndian.Uint64(b), b[8:], nil
}

// ============================ NULL ======================================

// TagNull tag untuk NULL (NULLS FIRST, docs/DATA_ENCODING.md bag. 2).
const TagNull byte = 0x00

// AppendNull menulis tag NULL.
func AppendNull(dst []byte) []byte { return append(dst, TagNull) }
