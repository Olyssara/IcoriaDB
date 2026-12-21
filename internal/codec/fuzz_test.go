package codec

import (
	"bytes"
	"math"
	"testing"
)

// FuzzCodec_intFloat_roundtrip: properti memcmp == urutan nilai, acak.
func FuzzCodec_intFloatRoundtrip(f *testing.F) {
	f.Add(int64(42), 3.14)
	f.Add(int64(-1), math.Copysign(0, -1))
	f.Fuzz(func(t *testing.T, i int64, fl float64) {
		ki := AppendInt(nil, i)
		gi, rest, err := DecodeInt(ki)
		if err != nil || gi != i || len(rest) != 0 {
			t.Fatalf("int roundtrip: %d -> %d err %v", i, gi, err)
		}
		if math.IsNaN(fl) {
			fl = 1 // NaN dilarang langsung; sudah diuji kanonikal terpisah
		}
		kf := AppendFloat(nil, fl)
		gf, rest, err := DecodeFloat(kf)
		if err != nil || gf != fl || len(rest) != 0 {
			t.Fatalf("float roundtrip: %v -> %v err %v", fl, gf, err)
		}
		// urutan memcmp == urutan nilai
		i2, f2 := i+1, fl+1
		if math.IsInf(fl+1, 1) {
			f2 = fl
		}
		if bytes.Compare(AppendInt(nil, i), AppendInt(nil, i2)) >= 0 {
			t.Fatalf("urutan int rusak: %d", i)
		}
		if fl == f2 {
			return
		}
		a := AppendFloat(nil, fl)
		b := AppendFloat(nil, f2)
		if fl < f2 && bytes.Compare(a, b) >= 0 {
			t.Fatalf("urutan float rusak: %v < %v tapi key >=", fl, f2)
		}
		if fl > f2 && bytes.Compare(a, b) <= 0 {
			t.Fatalf("urutan float rusak: %v > %v tapi key <=", fl, f2)
		}
	})
}

// FuzzCodec_bytes_roundtrip: escape/terminator tidak pernah kehilangan data.
func FuzzCodec_bytesRoundtrip(f *testing.F) {
	f.Add([]byte("abc\x00def"))
	f.Add([]byte{0x00, 0xFF, 0x00, 0x01})
	f.Fuzz(func(t *testing.T, v []byte) {
		got, rest, err := DecodeBytes(AppendBytes(nil, v))
		if err != nil || !bytes.Equal(got, v) || len(rest) != 0 {
			t.Fatalf("roundtrip: %x -> %x rest %d err %v", v, got, len(rest), err)
		}
	})
}
