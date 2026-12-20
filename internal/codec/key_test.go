package codec

import (
	"bytes"
	"math"
	"sort"
	"testing"
)

func TestCodec_uvarintRoundtrip(t *testing.T) {
	cases := []uint64{0, 1, 127, 128, 300, 1 << 20, 1 << 40, ^uint64(0)}
	for _, v := range cases {
		buf := AppendUvarint(nil, v)
		got, rest, err := Uvarint(buf)
		if err != nil || got != v || len(rest) != 0 {
			t.Fatalf("uvarint %d: got %d rest %d err %v", v, got, len(rest), err)
		}
	}
}

func TestCodec_varintZigzagRoundtrip(t *testing.T) {
	cases := []int64{0, -1, 1, -64, 63, 1 << 40, -1 << 40, -1 << 62, 1 << 62}
	for _, v := range cases {
		buf := AppendVarint(nil, v)
		got, rest, err := Varint(buf)
		if err != nil || got != v || len(rest) != 0 {
			t.Fatalf("varint %d: got %d err %v", v, got, err)
		}
	}
}

func TestCodec_memcmpSamaDenganUrutanNilai(t *testing.T) {
	ints := []int64{math.MinInt64, -1 << 40, -1000, -1, 0, 1, 1000, 1 << 40, math.MaxInt64}
	keys := make([][]byte, len(ints))
	for i, v := range ints {
		keys[i] = AppendInt(nil, v)
	}
	// urutkan key pakai memcmp, hasil harus urut nilai juga
	idx := make([]int, len(keys))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return bytes.Compare(keys[idx[a]], keys[idx[b]]) < 0 })
	for j, i := range idx {
		if ints[i] != ints[j] {
			t.Fatalf("urutan int rusak di posisi %d: got %d mau %d", j, ints[i], ints[j])
		}
	}

	floats := []float64{math.Inf(-1), -math.MaxFloat64, -1.5, math.Copysign(0, -1), 0, 1e-300, 1.5, math.MaxFloat64, math.Inf(1), math.NaN()}
	fkeys := make([][]byte, len(floats))
	for i, v := range floats {
		fkeys[i] = AppendFloat(nil, v)
	}
	// NaN kanonikal harus semua byte identik
	nanKey := AppendFloat(nil, math.NaN())
	if !bytes.Equal(nanKey, fkeys[len(fkeys)-1]) {
		t.Fatal("NaN harus kanonikal")
	}
	// -0 == +0 secara byte
	if !bytes.Equal(AppendFloat(nil, math.Copysign(0, -1)), AppendFloat(nil, 0)) {
		t.Fatal("-0 harus sama dengan +0")
	}
	// non-NaN terurut: -0 dan +0 ekuivalen, skip pasangan nol-dengan-nol
	nk := fkeys[:len(fkeys)-1]
	nv := floats[:len(floats)-1]
	for i := 1; i < len(nk); i++ {
		if nv[i-1] == 0 && nv[i] == 0 {
			continue // -0 == +0
		}
		if bytes.Compare(nk[i-1], nk[i]) >= 0 {
			t.Fatalf("urutan float rusak: %v >= %v", nv[i-1], nv[i])
		}
	}
}

func TestCodec_intFloatDecodeRoundtrip(t *testing.T) {
	cases := []int64{-1, 0, 7, math.MinInt64, math.MaxInt64}
	for _, v := range cases {
		got, rest, err := DecodeInt(AppendInt(nil, v))
		if err != nil || got != v || len(rest) != 0 {
			t.Fatalf("int %d: got %d err %v", v, got, err)
		}
	}
	fcases := []float64{-1.5, 0, math.Inf(1), math.Inf(-1), math.MaxFloat64, math.SmallestNonzeroFloat64}
	for _, v := range fcases {
		got, rest, err := DecodeFloat(AppendFloat(nil, v))
		if err != nil || got != v || len(rest) != 0 {
			t.Fatalf("float %v: got %v err %v", v, got, err)
		}
	}
}

func TestCodec_bytesEscapeTerminator(t *testing.T) {
	cases := [][]byte{
		{},
		{0x00},
		{0x00, 0x00},
		{0x01, 0x00, 0x02},
		bytes.Repeat([]byte{0x00, 0xFF}, 100),
		[]byte("hello"),
	}
	for _, v := range cases {
		buf := AppendBytes(nil, v)
		got, rest, err := DecodeBytes(buf)
		if err != nil || !bytes.Equal(got, v) || len(rest) != 0 {
			t.Fatalf("bytes %x: got %x rest %d err %v", v, got, len(rest), err)
		}
	}
}

func TestCodec_urutanByteSamaDenganUrutanBytes(t *testing.T) {
	// escape menjaga urutan byte-level; urutan SQL untuk BYTEA biasa:
	// "a" < "a\x00" < "a\x00\x00" < "a\x01" < "ab" < "a\xff"
	// (0x00 < 0x01 < 0x62 < 0xFF di byte mentah)
	vals := [][]byte{
		[]byte("a"),
		[]byte("a\x00"),
		[]byte("a\x00\x00"),
		[]byte("a\x01"),
		[]byte("ab"),
		[]byte("a\xff"),
	}
	ks := make([][]byte, len(vals))
	for i, v := range vals {
		ks[i] = AppendBytes(nil, v)
	}
	for i := 1; i < len(ks); i++ {
		if bytes.Compare(ks[i-1], ks[i]) >= 0 {
			t.Fatalf("urutan rusak antara %q dan %q", vals[i-1], vals[i])
		}
	}
}

func TestCodec_decodeRusak_errorJelas(t *testing.T) {
	if _, _, err := DecodeInt(nil); err == nil {
		t.Fatal("int kosong harus error")
	}
	if _, _, err := DecodeBytes([]byte{0x00, 0x02}); err == nil {
		t.Fatal("escape tidak valid harus error")
	}
	if _, _, err := DecodeBytes([]byte{0x00, 0xFF}); err == nil {
		t.Fatal("tanpa terminator harus error")
	}
	if _, _, err := Uvarint([]byte{0x80}); err == nil {
		t.Fatal("varint terpotong harus error")
	}
}

func TestCodec_komposit_prefixScan(t *testing.T) {
	// key komposit: int + bytes. Scan prefix int=42 harus menangkap semua
	// kombinasi kolom kedua.
	prefix := AppendInt(nil, 42)
	for _, s := range []string{"a", "z", "", "\x00\xff"} {
		k := AppendBytes(append([]byte(nil), prefix...), []byte(s))
		if !bytes.HasPrefix(k, prefix) {
			t.Fatal("prefix komposit rusak")
		}
	}
	// dan tidak menangkap int=43
	other := AppendInt(nil, 43)
	k := AppendBytes(other, []byte("a"))
	if bytes.HasPrefix(k, prefix) {
		t.Fatal("int 43 tidak boleh masuk prefix 42")
	}
}
