package pg

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/sql"
)

// OID tipe PostgreSQL yang dipetakan ke tipe SQL IcoriaDB.
const (
	OIDBool        uint32 = 16
	OIDBytea       uint32 = 17
	OIDInt8        uint32 = 20
	OIDInt2        uint32 = 21
	OIDInt4        uint32 = 23
	OIDText        uint32 = 25
	OIDFloat4      uint32 = 700
	OIDFloat8      uint32 = 701
	OIDVarchar     uint32 = 1043
	OIDBpchar      uint32 = 1042
	OIDTimestamp   uint32 = 1114
	OIDTimestamptz uint32 = 1184
	OIDNumeric     uint32 = 1700
	OIDUUID        uint32 = 2950
	OIDJSON        uint32 = 114
	OIDJSONB       uint32 = 3802
)

// pgEpochMicros adalah mikrodetik antara epoch Unix dan epoch PostgreSQL
// (2000-01-01 00:00:00 UTC).
const pgEpochMicros int64 = 946684800 * 1_000_000

type columnTypeInfo struct {
	oid    uint32
	size   int16
	typmod int32
}

func infoForColumnType(ct sql.ColumnType) columnTypeInfo {
	info := columnTypeInfo{oid: OIDText, size: -1, typmod: -1}
	switch ct.Kind {
	case sql.DataBool:
		info.oid, info.size = OIDBool, 1
	case sql.DataInt:
		info.oid, info.size = OIDInt8, 8
	case sql.DataText:
		if ct.Length > 0 {
			info.oid = OIDVarchar
			info.typmod = int32(ct.Length) + 4
		} else {
			info.oid = OIDText
		}
		info.size = -1
	case sql.DataBytes:
		info.oid, info.size = OIDBytea, -1
	case sql.DataTimestamp:
		info.oid, info.size = OIDTimestamp, 8
	case sql.DataNumeric:
		info.oid, info.size = OIDNumeric, -1
		if ct.Precision > 0 {
			info.typmod = int32((ct.Precision<<16)|ct.Scale) + 4
		}
	case sql.DataUUID:
		info.oid, info.size = OIDUUID, 16
	}
	return info
}

func columnTypeFromOID(oid uint32) (sql.ColumnType, bool) {
	switch oid {
	case OIDBool:
		return sql.ColumnType{Kind: sql.DataBool}, true
	case OIDBytea:
		return sql.ColumnType{Kind: sql.DataBytes}, true
	case OIDInt2, OIDInt4, OIDInt8, 26:
		return sql.ColumnType{Kind: sql.DataInt}, true
	case OIDText, OIDVarchar, OIDBpchar, OIDJSON, OIDJSONB:
		return sql.ColumnType{Kind: sql.DataText}, true
	case OIDFloat4, OIDFloat8, OIDNumeric:
		return sql.ColumnType{Kind: sql.DataNumeric}, true
	case OIDTimestamp, OIDTimestamptz:
		return sql.ColumnType{Kind: sql.DataTimestamp}, true
	case OIDUUID:
		return sql.ColumnType{Kind: sql.DataUUID}, true
	default:
		return sql.ColumnType{}, false
	}
}

func columnTypeForValue(v sql.Value) sql.ColumnType {
	switch v.Kind {
	case sql.ValueBool:
		return sql.ColumnType{Kind: sql.DataBool}
	case sql.ValueInt:
		return sql.ColumnType{Kind: sql.DataInt}
	case sql.ValueText:
		return sql.ColumnType{Kind: sql.DataText}
	case sql.ValueBytes:
		return sql.ColumnType{Kind: sql.DataBytes}
	case sql.ValueTimestamp:
		return sql.ColumnType{Kind: sql.DataTimestamp}
	case sql.ValueNumeric:
		return sql.ColumnType{Kind: sql.DataNumeric}
	case sql.ValueUUID:
		return sql.ColumnType{Kind: sql.DataUUID}
	default:
		return sql.ColumnType{}
	}
}

func decodeBindParam(oid uint32, ct sql.ColumnType, format int16, raw []byte, null bool) (sql.Value, error) {
	if null {
		return sql.NullValue(), nil
	}
	if ct.Kind == sql.DataTypeUnknown {
		if mapped, ok := columnTypeFromOID(oid); ok {
			ct = mapped
		} else {
			ct = sql.ColumnType{Kind: sql.DataText}
		}
	}
	if format == 1 {
		return decodeBinaryParam(oid, ct, raw)
	}
	return decodeTextParam(ct, raw)
}

