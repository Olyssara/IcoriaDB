package sql

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// DataType jenis data logis yang didukung lapisan SQL dasar.
type DataType uint8

const (
	DataTypeUnknown DataType = iota
	DataInt
	DataBool
	DataText
	DataBytes
	DataTimestamp
	DataNumeric
	DataUUID
)

func (t DataType) String() string {
	switch t {
	case DataInt:
		return "INT"
	case DataBool:
		return "BOOL"
	case DataText:
		return "TEXT"
	case DataBytes:
		return "BYTEA"
	case DataTimestamp:
		return "TIMESTAMP"
	case DataNumeric:
		return "NUMERIC"
	case DataUUID:
		return "UUID"
	default:
		return "UNKNOWN"
	}
}

// ColumnType tipe kolom yang sudah dinormalisasi dari TypeName parser.
type ColumnType struct {
	Kind      DataType
	Length    int // batas karakter VARCHAR/CHAR; 0 = tanpa batas
	Precision int // presisi NUMERIC; 0 = tanpa batas
	Scale     int // skala NUMERIC
}

// ParseTypeName menormalisasi nama tipe parser ke DataType inti.
func ParseTypeName(t TypeName) (ColumnType, error) {
	name := strings.ToUpper(strings.TrimSpace(t.Name))
	args := t.Args
	noArgs := func() error {
		if len(args) != 0 {
			return errs.New("IC3001", "tipe "+name+" tidak menerima argumen", nil)
		}
		return nil
	}
	switch name {
	case "SMALLINT", "INT", "INTEGER", "BIGINT":
		if err := noArgs(); err != nil {
			return ColumnType{}, err
		}
		return ColumnType{Kind: DataInt}, nil
	case "BOOL", "BOOLEAN":
		if err := noArgs(); err != nil {
			return ColumnType{}, err
		}
		return ColumnType{Kind: DataBool}, nil
	case "TEXT":
		if err := noArgs(); err != nil {
			return ColumnType{}, err
		}
		return ColumnType{Kind: DataText}, nil
	case "VARCHAR", "CHARACTER VARYING", "CHAR", "CHARACTER":
		if len(args) > 1 {
			return ColumnType{}, errs.New("IC3001", "tipe "+name+" menerima paling banyak satu argumen", nil)
		}
		ct := ColumnType{Kind: DataText}
		if len(args) == 1 {
			if args[0] <= 0 {
				return ColumnType{}, errs.New("IC3001", "panjang "+name+" harus positif", nil)
			}
			ct.Length = args[0]
		}
		return ct, nil
	case "BYTEA":
		if err := noArgs(); err != nil {
			return ColumnType{}, err
		}
		return ColumnType{Kind: DataBytes}, nil
	case "BINARY":
		if len(args) > 1 {
			return ColumnType{}, errs.New("IC3001", "tipe BINARY menerima paling banyak satu argumen", nil)
		}
		ct := ColumnType{Kind: DataBytes}
		if len(args) == 1 {
			if args[0] <= 0 {
				return ColumnType{}, errs.New("IC3001", "panjang BINARY harus positif", nil)
			}
			ct.Length = args[0]
		}
		return ct, nil
	case "TIMESTAMP", "TIMESTAMPTZ", "TIMESTAMP WITH TIME ZONE", "TIMESTAMP WITHOUT TIME ZONE":
		if len(args) > 1 || (len(args) == 1 && (args[0] < 0 || args[0] > 6)) {
			return ColumnType{}, errs.New("IC3001", "presisi TIMESTAMP harus 0..6", nil)
		}
		return ColumnType{Kind: DataTimestamp}, nil
	case "NUMERIC", "DECIMAL":
		ct := ColumnType{Kind: DataNumeric}
		switch len(args) {
		case 0:
			return ct, nil
		case 1:
			if args[0] <= 0 || args[0] > 1000 {
				return ColumnType{}, errs.New("IC3001", "presisi NUMERIC harus 1..1000", nil)
			}
			ct.Precision = args[0]
			return ct, nil
		case 2:
			if args[0] <= 0 || args[0] > 1000 {
				return ColumnType{}, errs.New("IC3001", "presisi NUMERIC harus 1..1000", nil)
			}
			if args[1] < 0 || args[1] > args[0] {
				return ColumnType{}, errs.New("IC3001", "skala NUMERIC harus 0..presisi", nil)
			}
			ct.Precision = args[0]
			ct.Scale = args[1]
			return ct, nil
		default:
			return ColumnType{}, errs.New("IC3001", "tipe NUMERIC menerima 0..2 argumen", nil)
		}
	case "UUID":
		if err := noArgs(); err != nil {
			return ColumnType{}, err
		}
		return ColumnType{Kind: DataUUID}, nil
	default:
		return ColumnType{}, errs.New("IC3012", "tipe data belum didukung: "+name, nil)
	}
}

