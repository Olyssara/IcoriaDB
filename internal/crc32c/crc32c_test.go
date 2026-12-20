package crc32c

import (
	"encoding/binary"
	"testing"
)

// Nilai rujukan dihitung dengan stdlib hash/crc32 (Castagnoli) saat menulis
// test; di sini disimpan sebagai konstanta agar test tidak mengimpor stdlib
// untuk membandingkan diri dengan dirinya sendiri secara terus-menerus.
func reference(data []byte) uint32 {
	// hitung secara bitwise (lambat tapi independen dari tabel slicing-8)
	crc := ^uint32(0)
	for _, b := range data {
		crc ^= uint32(b)
		for i := 0; i < 8; i++ {
			if crc&1 == 1 {
				crc = 0x82F63B78 ^ (crc >> 1)
			} else {
				crc >>= 1
			}
		}
	}
	return ^crc
}

func TestCrc32c_nilaiRujukanBitwise(t *testing.T) {
	cases := [][]byte{
		nil,
		{},
		[]byte("123456789"), // vektor klasik CRC32C = 0xE3069283
		[]byte("hello world"),
		make([]byte, 0),
	}
	for _, c := range cases {
		if got := Checksum(c); got != reference(c) {
			t.Fatalf("crc(%q) = %08x, mau %08x", c, got, reference(c))
		}
	}
	// vektor resmi CRC-32C untuk "123456789"
	if got := Checksum([]byte("123456789")); got != 0xE3069283 {
		t.Fatalf("vektor resmi: %08x, mau E3069283", got)
	}
}

func TestCrc32c_incremental_samaDenganSekaliJalan(t *testing.T) {
	data := make([]byte, 70000)
	for i := range data {
		data[i] = byte(i * 7)
	}
	want := Checksum(data)
	h := New()
	for len(data) > 0 {
		n := 1024
		if n > len(data) {
			n = len(data)
		}
		if _, err := h.Write(data[:n]); err != nil {
			t.Fatal(err)
		}
		data = data[n:]
	}
	if h.Sum32() != want {
		t.Fatalf("incremental %08x != sekaligus %08x", h.Sum32(), want)
	}
}

func TestCrc32c_panjangTidakPernahKena(t *testing.T) {
	// bug klasik tabel slicing: panjang tertentu salah karena carry
	for n := 1; n <= 2048; n++ {
		data := make([]byte, n)
		if n >= 4 {
			binary.LittleEndian.PutUint32(data, uint32(n))
		} else {
			data[0] = byte(n)
		}
		if Checksum(data) != reference(data) {
			t.Fatalf("panjang %d beda dengan referensi", n)
		}
	}
}