func decodeTextParam(ct sql.ColumnType, raw []byte) (sql.Value, error) {
	if !utf8.Valid(raw) {
		return sql.Value{}, errs.New("IC3010", "parameter bukan UTF-8 valid", nil)
	}
	s := string(raw)
	switch ct.Kind {
	case sql.DataBool:
		b, err := sql.ParseBool(s)
		if err != nil {
			return sql.Value{}, err
		}
		return sql.NewBoolValue(b), nil
	case sql.DataInt:
		n, err := sql.ParseInt(s)
		if err != nil {
			return sql.Value{}, err
		}
		return sql.NewIntValue(n), nil
	case sql.DataText:
		return sql.NewTextValue(s), nil
	case sql.DataBytes:
		data, err := sql.ParseBytes(s)
		if err != nil {
			return sql.Value{}, err
		}
		return sql.NewBytesValue(data), nil
	case sql.DataTimestamp:
		us, err := sql.ParseTimestamp(s)
		if err != nil {
			return sql.Value{}, err
		}
		return sql.NewTimestampValue(us), nil
	case sql.DataNumeric:
		d, err := sql.ParseDecimal(s)
		if err != nil {
			return sql.Value{}, err
		}
		return sql.NewNumericValue(d), nil
	case sql.DataUUID:
		u, err := sql.ParseUUID(s)
		if err != nil {
			return sql.Value{}, err
		}
		return sql.NewUUIDValue(u), nil
	default:
		return sql.Value{}, errs.New("IC3012", "tipe parameter belum didukung", nil)
	}
}

func decodeBinaryParam(oid uint32, ct sql.ColumnType, raw []byte) (sql.Value, error) {
	switch ct.Kind {
	case sql.DataBool:
		if len(raw) != 1 || (raw[0] != 0 && raw[0] != 1) {
			return sql.Value{}, errs.New("IC3010", "boolean biner tidak valid", nil)
		}
		return sql.NewBoolValue(raw[0] == 1), nil
	case sql.DataInt:
		width := 8
		switch oid {
		case OIDInt2:
			width = 2
		case OIDInt4, 26:
			width = 4
		}
		if len(raw) != width {
			return sql.Value{}, errs.New("IC3010", "panjang integer biner tidak sesuai", nil)
		}
		switch width {
		case 2:
			return sql.NewIntValue(int64(int16(binary.BigEndian.Uint16(raw)))), nil
		case 4:
			return sql.NewIntValue(int64(int32(binary.BigEndian.Uint32(raw)))), nil
		default:
			return sql.NewIntValue(int64(binary.BigEndian.Uint64(raw))), nil
		}
	case sql.DataNumeric:
		if oid == OIDFloat4 {
			if len(raw) != 4 {
				return sql.Value{}, errs.New("IC3010", "panjang float4 biner tidak sesuai", nil)
			}
			f := float64(math.Float32frombits(binary.BigEndian.Uint32(raw)))
			d, err := parseNumericFloat(f)
			if err != nil {
				return sql.Value{}, err
			}
			return sql.NewNumericValue(d), nil
		}
		if oid == OIDFloat8 {
			if len(raw) != 8 {
				return sql.Value{}, errs.New("IC3010", "panjang float8 biner tidak sesuai", nil)
			}
			f := math.Float64frombits(binary.BigEndian.Uint64(raw))
			d, err := parseNumericFloat(f)
			if err != nil {
				return sql.Value{}, err
			}
			return sql.NewNumericValue(d), nil
		}
		text, err := decodeNumericBinary(raw)
		if err != nil {
			return sql.Value{}, err
		}
		d, err := sql.ParseDecimal(text)
		if err != nil {
			return sql.Value{}, err
		}
		return sql.NewNumericValue(d), nil
	case sql.DataText:
		if !utf8.Valid(raw) {
			return sql.Value{}, errs.New("IC3010", "teks biner bukan UTF-8 valid", nil)
		}
		return sql.NewTextValue(string(raw)), nil
	case sql.DataBytes:
		return sql.NewBytesValue(raw), nil
	case sql.DataTimestamp:
		if len(raw) != 8 {
			return sql.Value{}, errs.New("IC3010", "panjang timestamp biner tidak sesuai", nil)
		}
		us := int64(binary.BigEndian.Uint64(raw)) + pgEpochMicros
		return sql.NewTimestampValue(us), nil
	case sql.DataUUID:
		if len(raw) != 16 {
			return sql.Value{}, errs.New("IC3010", "panjang UUID biner tidak sesuai", nil)
		}
		var u [16]byte
		copy(u[:], raw)
		return sql.NewUUIDValue(u), nil
	default:
		return sql.Value{}, errs.New("IC3012", "tipe parameter biner belum didukung", nil)
	}
}

