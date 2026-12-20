// Package crc32c menyediakan CRC32C (Castagnoli) dengan tabel lookup murni
// Go — tanpa dependensi. Dipakai semua checksum blok dan record
// (docs/ON_DISK_FORMAT.md §1). Hardware CRC32C (SSE4.2) menyusul via
// build tag bila benchmark menunjukkan kebutuhan.
package crc32c

import (
	"encoding/binary"
	"hash"
)

var table [8][256]uint32

func init() {
	// polynomial Castagnoli 0x82F63B78 (reflected)
	for i := 0; i < 256; i++ {
		c := uint32(i)
		for j := 0; j < 8; j++ {
			if c&1 == 1 {
				c = 0x82F63B78 ^ (c >> 1)
			} else {
				c >>= 1
			}
		}
		table[0][i] = c
	}
	for i := 0; i < 256; i++ {
		c := table[0][i]
		for j := 1; j < 8; j++ {
			c = table[0][c&0xFF] ^ (c >> 8)
			table[j][i] = c
		}
	}
}

// Sum menambahkan data ke crc dan mengembalikan nilai baru.
func Sum(crc uint32, data []byte) uint32 {
	crc = ^crc
	for len(data) >= 8 {
		crc ^= binary.LittleEndian.Uint32(data)
		crc = table[7][crc&0xFF] ^
			table[6][(crc>>8)&0xFF] ^
			table[5][(crc>>16)&0xFF] ^
			table[4][crc>>24] ^
			table[3][data[4]] ^
			table[2][data[5]] ^
			table[1][data[6]] ^
			table[0][data[7]]
		data = data[8:]
	}
	for _, b := range data {
		crc = table[0][(crc^uint32(b))&0xFF] ^ (crc >> 8)
	}
	return ^crc
}

// Checksum menghitung CRC32C data dari nol.
func Checksum(data []byte) uint32 { return Sum(0, data) }

// digest membuat CRC32C memenuhi antarmuka hash.Hash32.
type digest struct{ crc uint32 }

// New mengembalikan hash.Hash32 CRC32C.
func New() hash.Hash32 { return &digest{} }

func (d *digest) Write(p []byte) (int, error) {
	d.crc = Sum(d.crc, p)
	return len(p), nil
}
func (d *digest) Sum32() uint32 { return d.crc }
func (d *digest) Sum(b []byte) []byte {
	return append(b, byte(d.crc>>24), byte(d.crc>>16), byte(d.crc>>8), byte(d.crc))
}
func (d *digest) Reset()         { d.crc = 0 }
func (d *digest) Size() int      { return 4 }
func (d *digest) BlockSize() int { return 64 }
