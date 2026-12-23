package sql

import (
	"bytes"
	"math"
	"math/big"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/codec"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

func storageTestTable() Table {
	return Table{
		ID:   7,
		Name: QualifiedName{"public", "sample"},
		Columns: []Column{
			{Name: "id", Type: TypeName{Name: "INT"}, NotNull: true},
			{Name: "flag", Type: TypeName{Name: "BOOL"}},
			{Name: "nama", Type: TypeName{Name: "VARCHAR", Args: []int{20}}},
			{Name: "raw", Type: TypeName{Name: "BYTEA"}},
			{Name: "ts", Type: TypeName{Name: "TIMESTAMP"}},
			{Name: "amount", Type: TypeName{Name: "NUMERIC", Args: []int{20, 4}}},
			{Name: "uid", Type: TypeName{Name: "UUID"}},
		},
		PrimaryKey: &KeyConstraint{Columns: []string{"id"}},
	}
}

func sampleStorageRow() []Value {
	d, _ := ParseDecimal("123.4500")
	return []Value{
		NewIntValue(42),
		NewBoolValue(true),
		NewTextValue("halo"),
		NewBytesValue([]byte{0x00, 0xFF, 0x01}),
		NewTimestampValue(1700000000123456),
		NewNumericValue(d),
		NewUUIDValue([16]byte{0x55, 0x0e, 0x84, 0x00, 0xe2, 0x9b, 0x41, 0xd4, 0xa7, 0x16, 0x44, 0x66, 0x55, 0x44, 0x00, 0x00}),
	}
}

func TestRowCodec_roundtripSemuaTipeDanNULL(t *testing.T) {
	table := storageTestTable()
	row := sampleStorageRow()
	raw, err := EncodeRow(table.Columns, row)
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := EncodeRow(table.Columns, row)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, raw2) {
		t.Fatal("EncodeRow tidak deterministik")
	}
	got, err := DecodeRow(table.Columns, raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(row) {
		t.Fatalf("jumlah kolom = %d", len(got))
	}
	for i := range row {
		cmp, err := CompareValues(row[i], got[i])
		if err != nil || cmp != 0 {
			t.Fatalf("kolom %d: %+v vs %+v, cmp=%d err=%v", i, row[i], got[i], cmp, err)
		}
	}

	nullRow := make([]Value, len(row))
	for i := range nullRow {
		nullRow[i] = NullValue()
	}
	rawNull, err := EncodeRow(table.Columns, nullRow)
	if err != nil {
		t.Fatal(err)
	}
	gotNull, err := DecodeRow(table.Columns, rawNull)
	if err != nil {
		t.Fatal(err)
	}
	for i := range gotNull {
		if !gotNull[i].IsNull() {
			t.Fatalf("kolom %d harus NULL: %+v", i, gotNull[i])
		}
	}
}

func TestRowCodec_tolakPayloadRusak(t *testing.T) {
	table := storageTestTable()
	raw, err := EncodeRow(table.Columns, sampleStorageRow())
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; n < len(raw); n++ {
		if _, err := DecodeRow(table.Columns, raw[:n]); err == nil {
			t.Fatalf("potongan %d byte diterima", n)
		}
	}
	extra := append(append([]byte(nil), raw...), 0x00)
	if _, err := DecodeRow(table.Columns, extra); !errs.Is(err, "IC1003") {
		t.Fatalf("byte sisa error = %v, mau IC1003", err)
	}
	future := append([]byte(nil), raw...)
	future[0] = rowFormatVersion + 1
	if _, err := DecodeRow(table.Columns, future); !errs.Is(err, "IC1006") {
		t.Fatalf("versi baru error = %v, mau IC1006", err)
	}
	old := append([]byte(nil), raw...)
	old[0] = 0
	if _, err := DecodeRow(table.Columns, old); !errs.Is(err, "IC1003") {
		t.Fatalf("versi nol error = %v, mau IC1003", err)
	}
	if _, err := DecodeRow(table.Columns[:len(table.Columns)-1], raw); !errs.Is(err, "IC1003") {
		t.Fatalf("jumlah kolom beda error = %v, mau IC1003", err)
	}
	if _, err := DecodeRow(table.Columns, []byte{rowFormatVersion, 1, 0, 2}); err == nil {
		t.Fatal("nilai BOOL 2 seharusnya ditolak")
	}
	if _, err := EncodeRow(table.Columns, sampleStorageRow()[:1]); err == nil {
		t.Fatal("jumlah nilai kurang seharusnya ditolak")
	}
	badType := sampleStorageRow()
	badType[0] = NewTextValue("42")
	if _, err := EncodeRow(table.Columns, badType); err == nil {
		t.Fatal("tipe nilai salah seharusnya ditolak")
	}
	badNum := sampleStorageRow()
	badNum[5] = Value{Kind: ValueNumeric}
	if _, err := EncodeRow(table.Columns, badNum); err == nil {
		t.Fatal("numerik nil seharusnya ditolak")
	}
}

func keyTestCols() map[string]Column {
	return map[string]Column{
		"int":       {Name: "v", Type: TypeName{Name: "INT"}},
		"bool":      {Name: "v", Type: TypeName{Name: "BOOL"}},
		"text":      {Name: "v", Type: TypeName{Name: "TEXT"}},
		"bytes":     {Name: "v", Type: TypeName{Name: "BYTEA"}},
		"timestamp": {Name: "v", Type: TypeName{Name: "TIMESTAMP"}},
		"numeric":   {Name: "v", Type: TypeName{Name: "NUMERIC"}},
		"uuid":      {Name: "v", Type: TypeName{Name: "UUID"}},
	}
}

func numericValue(t *testing.T, s string) Value {
	t.Helper()
	d, err := ParseDecimal(s)
	if err != nil {
		t.Fatal(err)
	}
	return NewNumericValue(d)
}

func TestKeyTuple_urutanSamaDenganPerbandinganNilai(t *testing.T) {
	cols := keyTestCols()
	cases := map[string][]Value{
		"int": {
			NullValue(), NewIntValue(math.MinInt64), NewIntValue(-100), NewIntValue(-1),
			NewIntValue(0), NewIntValue(1), NewIntValue(100), NewIntValue(math.MaxInt64),
		},
		"bool":      {NullValue(), NewBoolValue(false), NewBoolValue(true)},
		"text":      {NullValue(), NewTextValue(""), NewTextValue("a"), NewTextValue("a\x00"), NewTextValue("a\x00b"), NewTextValue("ab"), NewTextValue("b"), NewTextValue("é")},
		"bytes":     {NullValue(), NewBytesValue(nil), NewBytesValue([]byte{0}), NewBytesValue([]byte{0, 0}), NewBytesValue([]byte{0, 1}), NewBytesValue([]byte{1}), NewBytesValue([]byte{0xFF})},
		"timestamp": {NullValue(), NewTimestampValue(math.MinInt64), NewTimestampValue(-1), NewTimestampValue(0), NewTimestampValue(1700000000000000), NewTimestampValue(math.MaxInt64)},
		"numeric": {
			NullValue(), numericValue(t, "-1000000"), numericValue(t, "-10"), numericValue(t, "-2"),
			numericValue(t, "-1.5"), numericValue(t, "-0.001"), numericValue(t, "0"),
			numericValue(t, "0.001"), numericValue(t, "1.5"), numericValue(t, "2"), numericValue(t, "10"),
			numericValue(t, "1000000"),
		},
		"uuid": {
			NullValue(),
			NewUUIDValue([16]byte{}),
			NewUUIDValue([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}),
			NewUUIDValue([16]byte{0x80}),
			NewUUIDValue([16]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}),
		},
	}
	for name, values := range cases {
		t.Run(name, func(t *testing.T) {
			col := cols[name]
			var prev []byte
			for i, v := range values {
				key, err := EncodeKeyTuple([]Column{col}, []Value{v})
				if err != nil {
					t.Fatalf("nilai %d encode: %v", i, err)
				}
				if i > 0 {
					if cmp, _ := CompareValues(values[i-1], v); cmp >= 0 {
						t.Fatalf("daftar uji tidak terurut di %d: %+v >= %+v", i, values[i-1], v)
					}
					if bytes.Compare(prev, key) >= 0 {
						t.Fatalf("urutan kunci salah di %d: %x >= %x", i, prev, key)
					}
				}
				got, rest, err := DecodeKeyTuple([]Column{col}, key)
				if err != nil || len(rest) != 0 {
					t.Fatalf("decode nilai %d: rest=%x err=%v", i, rest, err)
				}
				cmp, err := CompareValues(v, got[0])
				if err != nil || cmp != 0 {
					t.Fatalf("roundtrip nilai %d: %+v vs %+v err=%v", i, v, got[0], err)
				}
				prev = key
			}
		})
	}
}