func parseNumericFloat(f float64) (*sql.Decimal, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, errs.New("IC3010", "float non-finite tidak didukung", nil)
	}
	return sql.ParseDecimal(strconv.FormatFloat(f, 'g', -1, 64))
}

func encodeValue(v sql.Value, ct sql.ColumnType, format int16) ([]byte, error) {
	if v.IsNull() {
		return nil, nil
	}
	if ct.Kind == sql.DataTypeUnknown {
		text, err := sql.CastValue(v, sql.ColumnType{Kind: sql.DataText})
		if err != nil {
			return nil, err
		}
		return []byte(text.Text), nil
	}
	if v.Kind != valueKindForDataType(ct.Kind) {
		cast, err := sql.CastValue(v, ct)
		if err != nil {
			return nil, err
		}
		v = cast
	}
	if format == 1 {
		return encodeBinaryValue(v, ct)
	}
	return encodeTextValue(v, ct)
}

func valueKindForDataType(dt sql.DataType) sql.ValueKind {
	switch dt {
	case sql.DataBool:
		return sql.ValueBool
	case sql.DataInt:
		return sql.ValueInt
	case sql.DataText:
		return sql.ValueText
	case sql.DataBytes:
		return sql.ValueBytes
	case sql.DataTimestamp:
		return sql.ValueTimestamp
	case sql.DataNumeric:
		return sql.ValueNumeric
	case sql.DataUUID:
		return sql.ValueUUID
	default:
		return sql.ValueNull
	}
}

func encodeTextValue(v sql.Value, ct sql.ColumnType) ([]byte, error) {
	switch ct.Kind {
	case sql.DataBool:
		if v.Bool {
			return []byte("t"), nil
		}
		return []byte("f"), nil
	case sql.DataInt:
		return []byte(strconv.FormatInt(v.Int, 10)), nil
	case sql.DataText:
		return []byte(v.Text), nil
	case sql.DataBytes:
		return []byte(`\x` + hex.EncodeToString(v.Raw)), nil
	case sql.DataTimestamp:
		return []byte(sql.FormatTimestamp(v.Int)), nil
	case sql.DataNumeric:
		if v.Num == nil {
			return nil, errs.New("IC3010", "nilai numerik nil", nil)
		}
		return []byte(v.Num.String()), nil
	case sql.DataUUID:
		return []byte(sql.FormatUUID(v.UUID)), nil
	default:
		return nil, errs.New("IC3012", "tipe hasil teks belum didukung", nil)
	}
}

func encodeBinaryValue(v sql.Value, ct sql.ColumnType) ([]byte, error) {
	switch ct.Kind {
	case sql.DataBool:
		if v.Bool {
			return []byte{1}, nil
		}
		return []byte{0}, nil
	case sql.DataInt:
		out := make([]byte, 8)
		binary.BigEndian.PutUint64(out, uint64(v.Int))
		return out, nil
	case sql.DataText:
		return []byte(v.Text), nil
	case sql.DataBytes:
		return append([]byte(nil), v.Raw...), nil
	case sql.DataTimestamp:
		out := make([]byte, 8)
		binary.BigEndian.PutUint64(out, uint64(v.Int-pgEpochMicros))
		return out, nil
	case sql.DataNumeric:
		if v.Num == nil {
			return nil, errs.New("IC3010", "nilai numerik nil", nil)
		}
		return encodeNumericBinary(v.Num.String())
	case sql.DataUUID:
		out := make([]byte, 16)
		copy(out, v.UUID[:])
		return out, nil
	default:
		return nil, errs.New("IC3012", "tipe hasil biner belum didukung", nil)
	}
}