func columnType(c Column) (ColumnType, error) {
	return ParseTypeName(c.Type)
}

// ValueKind jenis nilai runtime SQL.
type ValueKind uint8

const (
	ValueNull ValueKind = iota
	ValueInt
	ValueBool
	ValueText
	ValueBytes
	ValueTimestamp
	ValueNumeric
	ValueUUID
)

func (k ValueKind) String() string {
	switch k {
	case ValueNull:
		return "NULL"
	case ValueInt:
		return "INT"
	case ValueBool:
		return "BOOL"
	case ValueText:
		return "TEXT"
	case ValueBytes:
		return "BYTEA"
	case ValueTimestamp:
		return "TIMESTAMP"
	case ValueNumeric:
		return "NUMERIC"
	case ValueUUID:
		return "UUID"
	default:
		return "NILAI(" + strconv.Itoa(int(k)) + ")"
	}
}

// Value satu nilai SQL. Field yang dipakai bergantung pada Kind.
type Value struct {
	Kind ValueKind
	Int  int64 // INT dan TIMESTAMP (mikrodetik sejak epoch UTC)
	Bool bool
	Text string
	Raw  []byte
	Num  *Decimal
	UUID [16]byte
}

// NullValue membuat nilai NULL.
func NullValue() Value { return Value{Kind: ValueNull} }

// NewIntValue membuat nilai INT.
func NewIntValue(v int64) Value { return Value{Kind: ValueInt, Int: v} }

// NewBoolValue membuat nilai BOOL.
func NewBoolValue(v bool) Value { return Value{Kind: ValueBool, Bool: v} }

// NewTextValue membuat nilai TEXT.
func NewTextValue(v string) Value { return Value{Kind: ValueText, Text: v} }

// NewBytesValue membuat nilai BYTEA dengan salinan byte.
func NewBytesValue(v []byte) Value {
	return Value{Kind: ValueBytes, Raw: append([]byte(nil), v...)}
}

// NewTimestampValue membuat nilai TIMESTAMP dari mikrodetik UTC.
func NewTimestampValue(us int64) Value { return Value{Kind: ValueTimestamp, Int: us} }

// NewNumericValue membuat nilai NUMERIC; d disalin.
func NewNumericValue(d *Decimal) Value { return Value{Kind: ValueNumeric, Num: d.Clone()} }

// NewUUIDValue membuat nilai UUID.
func NewUUIDValue(v [16]byte) Value { return Value{Kind: ValueUUID, UUID: v} }

// IsNull melaporkan nilai NULL.
func (v Value) IsNull() bool { return v.Kind == ValueNull }

// Clone menyalin nilai beserta payload yang dapat dimutasi.
func (v Value) Clone() Value {
	if v.Kind == ValueNumeric && v.Num != nil {
		v.Num = v.Num.Clone()
	}
	if v.Kind == ValueBytes {
		v.Raw = append([]byte(nil), v.Raw...)
	}
	return v
}

func kindForDataType(dt DataType) (ValueKind, bool) {
	switch dt {
	case DataInt:
		return ValueInt, true
	case DataBool:
		return ValueBool, true
	case DataText:
		return ValueText, true
	case DataBytes:
		return ValueBytes, true
	case DataTimestamp:
		return ValueTimestamp, true
	case DataNumeric:
		return ValueNumeric, true
	case DataUUID:
		return ValueUUID, true
	default:
		return ValueNull, false
	}
}

const (
	maxDecimalDigits = 10000
	maxDecimalScale  = 10000
)

// Decimal bilangan desimal eksak: coeff × 10^(-scale). Nilai selalu
// dikanonikalkan (nol berskala 0, nol di belakang titik dibuang).
type Decimal struct {
	coeff *big.Int
	scale int32
}