func TestKeyTuple_kompositDanPenolakanKorupsi(t *testing.T) {
	cols := []Column{
		{Name: "a", Type: TypeName{Name: "INT"}},
		{Name: "b", Type: TypeName{Name: "TEXT"}},
		{Name: "c", Type: TypeName{Name: "BOOL"}},
	}
	vals := []Value{NewIntValue(-7), NewTextValue("x\x00y"), NewBoolValue(true)}
	key, err := EncodeKeyTuple(cols, vals)
	if err != nil {
		t.Fatal(err)
	}
	for n := 0; n < len(key); n++ {
		if _, _, err := DecodeKeyTuple(cols, key[:n]); err == nil {
			t.Fatalf("potongan %d byte diterima", n)
		}
	}
	bad := append([]byte(nil), key...)
	bad[0] = 0x02
	if _, _, err := DecodeKeyTuple(cols, bad); !errs.Is(err, "IC1003") {
		t.Fatalf("tag null salah error = %v", err)
	}
	if _, err := EncodeKeyTuple(cols, vals[:2]); err == nil {
		t.Fatal("jumlah nilai kunci kurang seharusnya ditolak")
	}
	if _, err := EncodeKeyTuple(cols, []Value{NewIntValue(1), NewTextValue("x"), NewTextValue("bukan bool")}); err == nil {
		t.Fatal("tipe nilai kunci salah seharusnya ditolak")
	}

	numCol := []Column{{Name: "n", Type: TypeName{Name: "NUMERIC"}}}
	// Tag angka nol sah.
	if _, _, err := DecodeKeyTuple(numCol, []byte{0x01, 0x02}); err != nil {
		t.Fatalf("nol numerik ditolak: %v", err)
	}
	// Tag numerik tidak dikenal.
	if _, _, err := DecodeKeyTuple(numCol, []byte{0x01, 0x09}); err == nil {
		t.Fatal("tag numerik tidak dikenal seharusnya ditolak")
	}
	// Numerik tanpa terminator.
	if _, _, err := DecodeKeyTuple(numCol, []byte{0x01, 0x03, 0, 0, 0, 0, 0, 0, 0, 0, '1'}); err == nil {
		t.Fatal("numerik tanpa terminator seharusnya ditolak")
	}
	// Digit tidak kanonik (awalan nol).
	if _, _, err := DecodeKeyTuple(numCol, []byte{0x01, 0x03, 0, 0, 0, 0, 0, 0, 0, 0, '0', '1', 0}); err == nil {
		t.Fatal("digit numerik tidak kanonik seharusnya ditolak")
	}
}