const (
	numericSignPos uint16 = 0x0000
	numericSignNeg uint16 = 0x4000
	maxNumericText        = 10000
)

func encodeNumericBinary(src string) ([]byte, error) {
	s := strings.TrimSpace(src)
	if s == "" {
		return nil, errs.New("IC3010", "numerik kosong", nil)
	}
	sign := numericSignPos
	switch s[0] {
	case '-':
		sign = numericSignNeg
		s = s[1:]
	case '+':
		s = s[1:]
	}
	if s == "" {
		return nil, errs.New("IC3010", "numerik tidak valid", nil)
	}
	intPart, fracPart := s, ""
	if idx := strings.IndexByte(s, '.'); idx >= 0 {
		intPart, fracPart = s[:idx], s[idx+1:]
	}
	if strings.ContainsAny(intPart+fracPart, ".eE") {
		return nil, errs.New("IC3010", "numerik biner tidak valid", nil)
	}
	for i := 0; i < len(intPart); i++ {
		if intPart[i] < '0' || intPart[i] > '9' {
			return nil, errs.New("IC3010", "numerik biner tidak valid", nil)
		}
	}
	for i := 0; i < len(fracPart); i++ {
		if fracPart[i] < '0' || fracPart[i] > '9' {
			return nil, errs.New("IC3010", "numerik biner tidak valid", nil)
		}
	}
	if len(fracPart) > 0x3fff || len(intPart)+len(fracPart) > maxNumericText {
		return nil, errs.New("IC3011", "numerik terlalu panjang", nil)
	}
	dscale := len(fracPart)
	if intPart == "" {
		intPart = "0"
	}
	for len(intPart)%4 != 0 {
		intPart = "0" + intPart
	}
	for len(fracPart)%4 != 0 {
		fracPart += "0"
	}
	intGroups := len(intPart) / 4
	total := intGroups + len(fracPart)/4
	digits := make([]uint16, 0, total)
	for i := 0; i < len(intPart); i += 4 {
		v, err := strconv.ParseUint(intPart[i:i+4], 10, 16)
		if err != nil || v > 9999 {
			return nil, errs.New("IC3010", "numerik biner tidak valid", err)
		}
		digits = append(digits, uint16(v))
	}
	for i := 0; i < len(fracPart); i += 4 {
		v, err := strconv.ParseUint(fracPart[i:i+4], 10, 16)
		if err != nil || v > 9999 {
			return nil, errs.New("IC3010", "numerik biner tidak valid", err)
		}
		digits = append(digits, uint16(v))
	}
	weight := int16(intGroups - 1)
	for len(digits) > 0 && digits[0] == 0 {
		digits = digits[1:]
		weight--
	}
	for len(digits) > 0 && digits[len(digits)-1] == 0 {
		digits = digits[:len(digits)-1]
	}
	if len(digits) == 0 {
		weight = 0
		sign = numericSignPos
	}
	out := make([]byte, 8+2*len(digits))
	binary.BigEndian.PutUint16(out[0:2], uint16(len(digits)))
	binary.BigEndian.PutUint16(out[2:4], uint16(weight))
	binary.BigEndian.PutUint16(out[4:6], sign)
	binary.BigEndian.PutUint16(out[6:8], uint16(dscale))
	for i, d := range digits {
		binary.BigEndian.PutUint16(out[8+2*i:], d)
	}
	return out, nil
}