func newDecimal(coeff *big.Int, scale int32) *Decimal {
	c := new(big.Int).Set(coeff)
	if c.Sign() == 0 {
		return &Decimal{coeff: big.NewInt(0)}
	}
	ten := big.NewInt(10)
	rem := new(big.Int)
	for scale > 0 {
		q := new(big.Int)
		q.QuoRem(c, ten, rem)
		if rem.Sign() != 0 {
			break
		}
		c = q
		scale--
	}
	return &Decimal{coeff: c, scale: scale}
}

// decimalDigitCount menghitung jumlah digit signifikan koefisien.
func decimalDigitCount(d *Decimal) int {
	if d == nil || d.coeff == nil || d.coeff.Sign() == 0 {
		return 0
	}
	return len(new(big.Int).Abs(d.coeff).String())
}

// validateRepresentable memastikan nilai dapat di-encode tanpa melebihi
// batas digit koefisien.
func (d *Decimal) validateRepresentable() error {
	if d == nil || d.coeff == nil {
		return errs.New("IC3010", "nilai numerik nil", nil)
	}
	if d.scale < 0 || d.scale > maxDecimalScale || decimalDigitCount(d) > maxDecimalDigits {
		return errs.New("IC3011", "numerik di luar batas representasi", nil)
	}
	return nil
}

func pow10(n int) *big.Int {
	if n <= 0 {
		return big.NewInt(1)
	}
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}

// ParseDecimal mem-parse literal desimal/ilmiah menjadi Decimal.
func ParseDecimal(src string) (*Decimal, error) {
	s := strings.TrimSpace(src)
	if s == "" {
		return nil, errs.New("IC3010", "numerik kosong", nil)
	}
	neg := false
	switch s[0] {
	case '+':
		s = s[1:]
	case '-':
		neg = true
		s = s[1:]
	}
	if s == "" {
		return nil, errs.New("IC3010", "numerik tidak valid", nil)
	}
	exp := int64(0)
	if idx := strings.IndexAny(s, "eE"); idx >= 0 {
		expPart := s[idx+1:]
		if expPart == "" {
			return nil, errs.New("IC3010", "eksponen numerik kosong", nil)
		}
		var err error
		exp, err = strconv.ParseInt(expPart, 10, 64)
		if err != nil {
			return nil, errs.New("IC3011", "eksponen numerik di luar rentang", err)
		}
		s = s[:idx]
	}
	intPart, fracPart := s, ""
	if idx := strings.IndexByte(s, '.'); idx >= 0 {
		if strings.IndexByte(s[idx+1:], '.') >= 0 {
			return nil, errs.New("IC3010", "numerik memiliki lebih dari satu titik desimal", nil)
		}
		intPart, fracPart = s[:idx], s[idx+1:]
	}
	if intPart == "" && fracPart == "" {
		return nil, errs.New("IC3010", "numerik tidak valid", nil)
	}
	digits := intPart + fracPart
	if len(digits) == 0 {
		return nil, errs.New("IC3010", "numerik tidak valid", nil)
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return nil, errs.New("IC3010", "numerik tidak valid: "+src, nil)
		}
	}
	if len(digits) > maxDecimalDigits {
		return nil, errs.New("IC3011", "numerik terlalu panjang", nil)
	}
	scale64 := int64(len(fracPart)) - exp
	if scale64 > maxDecimalScale || scale64 < -maxDecimalScale {
		return nil, errs.New("IC3011", "skala numerik di luar rentang", nil)
	}
	coeff, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		return nil, errs.New("IC3010", "numerik tidak valid: "+src, nil)
	}
	if neg {
		coeff.Neg(coeff)
	}
	if scale64 < 0 {
		if int64(len(digits))+(-scale64) > maxDecimalDigits {
			return nil, errs.New("IC3011", "numerik terlalu panjang", nil)
		}
		coeff.Mul(coeff, pow10(int(-scale64)))
		scale64 = 0
	}
	return newDecimal(coeff, int32(scale64)), nil
}

// Clone menyalin Decimal.
func (d *Decimal) Clone() *Decimal {
	if d == nil {
		return nil
	}
	return &Decimal{coeff: new(big.Int).Set(d.coeff), scale: d.scale}
}

