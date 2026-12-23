package sql

import (
	"encoding/binary"
	"math/big"

	"github.com/Olyssara/IcoriaDB/internal/codec"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// rowFormatVersion versi format payload baris di KV.
const rowFormatVersion = 1

// EncodeRow menyandikan nilai-nilai kolom sesuai urutan skema tabel ke
// payload baris berversi. Nilai harus sudah bertipe sesuai kolom; NULL
// diizinkan di sini dan ditegakkan oleh lapisan constraint.
func EncodeRow(cols []Column, vals []Value) ([]byte, error) {
	if len(vals) != len(cols) {
		return nil, errs.New("IC3010", "jumlah nilai tidak sama dengan jumlah kolom", nil)
	}
	types := make([]ColumnType, len(cols))
	for i, col := range cols {
		ct, err := columnType(col)
		if err != nil {
			return nil, err
		}
		types[i] = ct
	}
	out := make([]byte, 0, 1+len(cols)*8)
	out = append(out, rowFormatVersion)
	out = binary.AppendUvarint(out, uint64(len(cols)))
	nullBytes := (len(cols) + 7) / 8
	bitmapPos := len(out)
	out = append(out, make([]byte, nullBytes)...)
	for i, v := range vals {
		if v.Kind == ValueNull {
			out[bitmapPos+i/8] |= 1 << (uint(i) % 8)
			continue
		}
		want, ok := kindForDataType(types[i].Kind)
		if !ok {
			return nil, errs.New("IC3012", "tipe kolom belum didukung", nil)
		}
		if v.Kind != want {
			return nil, errs.New("IC3010", "tipe nilai tidak cocok dengan kolom "+cols[i].Name, nil)
		}
		var err error
		out, err = appendRowValue(out, types[i].Kind, v)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func appendRowValue(dst []byte, dt DataType, v Value) ([]byte, error) {
	switch dt {
	case DataInt, DataTimestamp:
		return binary.LittleEndian.AppendUint64(dst, uint64(v.Int)), nil
	case DataBool:
		if v.Bool {
			return append(dst, 1), nil
		}
		return append(dst, 0), nil
	case DataText:
		dst = binary.AppendUvarint(dst, uint64(len(v.Text)))
		return append(dst, v.Text...), nil
	case DataBytes:
		dst = binary.AppendUvarint(dst, uint64(len(v.Raw)))
		return append(dst, v.Raw...), nil
	case DataUUID:
		return append(dst, v.UUID[:]...), nil
	case DataNumeric:
		if err := v.Num.validateRepresentable(); err != nil {
			return nil, err
		}
		var sign byte
		coeff := new(big.Int).Set(v.Num.coeff)
		switch coeff.Sign() {
		case -1:
			sign = 0
			coeff.Neg(coeff)
		case 0:
			sign = 1
		default:
			sign = 2
		}
		dst = append(dst, sign)
		dst = binary.AppendUvarint(dst, uint64(v.Num.scale))
		digits := coeff.String()
		dst = binary.AppendUvarint(dst, uint64(len(digits)))
		return append(dst, digits...), nil
	default:
		return nil, errs.New("IC3012", "tipe kolom belum didukung", nil)
	}
}

// DecodeRow men-decode payload baris sesuai skema kolom.
func DecodeRow(cols []Column, data []byte) ([]Value, error) {
	if len(data) == 0 {
		return nil, errs.New("IC1003", "baris kosong", nil)
	}
	if data[0] > rowFormatVersion {
		return nil, errs.New("IC1006", "baris dibuat versi format lebih baru", nil)
	}
	if data[0] != rowFormatVersion {
		return nil, errs.New("IC1003", "versi format baris tidak dikenal", nil)
	}
	rest := data[1:]
	n, rest, err := readUvarint(rest)
	if err != nil {
		return nil, err
	}
	if n != uint64(len(cols)) {
		return nil, errs.New("IC1003", "jumlah kolom baris tidak cocok dengan skema", nil)
	}
	nullBytes := (len(cols) + 7) / 8
	if len(rest) < nullBytes {
		return nil, errs.New("IC1003", "bitmap NULL baris terpotong", nil)
	}
	bitmap := rest[:nullBytes]
	rest = rest[nullBytes:]
	for i := len(cols); i < nullBytes*8; i++ {
		if bitmap[i/8]&(1<<(uint(i)%8)) != 0 {
			return nil, errs.New("IC1003", "bit NULL baris tidak kanonik", nil)
		}
	}
	types := make([]ColumnType, len(cols))
	for i, col := range cols {
		ct, err := columnType(col)
		if err != nil {
			return nil, err
		}
		types[i] = ct
	}
	out := make([]Value, len(cols))
	for i := range cols {
		if bitmap[i/8]&(1<<(uint(i)%8)) != 0 {
			out[i] = NullValue()
			continue
		}
		v, next, err := decodeRowValue(types[i].Kind, rest)
		if err != nil {
			return nil, err
		}
		out[i] = v
		rest = next
	}
	if len(rest) != 0 {
		return nil, errs.New("IC1003", "byte sisa pada baris", nil)
	}
	return out, nil
}

func readUvarint(b []byte) (uint64, []byte, error) {
	v, n := binary.Uvarint(b)
	if n <= 0 {
		return 0, nil, errs.New("IC1003", "varint rusak", nil)
	}
	return v, b[n:], nil
}

func decodeRowValue(dt DataType, b []byte) (Value, []byte, error) {
	switch dt {
	case DataInt:
		if len(b) < 8 {
			return Value{}, nil, errs.New("IC1003", "nilai INT terpotong", nil)
		}
		return NewIntValue(int64(binary.LittleEndian.Uint64(b[:8]))), b[8:], nil
	case DataTimestamp:
		if len(b) < 8 {
			return Value{}, nil, errs.New("IC1003", "nilai TIMESTAMP terpotong", nil)
		}
		return NewTimestampValue(int64(binary.LittleEndian.Uint64(b[:8]))), b[8:], nil
	case DataBool:
		if len(b) < 1 || b[0] > 1 {
			return Value{}, nil, errs.New("IC1003", "nilai BOOL tidak valid", nil)
		}
		return NewBoolValue(b[0] == 1), b[1:], nil
	case DataText:
		n, rest, err := readUvarint(b)
		if err != nil {
			return Value{}, nil, err
		}
		if n > uint64(len(rest)) {
			return Value{}, nil, errs.New("IC1003", "nilai TEXT terpotong", nil)
		}
		return NewTextValue(string(rest[:n])), rest[n:], nil
	case DataBytes:
		n, rest, err := readUvarint(b)
		if err != nil {
			return Value{}, nil, err
		}
		if n > uint64(len(rest)) {
			return Value{}, nil, errs.New("IC1003", "nilai BYTEA terpotong", nil)
		}
		return NewBytesValue(rest[:n]), rest[n:], nil
	case DataUUID:
		if len(b) < 16 {
			return Value{}, nil, errs.New("IC1003", "nilai UUID terpotong", nil)
		}
		var u [16]byte
		copy(u[:], b[:16])
		return NewUUIDValue(u), b[16:], nil
	case DataNumeric:
		return decodeRowNumeric(b)
	default:
		return Value{}, nil, errs.New("IC3012", "tipe kolom belum didukung", nil)
	}
}

func decodeRowNumeric(b []byte) (Value, []byte, error) {
	if len(b) < 1 {
		return Value{}, nil, errs.New("IC1003", "nilai NUMERIC terpotong", nil)
	}
	sign := b[0]
	if sign > 2 {
		return Value{}, nil, errs.New("IC1003", "tanda NUMERIC tidak valid", nil)
	}
	rest := b[1:]
	scale, rest, err := readUvarint(rest)
	if err != nil {
		return Value{}, nil, err
	}
	if scale > maxDecimalScale {
		return Value{}, nil, errs.New("IC1003", "skala NUMERIC di luar batas", nil)
	}
	n, rest, err := readUvarint(rest)
	if err != nil {
		return Value{}, nil, err
	}
	if n == 0 || n > maxDecimalDigits || n > uint64(len(rest)) {
		return Value{}, nil, errs.New("IC1003", "digit NUMERIC tidak valid", nil)
	}
	digits := rest[:n]
	rest = rest[n:]
	for _, c := range digits {
		if c < '0' || c > '9' {
			return Value{}, nil, errs.New("IC1003", "digit NUMERIC tidak valid", nil)
		}
	}
	if sign == 1 && (string(digits) != "0" || scale != 0) {
		return Value{}, nil, errs.New("IC1003", "representasi nol NUMERIC tidak kanonik", nil)
	}
	coeff, ok := new(big.Int).SetString(string(digits), 10)
	if !ok {
		return Value{}, nil, errs.New("IC1003", "digit NUMERIC tidak valid", nil)
	}
	if sign == 0 {
		if coeff.Sign() == 0 {
			return Value{}, nil, errs.New("IC1003", "tanda negatif untuk nol NUMERIC", nil)
		}
		coeff.Neg(coeff)
	}
	return NewNumericValue(newDecimal(coeff, int32(scale))), rest, nil
}

// EncodeKeyTuple menyandikan tuple nilai kunci yang memcomparable. Urutan
// bytewise sama dengan urutan nilai SQL (NULL paling kecil).
func EncodeKeyTuple(cols []Column, vals []Value) ([]byte, error) {
	if len(vals) != len(cols) {
		return nil, errs.New("IC3010", "jumlah nilai kunci tidak sama dengan kolom", nil)
	}
	out := make([]byte, 0, len(cols)*9)
	for i, col := range cols {
		ct, err := columnType(col)
		if err != nil {
			return nil, err
		}
		out, err = appendKeyValue(out, ct.Kind, vals[i])
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func appendKeyValue(dst []byte, dt DataType, v Value) ([]byte, error) {
	if v.Kind == ValueNull {
		return append(dst, 0x00), nil
	}
	want, ok := kindForDataType(dt)
	if !ok {
		return nil, errs.New("IC3012", "tipe kunci belum didukung", nil)
	}
	if v.Kind != want {
		return nil, errs.New("IC3010", "tipe nilai kunci tidak cocok", nil)
	}
	dst = append(dst, 0x01)
	switch dt {
	case DataInt, DataTimestamp:
		return codec.AppendInt(dst, v.Int), nil
	case DataBool:
		return codec.AppendBool(dst, v.Bool), nil
	case DataText:
		return codec.AppendBytes(dst, []byte(v.Text)), nil
	case DataBytes:
		return codec.AppendBytes(dst, v.Raw), nil
	case DataUUID:
		return append(dst, v.UUID[:]...), nil
	case DataNumeric:
		if err := v.Num.validateRepresentable(); err != nil {
			return nil, err
		}
		return appendNumericKey(dst, v.Num), nil
	default:
		return nil, errs.New("IC3012", "tipe kunci belum didukung", nil)
	}
}

func appendNumericKey(dst []byte, d *Decimal) []byte {
	switch d.Sign() {
	case -1:
		dst = append(dst, 0x01)
		mag := numericMagnitude(d)
		for i := range mag {
			mag[i] ^= 0xFF
		}
		return append(dst, mag...)
	case 0:
		return append(dst, 0x02)
	default:
		dst = append(dst, 0x03)
		return append(dst, numericMagnitude(d)...)
	}
}

func numericMagnitude(d *Decimal) []byte {
	abs := new(big.Int).Abs(d.coeff)
	digits := abs.String()
	exp := int64(len(digits)) - 1 - int64(d.scale)
	out := make([]byte, 0, 8+len(digits)+1)
	out = codec.AppendInt(out, exp)
	out = append(out, digits...)
	return append(out, 0x00)
}

// DecodeKeyTuple men-decode tuple kunci sesuai tipe kolom; mengembalikan
// nilai dan sisa byte.
func DecodeKeyTuple(cols []Column, b []byte) ([]Value, []byte, error) {
	out := make([]Value, len(cols))
	rest := b
	for i, col := range cols {
		ct, err := columnType(col)
		if err != nil {
			return nil, nil, err
		}
		v, next, err := decodeKeyValue(ct.Kind, rest)
		if err != nil {
			return nil, nil, err
		}
		out[i] = v
		rest = next
	}
	return out, rest, nil
}

func decodeKeyValue(dt DataType, b []byte) (Value, []byte, error) {
	if len(b) == 0 {
		return Value{}, nil, errs.New("IC1003", "kunci terpotong", nil)
	}
	switch b[0] {
	case 0x00:
		return NullValue(), b[1:], nil
	case 0x01:
		rest := b[1:]
		switch dt {
		case DataInt:
			v, r, err := codec.DecodeInt(rest)
			if err != nil {
				return Value{}, nil, errs.New("IC1003", "kunci INT rusak", err)
			}
			return NewIntValue(v), r, nil
		case DataTimestamp:
			v, r, err := codec.DecodeInt(rest)
			if err != nil {
				return Value{}, nil, errs.New("IC1003", "kunci TIMESTAMP rusak", err)
			}
			return NewTimestampValue(v), r, nil
		case DataBool:
			v, r, err := codec.DecodeBool(rest)
			if err != nil {
				return Value{}, nil, errs.New("IC1003", "kunci BOOL rusak", err)
			}
			return NewBoolValue(v), r, nil
		case DataText:
			raw, r, err := codec.DecodeBytes(rest)
			if err != nil {
				return Value{}, nil, errs.New("IC1003", "kunci TEXT rusak", err)
			}
			return NewTextValue(string(raw)), r, nil
		case DataBytes:
			raw, r, err := codec.DecodeBytes(rest)
			if err != nil {
				return Value{}, nil, errs.New("IC1003", "kunci BYTEA rusak", err)
			}
			return NewBytesValue(raw), r, nil
		case DataUUID:
			if len(rest) < 16 {
				return Value{}, nil, errs.New("IC1003", "kunci UUID terpotong", nil)
			}
			var u [16]byte
			copy(u[:], rest[:16])
			return NewUUIDValue(u), rest[16:], nil
		case DataNumeric:
			return decodeNumericKey(rest)
		default:
			return Value{}, nil, errs.New("IC3012", "tipe kunci belum didukung", nil)
		}
	default:
		return Value{}, nil, errs.New("IC1003", "tag NULL kunci tidak valid", nil)
	}
}

func decodeNumericKey(b []byte) (Value, []byte, error) {
	if len(b) < 1 {
		return Value{}, nil, errs.New("IC1003", "kunci NUMERIC terpotong", nil)
	}
	tag := b[0]
	rest := b[1:]
	switch tag {
	case 0x02:
		return NewNumericValue(newDecimal(big.NewInt(0), 0)), rest, nil
	case 0x01, 0x03:
	default:
		return Value{}, nil, errs.New("IC1003", "tag NUMERIC kunci tidak valid", nil)
	}
	if len(rest) < 8 {
		return Value{}, nil, errs.New("IC1003", "eksponen NUMERIC kunci terpotong", nil)
	}
	neg := tag == 0x01
	expBytes := append([]byte(nil), rest[:8]...)
	if neg {
		for i := range expBytes {
			expBytes[i] ^= 0xFF
		}
	}
	exp, remain, err := codec.DecodeInt(expBytes)
	if err != nil {
		return Value{}, nil, errs.New("IC1003", "eksponen NUMERIC kunci rusak", err)
	}
	_ = remain
	rest = rest[8:]
	terminator := byte(0x00)
	if neg {
		terminator = 0xFF
	}
	digitBytes := make([]byte, 0, 8)
	terminated := false
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c == terminator {
			rest = rest[i+1:]
			terminated = true
			break
		}
		if neg {
			c ^= 0xFF
		}
		if c < '0' || c > '9' {
			return Value{}, nil, errs.New("IC1003", "digit NUMERIC kunci tidak valid", nil)
		}
		digitBytes = append(digitBytes, c)
		if len(digitBytes) > maxDecimalDigits {
			return Value{}, nil, errs.New("IC1003", "digit NUMERIC kunci terlalu panjang", nil)
		}
	}
	if !terminated || len(digitBytes) == 0 {
		return Value{}, nil, errs.New("IC1003", "terminator NUMERIC kunci hilang", nil)
	}
	digits := string(digitBytes)
	if digits[0] == '0' {
		return Value{}, nil, errs.New("IC1003", "digit NUMERIC kunci tidak kanonik", nil)
	}
	scale64 := int64(len(digits)) - 1 - exp
	if scale64 > maxDecimalScale || scale64 < -maxDecimalScale {
		return Value{}, nil, errs.New("IC1003", "skala NUMERIC kunci di luar batas", nil)
	}
	coeff, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		return Value{}, nil, errs.New("IC1003", "digit NUMERIC kunci tidak valid", nil)
	}
	if neg {
		coeff.Neg(coeff)
	}
	if scale64 < 0 {
		if int64(len(digits))+(-scale64) > maxDecimalDigits {
			return Value{}, nil, errs.New("IC1003", "nilai NUMERIC kunci terlalu panjang", nil)
		}
		coeff.Mul(coeff, pow10(int(-scale64)))
		scale64 = 0
	}
	return NewNumericValue(newDecimal(coeff, int32(scale64))), rest, nil
}