func FuzzRowDecode(f *testing.F) {
	table := storageTestTable()
	validRow, err := EncodeRow(table.Columns, sampleStorageRow())
	if err != nil {
		f.Fatal(err)
	}
	validKey, err := EncodeKeyTuple(table.Columns, sampleStorageRow())
	if err != nil {
		f.Fatal(err)
	}
	f.Add(validRow)
	f.Add(validKey)
	f.Add([]byte{})
	f.Add([]byte{rowFormatVersion, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		if row, err := DecodeRow(table.Columns, data); err == nil {
			re, err := EncodeRow(table.Columns, row)
			if err != nil {
				t.Fatalf("re-encode baris gagal: %v", err)
			}
			row2, err := DecodeRow(table.Columns, re)
			if err != nil {
				t.Fatalf("decode ulang baris gagal: %v", err)
			}
			if len(row2) != len(row) {
				t.Fatalf("jumlah kolom berubah")
			}
			for i := range row {
				cmp, err := CompareValues(row[i], row2[i])
				if err != nil || cmp != 0 {
					t.Fatalf("nilai kolom %d berubah: %+v vs %+v (%v)", i, row[i], row2[i], err)
				}
			}
		}
		if vals, rest, err := DecodeKeyTuple(table.Columns, data); err == nil && len(rest) == 0 {
			re, err := EncodeKeyTuple(table.Columns, vals)
			if err != nil {
				t.Fatalf("re-encode kunci gagal: %v", err)
			}
			vals2, rest2, err := DecodeKeyTuple(table.Columns, re)
			if err != nil || len(rest2) != 0 {
				t.Fatalf("decode ulang kunci gagal: %v rest=%x", err, rest2)
			}
			for i := range vals {
				cmp, err := CompareValues(vals[i], vals2[i])
				if err != nil || cmp != 0 {
					t.Fatalf("nilai kunci %d berubah: %+v vs %+v (%v)", i, vals[i], vals2[i], err)
				}
			}
		}
	})
}

func TestRowCodec_numericDiLuarBatasRepresentasi(t *testing.T) {
	if _, err := ParseDecimal("1e9999"); err != nil {
		t.Fatalf("1e9999 harus masih muat: %v", err)
	}
	// Skala negatif yang membuat koefisien melebihi batas digit ditolak.
	col := []Column{{Name: "n", Type: TypeName{Name: "NUMERIC"}}}
	badKey := append([]byte{0x01, 0x01, 0x03}, codec.AppendInt(nil, -10000)...)
	badKey = append(badKey, '1', '2', 0x00)
	if _, _, err := DecodeKeyTuple(col, badKey); !errs.Is(err, "IC1003") {
		t.Fatalf("kunci numerik terlalu panjang error = %v, mau IC1003", err)
	}
	// Decimal yang tidak representable ditolak encoder.
	tooBig, err := ParseDecimal("1e-10000")
	if err != nil {
		t.Fatal(err)
	}
	tooBig = newDecimal(tooBig.coeff, 0)
	tooBig.coeff = tooBig.coeff.Mul(tooBig.coeff, new(big.Int).Exp(big.NewInt(10), big.NewInt(maxDecimalDigits+1), nil))
	if _, err := EncodeRow(col, []Value{NewNumericValue(tooBig)}); !errs.Is(err, "IC3011") {
		t.Fatalf("EncodeRow numerik besar error = %v", err)
	}
	if _, err := EncodeKeyTuple(col, []Value{NewNumericValue(tooBig)}); !errs.Is(err, "IC3011") {
		t.Fatalf("EncodeKeyTuple numerik besar error = %v", err)
	}
}
