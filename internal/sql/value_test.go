package sql

import (
	"bytes"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

func TestParseTypeName_tipeDasarDanPenolakan(t *testing.T) {
	cases := []struct {
		src     TypeName
		want    ColumnType
		wantErr string
	}{
		{TypeName{Name: "INT"}, ColumnType{Kind: DataInt}, ""},
		{TypeName{Name: "BIGINT"}, ColumnType{Kind: DataInt}, ""},
		{TypeName{Name: "SMALLINT"}, ColumnType{Kind: DataInt}, ""},
		{TypeName{Name: "BOOLEAN"}, ColumnType{Kind: DataBool}, ""},
		{TypeName{Name: "TEXT"}, ColumnType{Kind: DataText}, ""},
		{TypeName{Name: "VARCHAR", Args: []int{12}}, ColumnType{Kind: DataText, Length: 12}, ""},
		{TypeName{Name: "CHARACTER VARYING"}, ColumnType{Kind: DataText}, ""},
		{TypeName{Name: "BYTEA"}, ColumnType{Kind: DataBytes}, ""},
		{TypeName{Name: "TIMESTAMP"}, ColumnType{Kind: DataTimestamp}, ""},
		{TypeName{Name: "TIMESTAMP WITH TIME ZONE", Args: []int{6}}, ColumnType{Kind: DataTimestamp}, ""},
		{TypeName{Name: "NUMERIC"}, ColumnType{Kind: DataNumeric}, ""},
		{TypeName{Name: "NUMERIC", Args: []int{10, 2}}, ColumnType{Kind: DataNumeric, Precision: 10, Scale: 2}, ""},
		{TypeName{Name: "UUID"}, ColumnType{Kind: DataUUID}, ""},
		{TypeName{Name: "JSON"}, ColumnType{}, "IC3012"},
		{TypeName{Name: "INT", Args: []int{1}}, ColumnType{}, "IC3001"},
		{TypeName{Name: "VARCHAR", Args: []int{0}}, ColumnType{}, "IC3001"},
		{TypeName{Name: "NUMERIC", Args: []int{2, 3}}, ColumnType{}, "IC3001"},
		{TypeName{Name: "NUMERIC", Args: []int{1001}}, ColumnType{}, "IC3001"},
		{TypeName{Name: "TIMESTAMP", Args: []int{7}}, ColumnType{}, "IC3001"},
	}
	for _, tc := range cases {
		t.Run(tc.src.Name, func(t *testing.T) {
			got, err := ParseTypeName(tc.src)
			if tc.wantErr != "" {
				if err == nil || !errs.Is(err, tc.wantErr) {
					t.Fatalf("error = %v, mau %s", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("error tak terduga: %v", err)
			}
			if got != tc.want {
				t.Fatalf("tipe = %+v, mau %+v", got, tc.want)
			}
		})
	}
}

func TestDecimal_parsingAritmetikaDanPembulatan(t *testing.T) {
	cases := []struct {
		src  string
		want string
	}{
		{"0", "0"},
		{"-0.00", "0"},
		{"1.20", "1.2"},
		{"+12.3400", "12.34"},
		{".5", "0.5"},
		{"5.", "5"},
		{"1e3", "1000"},
		{"1.25e-2", "0.0125"},
		{"-0.001", "-0.001"},
	}
	for _, tc := range cases {
		d, err := ParseDecimal(tc.src)
		if err != nil {
			t.Fatalf("ParseDecimal(%q) error: %v", tc.src, err)
		}
		if d.String() != tc.want {
			t.Fatalf("ParseDecimal(%q) = %s, mau %s", tc.src, d.String(), tc.want)
		}
	}
	for _, bad := range []string{"", ".", "1..2", "1e", "abc", "1e100000", "1e10000"} {
		if _, err := ParseDecimal(bad); err == nil {
			t.Fatalf("ParseDecimal(%q) seharusnya gagal", bad)
		}
	}

	a, _ := ParseDecimal("1.25")
	b, _ := ParseDecimal("0.75")
	if got := a.Add(b).String(); got != "2" {
		t.Fatalf("Add = %s", got)
	}
	if got := a.Sub(b).String(); got != "0.5" {
		t.Fatalf("Sub = %s", got)
	}
	if got := a.Mul(b).String(); got != "0.9375" {
		t.Fatalf("Mul = %s", got)
	}
	if q, err := a.Div(b); err != nil || q.String() != "1.666666666666666667" {
		t.Fatalf("Div = %v, %v", q, err)
	}
	if q, err := a.Mod(b); err != nil || q.String() != "0.5" {
		t.Fatalf("Mod = %v, %v", q, err)
	}
	zero, _ := ParseDecimal("0")
	if _, err := a.Div(zero); !errs.Is(err, "IC3009") {
		t.Fatalf("Div nol error = %v, mau IC3009", err)
	}
	if got := a.Rescale(1).String(); got != "1.3" {
		t.Fatalf("Rescale(1) = %s", got)
	}
	neg, _ := ParseDecimal("-1.25")
	if got := neg.Rescale(1).String(); got != "-1.3" {
		t.Fatalf("Rescale negatif = %s", got)
	}
	if err := a.CheckPrecision(2, 2); err == nil {
		t.Fatal("1.25 seharusnya melebihi NUMERIC(2,2)")
	}
	if err := a.CheckPrecision(4, 2); err != nil {
		t.Fatalf("1.25 harus muat NUMERIC(4,2): %v", err)
	}
	n, err := a.Rescale(0).Int64()
	if err != nil || n != 1 {
		t.Fatalf("Int64 = %d, %v", n, err)
	}
}

func TestValue_parseCastDanCompare(t *testing.T) {
	if n, err := ParseInt("-42"); err != nil || n != -42 {
		t.Fatalf("ParseInt = %d, %v", n, err)
	}
	if _, err := ParseInt("999999999999999999999"); !errs.Is(err, "IC3011") {
		t.Fatalf("ParseInt overflow error = %v", err)
	}
	if b, err := ParseBool("YeS"); err != nil || !b {
		t.Fatalf("ParseBool = %v, %v", b, err)
	}
	us, err := ParseTimestamp("2026-12-23 18:30:00.123456+07:00")
	if err != nil {
		t.Fatal(err)
	}
	wantUS, _ := ParseTimestamp("2026-12-23 11:30:00.123456Z")
	if us != wantUS {
		t.Fatalf("timestamp = %d, mau %d", us, wantUS)
	}
	if _, err := ParseTimestamp("bukan waktu"); err == nil {
		t.Fatal("timestamp invalid seharusnya gagal")
	}
	u, err := ParseUUID("550e8400-e29b-41d4-a716-446655440000")
	if err != nil || FormatUUID(u) != "550e8400-e29b-41d4-a716-446655440000" {
		t.Fatalf("UUID = %v, %v", FormatUUID(u), err)
	}
	if _, err := ParseUUID("zz"); err == nil {
		t.Fatal("UUID invalid seharusnya gagal")
	}
	if raw, err := ParseBytes(`\x00ff`); err != nil || !bytes.Equal(raw, []byte{0, 0xff}) {
		t.Fatalf("ParseBytes = %v, %v", raw, err)
	}
	if _, err := ParseBytes(`\xzz`); err == nil {
		t.Fatal("bytea invalid seharusnya gagal")
	}

	intT := ColumnType{Kind: DataInt}
	textT := ColumnType{Kind: DataText, Length: 4}
	once := NewTextValue("12")
	if v, err := CastValue(once, intT); err != nil || v.Kind != ValueInt || v.Int != 12 {
		t.Fatalf("cast text->int = %+v, %v", v, err)
	}
	if _, err := CastValue(NewTextValue("12345"), textT); !errs.Is(err, "IC3011") {
		t.Fatalf("text terlalu panjang error = %v", err)
	}
	if v, err := CastValue(NewIntValue(1), ColumnType{Kind: DataBool}); err != nil || !v.Bool {
		t.Fatalf("cast int->bool = %+v, %v", v, err)
	}
	if v, err := CastValue(NewTextValue("12.50"), ColumnType{Kind: DataNumeric, Precision: 4, Scale: 2}); err != nil || v.Num.String() != "12.5" {
		t.Fatalf("cast text->numeric = %+v, %v", v, err)
	}
	if v, err := CastValue(NewIntValue(7), ColumnType{Kind: DataText}); err != nil || v.Text != "7" {
		t.Fatalf("cast int->text = %+v, %v", v, err)
	}
	if _, err := CastValue(NewBytesValue([]byte("x")), intT); !errs.Is(err, "IC3010") {
		t.Fatalf("cast bytes->int error = %v", err)
	}
	if v, err := CastValue(NullValue(), intT); err != nil || !v.IsNull() {
		t.Fatalf("cast NULL = %+v, %v", v, err)
	}

	cmp, err := CompareValues(NullValue(), NewIntValue(0))
	if err != nil || cmp >= 0 {
		t.Fatalf("NULL vs 0 = %d, %v", cmp, err)
	}
	a, _ := ParseDecimal("1.2")
	b, _ := ParseDecimal("1.20")
	cmp, err = CompareValues(NewNumericValue(a), NewNumericValue(b))
	if err != nil || cmp != 0 {
		t.Fatalf("1.2 vs 1.20 = %d, %v", cmp, err)
	}
	if _, err := CompareValues(NewIntValue(1), NewTextValue("1")); err == nil {
		t.Fatal("perbandingan tipe beda seharusnya gagal")
	}
}