// String format desimal kanonik.
func (d *Decimal) String() string {
	if d == nil || d.coeff == nil {
		return ""
	}
	abs := new(big.Int).Abs(d.coeff)
	digits := abs.String()
	scale := int(d.scale)
	if scale > 0 {
		if len(digits) <= scale {
			digits = strings.Repeat("0", scale-len(digits)+1) + digits
		}
		digits = digits[:len(digits)-scale] + "." + digits[len(digits)-scale:]
	}
	if d.coeff.Sign() < 0 {
		return "-" + digits
	}
	return digits
}

// Sign mengembalikan -1, 0, atau +1.
func (d *Decimal) Sign() int {
	if d == nil || d.coeff == nil {
		return 0
	}
	return d.coeff.Sign()
}

// Neg mengembalikan negasi.
func (d *Decimal) Neg() *Decimal {
	if d == nil {
		return nil
	}
	return newDecimal(new(big.Int).Neg(d.coeff), d.scale)
}

func alignDecimals(a, b *Decimal) (*big.Int, *big.Int, int32) {
	ac := new(big.Int).Set(a.coeff)
	bc := new(big.Int).Set(b.coeff)
	scale := a.scale
	if b.scale > scale {
		ac.Mul(ac, pow10(int(b.scale-a.scale)))
		scale = b.scale
	} else if a.scale > b.scale {
		bc.Mul(bc, pow10(int(a.scale-b.scale)))
	}
	return ac, bc, scale
}

// Cmp membandingkan dua desimal.
func (d *Decimal) Cmp(other *Decimal) int {
	if d == nil || other == nil {
		if d == other {
			return 0
		}
		if d == nil {
			return -1
		}
		return 1
	}
	ac, bc, _ := alignDecimals(d, other)
	return ac.Cmp(bc)
}

// Add menjumlahkan dua desimal.
func (d *Decimal) Add(other *Decimal) *Decimal {
	ac, bc, scale := alignDecimals(d, other)
	return newDecimal(ac.Add(ac, bc), scale)
}

// Sub mengurangkan other dari d.
func (d *Decimal) Sub(other *Decimal) *Decimal {
	ac, bc, scale := alignDecimals(d, other)
	return newDecimal(ac.Sub(ac, bc), scale)
}

// Mul mengalikan dua desimal.
func (d *Decimal) Mul(other *Decimal) *Decimal {
	if d == nil || other == nil {
		return nil
	}
	scale := int64(d.scale) + int64(other.scale)
	prod := new(big.Int).Mul(d.coeff, other.coeff)
	if scale > maxDecimalScale {
		// Bulatkan ke skala maksimum yang dapat direpresentasikan.
		factor := pow10(int(scale - maxDecimalScale))
		q, r := new(big.Int).QuoRem(prod, factor, new(big.Int))
		absR := new(big.Int).Abs(r)
		absR.Lsh(absR, 1)
		if absR.Cmp(factor) >= 0 {
			if prod.Sign() < 0 {
				q.Sub(q, big.NewInt(1))
			} else {
				q.Add(q, big.NewInt(1))
			}
		}
		return newDecimal(q, maxDecimalScale)
	}
	return newDecimal(prod, int32(scale))
}

// Div membagi d dengan other. Hasil dibulatkan setengah menjauhi nol
// hingga 18 digit pecahan lalu dikanonikalkan.
func (d *Decimal) Div(other *Decimal) (*Decimal, error) {
	if other == nil || other.Sign() == 0 {
		return nil, errs.New("IC3009", "pembagian dengan nol", nil)
	}
	ac, bc, baseScale := alignDecimals(d, other)
	target := int32(18)
	if baseScale > target {
		target = baseScale
	}
	if target > maxDecimalScale {
		target = maxDecimalScale
	}
	num := new(big.Int).Mul(ac, pow10(int(target)))
	q, r := new(big.Int).QuoRem(num, bc, new(big.Int))
	// Pembulatan half-away-from-zero untuk sisa.
	absR := new(big.Int).Abs(r)
	absR.Lsh(absR, 1)
	absBC := new(big.Int).Abs(bc)
	if absR.Cmp(absBC) >= 0 {
		if (num.Sign() < 0) != (bc.Sign() < 0) {
			q.Sub(q, big.NewInt(1))
		} else {
			q.Add(q, big.NewInt(1))
		}
	}
	return newDecimal(q, target), nil
}

