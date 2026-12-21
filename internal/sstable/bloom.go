package sstable

import (
	"encoding/binary"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// Bloom blocked sesuai ON_DISK_FORMAT §5: baris 64 B (512 bit), 10
// bit/key default, 7 probe per key di dalam satu baris (double
// hashing). Key yang difilter adalah user_key tanpa suffix versi.
//
// Layout payload filter (sebelum trailer blok):
//
//	magic u32 "ICFB" | bits_per_key u8 | num_lines u32 LE |
//	data(num_lines * 64 B)
const (
	filterMagic       = 0x46424349 // "ICFB" little-endian
	filterLineBits    = 512        // bit per baris (64 B)
	filterProbes      = 7
	filterMinLines    = 1
	filterHeaderSize  = 4 + 1 + 4
	defaultBitsPerKey = 10
)

// FilterBuilder mengumpulkan hash user key dan menghasilkan payload
// filter. Bit dipasang pada Finish sehingga jumlah baris final
// diketahui tanpa realokasi. Tidak thread-safe.
type FilterBuilder struct {
	bitsPerKey int
	hashes     []uint64
}

func NewFilterBuilder(bitsPerKey int) *FilterBuilder {
	if bitsPerKey <= 0 {
		bitsPerKey = defaultBitsPerKey
	}
	return &FilterBuilder{bitsPerKey: bitsPerKey}
}

// Add memasukkan satu user key. Duplikat aman.
func (fb *FilterBuilder) Add(userKey []byte) {
	fb.hashes = append(fb.hashes, fnv1a64(userKey))
}

// Finish mengembalikan payload filter final; nil bila tanpa key.
func (fb *FilterBuilder) Finish() []byte {
	if len(fb.hashes) == 0 {
		fb.hashes = fb.hashes[:0]
		return nil
	}
	lines := (len(fb.hashes)*fb.bitsPerKey + filterLineBits - 1) / filterLineBits
	if lines < filterMinLines {
		lines = filterMinLines
	}
	data := make([]byte, filterHeaderSize+lines*64)
	binary.LittleEndian.PutUint32(data[0:], filterMagic)
	data[4] = byte(fb.bitsPerKey)
	binary.LittleEndian.PutUint32(data[5:], uint32(lines))
	for _, h := range fb.hashes {
		setBloomBits(data[filterHeaderSize:], lines, h)
	}
	fb.hashes = fb.hashes[:0]
	return data
}

// setBloomBits memasang 7 bit probe key dalam barisnya.
func setBloomBits(data []byte, lines int, h uint64) {
	line := uint64(uint32(h>>32)) * uint64(lines) >> 32
	p1 := uint32(h)
	p2 := uint32(h>>32) | 1
	for i := 0; i < filterProbes; i++ {
		pos := (p1 + uint32(i)*p2) % filterLineBits
		data[line*64+uint64(pos/8)] |= 1 << (pos % 8)
	}
}

// allBitsSet memeriksa seluruh 7 bit probe key. data = area bit filter.
func allBitsSet(data []byte, lines int, h uint64) bool {
	line := uint64(uint32(h>>32)) * uint64(lines) >> 32
	p1 := uint32(h)
	p2 := uint32(h>>32) | 1
	for i := 0; i < filterProbes; i++ {
		pos := (p1 + uint32(i)*p2) % filterLineBits
		if data[line*64+uint64(pos/8)]&(1<<(pos%8)) == 0 {
			return false
		}
	}
	return true
}

// fnv1a64 hash deterministik lintas proses. FNV-1a lalu finalizer
// splitmix64: FNV mentah punya avalanche lemah untuk key berawalan
// sama, yang meng-cluster pemilihan baris bloom.
func fnv1a64(key []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for _, c := range key {
		h ^= uint64(c)
		h *= prime64
	}
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	h ^= h >> 31
	return h
}

// Filter membaca payload filter hasil Finish.
type Filter struct {
	data       []byte
	lines      int
	bitsPerKey int
}

func newFilter(payload []byte) (*Filter, error) {
	if len(payload) < filterHeaderSize {
		return nil, errs.New("IC1001", "filter terpendek 9 byte", nil)
	}
	if binary.LittleEndian.Uint32(payload) != filterMagic {
		return nil, errs.New("IC1001", "magic filter salah", nil)
	}
	bpk := int(payload[4])
	lines := int(binary.LittleEndian.Uint32(payload[5:]))
	if lines < filterMinLines || len(payload) != filterHeaderSize+lines*64 {
		return nil, errs.New("IC1001", "ukuran filter tidak cocok", nil)
	}
	return &Filter{data: payload[filterHeaderSize:], lines: lines, bitsPerKey: bpk}, nil
}

// MayContain false berarti key pasti tidak ada di file; true masih
// bisa salah (false positive sesuai bits_per_key).
func (f *Filter) MayContain(userKey []byte) bool {
	if f == nil {
		return true // tanpa filter: selalu mungkin
	}
	return allBitsSet(f.data, f.lines, fnv1a64(userKey))
}