func decodeNumericBinary(raw []byte) (string, error) {
	if len(raw) < 8 || (len(raw)-8)%2 != 0 {
		return "", errs.New("IC3010", "panjang numerik biner tidak valid", nil)
	}
	ndigits := int(int16(binary.BigEndian.Uint16(raw[0:2])))
	weight := int(int16(binary.BigEndian.Uint16(raw[2:4])))
	sign := binary.BigEndian.Uint16(raw[4:6])
	dscale := int(int16(binary.BigEndian.Uint16(raw[6:8])))
	if ndigits < 0 || weight < -3000 || weight > 3000 || dscale < 0 || dscale > maxNumericText ||
		ndigits*4 > maxNumericText || len(raw) != 8+2*ndigits {
		return "", errs.New("IC3010", "header numerik biner tidak valid", nil)
	}
	if sign != numericSignPos && sign != numericSignNeg {
		return "", errs.New("IC3010", "sign numerik biner tidak didukung", nil)
	}
	digits := make([]uint16, ndigits)
	for i := 0; i < ndigits; i++ {
		d := binary.BigEndian.Uint16(raw[8+2*i : 10+2*i])
		if d > 9999 {
			return "", errs.New("IC3010", "digit numerik biner tidak valid", nil)
		}
		digits[i] = d
	}
	if ndigits == 0 {
		if dscale+1 > maxNumericText {
			return "", errs.New("IC3010", "numerik biner terlalu panjang", nil)
		}
		if dscale > 0 {
			return "0." + strings.Repeat("0", dscale), nil
		}
		return "0", nil
	}
	low := weight - ndigits + 1
	var b strings.Builder
	negative := sign == numericSignNeg
	if negative {
		b.WriteByte('-')
	}
	if weight >= 0 {
		for pos := weight; pos >= 0; pos-- {
			var d uint16
			if idx := weight - pos; idx >= 0 && idx < ndigits {
				d = digits[idx]
			}
			if pos == weight {
				b.WriteString(strconv.Itoa(int(d)))
			} else {
				writeNumericGroup(&b, d)
			}
		}
	} else {
		b.WriteByte('0')
	}
	fracGroups := (dscale + 3) / 4
	if -low > fracGroups {
		fracGroups = -low
	}
	if fracGroups > 0 {
		b.WriteByte('.')
		frac := make([]byte, 0, fracGroups*4)
		for pos := -1; pos >= -fracGroups; pos-- {
			var d uint16
			if pos <= weight && pos >= low {
				d = digits[weight-pos]
			}
			frac = append(frac, byte('0'+d/1000), byte('0'+(d/100)%10), byte('0'+(d/10)%10), byte('0'+d%10))
		}
		if dscale < len(frac) {
			frac = frac[:dscale]
		}
		b.WriteString(string(frac))
	}
	text := b.String()
	digitsOnly := strings.TrimPrefix(text, "-")
	digitsOnly = strings.Replace(digitsOnly, ".", "", 1)
	if len(digitsOnly) > maxNumericText {
		return "", errs.New("IC3010", "numerik biner terlalu panjang", nil)
	}
	return text, nil
}

func writeNumericGroup(b *strings.Builder, d uint16) {
	b.WriteByte(byte('0' + d/1000))
	b.WriteByte(byte('0' + (d/100)%10))
	b.WriteByte(byte('0' + (d/10)%10))
	b.WriteByte(byte('0' + d%10))
}

func commandTag(stmt sql.Statement, res *sql.Result) string {
	if res == nil {
		res = &sql.Result{}
	}
	if res.CommandTag != "" {
		return res.CommandTag
	}
	switch s := stmt.(type) {
	case *sql.SelectStmt:
		return fmt.Sprintf("SELECT %d", len(res.Rows))
	case *sql.ConfigStmt:
		if s.Show {
			return "SHOW"
		}
		return "SET"
	case *sql.InsertStmt:
		return fmt.Sprintf("INSERT 0 %d", res.RowsAffected)
	case *sql.UpdateStmt:
		return fmt.Sprintf("UPDATE %d", res.RowsAffected)
	case *sql.DeleteStmt:
		return fmt.Sprintf("DELETE %d", res.RowsAffected)
	case *sql.CreateTableStmt:
		return "CREATE TABLE"
	case *sql.DropTableStmt:
		return "DROP TABLE"
	case *sql.CreateIndexStmt:
		return "CREATE INDEX"
	case *sql.DropIndexStmt:
		return "DROP INDEX"
	case *sql.CopyStmt:
		return fmt.Sprintf("COPY %d", res.RowsAffected)
	case *sql.PrepareStmt:
		return "PREPARE"
	case *sql.ExecuteStmt:
		return "EXECUTE"
	case *sql.DeallocateStmt:
		return "DEALLOCATE"
	case *sql.BeginStmt:
		if s.Start {
			return "START TRANSACTION"
		}
		return "BEGIN"
	case *sql.CommitStmt:
		return "COMMIT"
	case *sql.RollbackStmt:
		return "ROLLBACK"
	case *sql.SetTransactionStmt:
		return "SET"
	default:
		return "OK"
	}
}