// Mod menghitung sisa pembagian dengan skala yang diselaraskan.
func (d *Decimal) Mod(other *Decimal) (*Decimal, error) {
	if other == nil || other.Sign() == 0 {
		return nil, errs.New("IC3009", "modulo dengan nol", nil)
	}
	ac, bc, scale := alignDecimals(d, other)
	return newDecimal(new(big.Int).Rem(ac, bc), scale), nil
}

// Rescale membulatkan nilai ke skala target. Pembulatan setengah menjauhi
// nol. Hasil tetap dikanonikalkan.
func (d *Decimal) Rescale(scale int32) *Decimal {
	if d == nil {
		return nil
	}
	if scale < 0 {
		scale = 0
	}
	if scale > maxDecimalScale {
		scale = maxDecimalScale
	}
	if scale >= d.scale {
		c := new(big.Int).Mul(d.coeff, pow10(int(scale-d.scale)))
		return newDecimal(c, scale)
	}
	factor := pow10(int(d.scale - scale))
	q, r := new(big.Int).QuoRem(d.coeff, factor, new(big.Int))
	absR := new(big.Int).Abs(r)
	absR.Lsh(absR, 1)
	if absR.Cmp(factor) >= 0 {
		if d.coeff.Sign() < 0 {
			q.Sub(q, big.NewInt(1))
		} else {
			q.Add(q, big.NewInt(1))
		}
	}
	return newDecimal(q, scale)
}

// Int64 mengembalikan nilai bulat bila dapat direpresentasikan int64.
func (d *Decimal) Int64() (int64, error) {
	if d == nil {
		return 0, errs.New("IC3010", "numerik kosong", nil)
	}
	r := d.Rescale(0)
	if !r.coeff.IsInt64() {
		return 0, errs.New("IC3011", "numerik di luar rentang INT", nil)
	}
	return r.coeff.Int64(), nil
}

// CheckPrecision memastikan nilai muat dalam NUMERIC(p,s).
func (d *Decimal) CheckPrecision(precision, scale int) error {
	if precision <= 0 {
		return nil
	}
	r := d.Rescale(int32(scale))
	abs := new(big.Int).Abs(r.coeff)
	digits := len(abs.String())
	if abs.Sign() == 0 {
		digits = 0
	}
	if digits-int(r.scale) > precision-scale {
		return errs.New("IC3011", "numerik melebihi presisi kolom", nil)
	}
	return nil
}

// ParseInt mem-parse integer bertanda dalam basis 10.
func ParseInt(src string) (int64, error) {
	s := strings.TrimSpace(src)
	if s == "" {
		return 0, errs.New("IC3010", "integer kosong", nil)
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return 0, errs.New("IC3011", "integer di luar rentang", err)
		}
		return 0, errs.New("IC3010", "integer tidak valid: "+src, err)
	}
	return v, nil
}

// ParseBool mem-parse literal boolean.
func ParseBool(src string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(src)) {
	case "true", "t", "yes", "y", "on", "1":
		return true, nil
	case "false", "f", "no", "n", "off", "0":
		return false, nil
	default:
		return false, errs.New("IC3010", "boolean tidak valid: "+src, nil)
	}
}

var timestampLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02T15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02",
}

// ParseTimestamp mem-parse teks timestamp menjadi mikrodetik Unix UTC.
func ParseTimestamp(src string) (int64, error) {
	s := strings.TrimSpace(src)
	if s == "" {
		return 0, errs.New("IC3010", "timestamp kosong", nil)
	}
	for _, layout := range timestampLayouts {
		t, err := time.Parse(layout, s)
		if err == nil {
			return t.UTC().UnixMicro(), nil
		}
	}
	return 0, errs.New("IC3010", "timestamp tidak valid: "+src, nil)
}

// FormatTimestamp memformat mikrodetik UTC menjadi teks timestamp.
func FormatTimestamp(us int64) string {
	return time.UnixMicro(us).UTC().Format("2006-01-02 15:04:05.999999")
}

// ParseUUID mem-parse UUID 32 digit heksadesimal (dengan/tanpa tanda hubung).
func ParseUUID(src string) ([16]byte, error) {
	var out [16]byte
	s := strings.TrimSpace(src)
	clean := strings.ReplaceAll(s, "-", "")
	if len(clean) != 32 {
		return out, errs.New("IC3010", "UUID tidak valid: "+src, nil)
	}
	if len(s) != 32 && len(s) != 36 {
		return out, errs.New("IC3010", "UUID tidak valid: "+src, nil)
	}
	if _, err := hex.Decode(out[:], []byte(clean)); err != nil {
		return out, errs.New("IC3010", "UUID tidak valid: "+src, err)
	}
	return out, nil
}

// FormatUUID memformat UUID kanonik huruf kecil.
func FormatUUID(u [16]byte) string {
	var b [36]byte
	hex.Encode(b[0:8], u[0:4])
	b[8] = '-'
	hex.Encode(b[9:13], u[4:6])
	b[13] = '-'
	hex.Encode(b[14:18], u[6:8])
	b[18] = '-'
	hex.Encode(b[19:23], u[8:10])
	b[23] = '-'
	hex.Encode(b[24:36], u[10:16])
	return string(b[:])
}

// ParseBytes mem-parse literal BYTEA (format heksadesimal PostgreSQL \x...).
func ParseBytes(src string) ([]byte, error) {
	if strings.HasPrefix(src, `\x`) || strings.HasPrefix(src, `\X`) {
		data, err := hex.DecodeString(src[2:])
		if err != nil {
			return nil, errs.New("IC3010", "bytea heksadesimal tidak valid", err)
		}
		return data, nil
	}
	return []byte(src), nil
}

// CompareValues membandingkan dua nilai bertipe sama; NULL dianggap lebih
// kecil dari nilai non-NULL (urutan kunci memakai NULLS FIRST).
func CompareValues(a, b Value) (int, error) {
	if a.Kind == ValueNull || b.Kind == ValueNull {
		if a.Kind == b.Kind {
			return 0, nil
		}
		if a.Kind == ValueNull {
			return -1, nil
		}
		return 1, nil
	}
	if a.Kind != b.Kind {
		return 0, errs.New("IC3010", fmt.Sprintf("tidak dapat membandingkan %s dengan %s", a.Kind, b.Kind), nil)
	}
	switch a.Kind {
	case ValueInt, ValueTimestamp:
		switch {
		case a.Int < b.Int:
			return -1, nil
		case a.Int > b.Int:
			return 1, nil
		default:
			return 0, nil
		}
	case ValueBool:
		if a.Bool == b.Bool {
			return 0, nil
		}
		if !a.Bool {
			return -1, nil
		}
		return 1, nil
	case ValueText:
		return strings.Compare(a.Text, b.Text), nil
	case ValueBytes:
		return bytes.Compare(a.Raw, b.Raw), nil
	case ValueNumeric:
		if a.Num == nil || b.Num == nil {
			return 0, errs.New("IC3010", "nilai numerik nil", nil)
		}
		return a.Num.Cmp(b.Num), nil
	case ValueUUID:
		return bytes.Compare(a.UUID[:], b.UUID[:]), nil
	default:
		return 0, errs.New("IC3001", "jenis nilai tidak dikenal", nil)
	}
}

// CastValue mengonversi nilai ke tipe kolom target. NULL tetap NULL.
func CastValue(v Value, ct ColumnType) (Value, error) {
	if v.Kind == ValueNull {
		return NullValue(), nil
	}
	var (
		out Value
		err error
	)
	switch ct.Kind {
	case DataInt:
		out, err = castToInt(v)
	case DataBool:
		out, err = castToBool(v)
	case DataText:
		out, err = castToText(v)
		if err == nil && ct.Length > 0 && utf8.RuneCountInString(out.Text) > ct.Length {
			return Value{}, errs.New("IC3011", "teks melebihi panjang kolom", nil)
		}
	case DataBytes:
		out, err = castToBytes(v)
		if err == nil && ct.Length > 0 && len(out.Raw) > ct.Length {
			return Value{}, errs.New("IC3011", "bytea melebihi panjang kolom", nil)
		}
	case DataTimestamp:
		out, err = castToTimestamp(v)
	case DataNumeric:
		out, err = castToNumeric(v)
		if err == nil && ct.Precision > 0 {
			out.Num = out.Num.Rescale(int32(ct.Scale))
			if err := out.Num.CheckPrecision(ct.Precision, ct.Scale); err != nil {
				return Value{}, err
			}
		}
	case DataUUID:
		out, err = castToUUID(v)
	default:
		return Value{}, errs.New("IC3012", "tipe data target belum didukung", nil)
	}
	if err != nil {
		return Value{}, err
	}
	return out, nil
}

func castToInt(v Value) (Value, error) {
	switch v.Kind {
	case ValueInt:
		return v, nil
	case ValueBool:
		if v.Bool {
			return NewIntValue(1), nil
		}
		return NewIntValue(0), nil
	case ValueText:
		n, err := ParseInt(v.Text)
		if err != nil {
			return Value{}, err
		}
		return NewIntValue(n), nil
	case ValueNumeric:
		n, err := v.Num.Int64()
		if err != nil {
			return Value{}, err
		}
		return NewIntValue(n), nil
	default:
		return Value{}, errs.New("IC3010", "tidak dapat mengonversi "+v.Kind.String()+" ke INT", nil)
	}
}

func castToBool(v Value) (Value, error) {
	switch v.Kind {
	case ValueBool:
		return v, nil
	case ValueInt:
		return NewBoolValue(v.Int != 0), nil
	case ValueText:
		b, err := ParseBool(v.Text)
		if err != nil {
			return Value{}, err
		}
		return NewBoolValue(b), nil
	default:
		return Value{}, errs.New("IC3010", "tidak dapat mengonversi "+v.Kind.String()+" ke BOOL", nil)
	}
}

func castToText(v Value) (Value, error) {
	switch v.Kind {
	case ValueText:
		return v, nil
	case ValueInt:
		return NewTextValue(strconv.FormatInt(v.Int, 10)), nil
	case ValueBool:
		if v.Bool {
			return NewTextValue("true"), nil
		}
		return NewTextValue("false"), nil
	case ValueBytes:
		return NewTextValue(`\x` + hex.EncodeToString(v.Raw)), nil
	case ValueTimestamp:
		return NewTextValue(FormatTimestamp(v.Int)), nil
	case ValueNumeric:
		if v.Num == nil {
			return Value{}, errs.New("IC3010", "nilai numerik nil", nil)
		}
		return NewTextValue(v.Num.String()), nil
	case ValueUUID:
		return NewTextValue(FormatUUID(v.UUID)), nil
	default:
		return Value{}, errs.New("IC3010", "tidak dapat mengonversi "+v.Kind.String()+" ke TEXT", nil)
	}
}

func castToBytes(v Value) (Value, error) {
	switch v.Kind {
	case ValueBytes:
		return v.Clone(), nil
	case ValueText:
		return NewBytesValue([]byte(v.Text)), nil
	default:
		return Value{}, errs.New("IC3010", "tidak dapat mengonversi "+v.Kind.String()+" ke BYTEA", nil)
	}
}

func castToTimestamp(v Value) (Value, error) {
	switch v.Kind {
	case ValueTimestamp:
		return v, nil
	case ValueText:
		us, err := ParseTimestamp(v.Text)
		if err != nil {
			return Value{}, err
		}
		return NewTimestampValue(us), nil
	default:
		return Value{}, errs.New("IC3010", "tidak dapat mengonversi "+v.Kind.String()+" ke TIMESTAMP", nil)
	}
}

func castToNumeric(v Value) (Value, error) {
	switch v.Kind {
	case ValueNumeric:
		return v.Clone(), nil
	case ValueInt:
		return NewNumericValue(newDecimal(big.NewInt(v.Int), 0)), nil
	case ValueText:
		d, err := ParseDecimal(v.Text)
		if err != nil {
			return Value{}, err
		}
		return NewNumericValue(d), nil
	default:
		return Value{}, errs.New("IC3010", "tidak dapat mengonversi "+v.Kind.String()+" ke NUMERIC", nil)
	}
}

func castToUUID(v Value) (Value, error) {
	switch v.Kind {
	case ValueUUID:
		return v, nil
	case ValueText:
		u, err := ParseUUID(v.Text)
		if err != nil {
			return Value{}, err
		}
		return NewUUIDValue(u), nil
	default:
		return Value{}, errs.New("IC3010", "tidak dapat mengonversi "+v.Kind.String()+" ke UUID", nil)
	}
}
