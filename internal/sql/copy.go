package sql

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// MaxCopyDataSize batas total data COPY IN satu pernyataan.
const MaxCopyDataSize = 64 << 20

const (
	copyBinarySignature = "PGCOPY\n\xff\r\n\x00"
	copyPGMicros        = int64(946684800) * 1_000_000
	copyMaxNumericText  = 10000
	copyNumericSignPos  = uint16(0x0000)
	copyNumericSignNeg  = uint16(0x4000)
)

// CopyOutResult hasil COPY TO: metadata kolom beserta baris data yang akan
// diserialisasi lapisan protokol.
type CopyOutResult struct {
	Columns []ResultColumn
	Rows    [][]Value
}

// CopyOptions opsi COPY yang sudah divalidasi dan dilengkapi nilai default.
type CopyOptions struct {
	Format    string
	Header    bool
	Delimiter string
	Null      string
	Quote     string
	Escape    string
}

type copyCell struct {
	null bool
	text string
	raw  []byte
}

func validateCopySingleByte(v, what string) error {
	if len(v) != 1 || v[0] == 0 || v[0] == '\r' || v[0] == '\n' {
		return errs.New("IC3012", what+" COPY harus satu byte dan bukan CR/LF/NUL", nil)
	}
	return nil
}

// ResolveCopyOptions memvalidasi opsi COPY dan mengisi nilai default.
func ResolveCopyOptions(stmt *CopyStmt) (CopyOptions, error) {
	if stmt == nil {
		return CopyOptions{}, errs.New("IC3001", "pernyataan COPY nil", nil)
	}
	format := strings.ToLower(strings.TrimSpace(stmt.Format))
	if format == "" {
		format = "text"
	}
	opts := CopyOptions{Format: format, Header: stmt.Header}
	switch format {
	case "text":
		if stmt.Header || stmt.opts.header {
			return CopyOptions{}, errs.New("IC3012", "opsi HEADER hanya untuk format csv", nil)
		}
		if stmt.opts.quote || stmt.opts.escape || stmt.Quote != "" || stmt.Escape != "" {
			return CopyOptions{}, errs.New("IC3012", "opsi QUOTE/ESCAPE hanya untuk format csv", nil)
		}
		opts.Delimiter = stmt.Delimiter
		if opts.Delimiter == "" && !stmt.opts.delimiter {
			opts.Delimiter = "\t"
		}
		opts.Null = stmt.Null
		if opts.Null == "" && !stmt.opts.null {
			opts.Null = `\N`
		}
		if err := validateCopySingleByte(opts.Delimiter, "DELIMITER"); err != nil {
			return CopyOptions{}, err
		}
		if opts.Delimiter[0] == '\\' {
			return CopyOptions{}, errs.New("IC3012", "DELIMITER COPY text tidak boleh backslash", nil)
		}
		if opts.Null == "" {
			return CopyOptions{}, errs.New("IC3012", "NULL COPY text tidak boleh kosong", nil)
		}
		if strings.ContainsAny(opts.Null, "\r\n") {
			return CopyOptions{}, errs.New("IC3012", "NULL COPY tidak boleh memuat CR/LF", nil)
		}
	case "csv":
		opts.Delimiter = stmt.Delimiter
		if opts.Delimiter == "" && !stmt.opts.delimiter {
			opts.Delimiter = ","
		}
		opts.Null = stmt.Null
		opts.Quote = stmt.Quote
		if opts.Quote == "" && !stmt.opts.quote {
			opts.Quote = `"`
		}
		opts.Escape = stmt.Escape
		if opts.Escape == "" && !stmt.opts.escape {
			opts.Escape = opts.Quote
		}
		if err := validateCopySingleByte(opts.Delimiter, "DELIMITER"); err != nil {
			return CopyOptions{}, err
		}
		if err := validateCopySingleByte(opts.Quote, "QUOTE"); err != nil {
			return CopyOptions{}, err
		}
		if err := validateCopySingleByte(opts.Escape, "ESCAPE"); err != nil {
			return CopyOptions{}, err
		}
		if opts.Delimiter[0] == opts.Quote[0] {
			return CopyOptions{}, errs.New("IC3012", "DELIMITER dan QUOTE COPY csv harus berbeda", nil)
		}
		if strings.ContainsAny(opts.Null, "\r\n") || strings.Contains(opts.Null, opts.Delimiter) {
			return CopyOptions{}, errs.New("IC3012", "NULL COPY csv tidak valid", nil)
		}
	case "binary":
		if stmt.Header || stmt.opts.header || stmt.opts.delimiter || stmt.opts.null ||
			stmt.opts.quote || stmt.opts.escape || stmt.Delimiter != "" || stmt.Null != "" ||
			stmt.Quote != "" || stmt.Escape != "" {
			return CopyOptions{}, errs.New("IC3012", "opsi format tidak didukung untuk COPY binary", nil)
		}
	default:
		return CopyOptions{}, errs.New("IC3012", "format COPY tidak didukung: "+format, nil)
	}
	encoding := stmt.Encoding
	if encoding == "" {
		encoding = "UTF8"
	}
	if !strings.EqualFold(encoding, "UTF8") && !strings.EqualFold(encoding, "UTF-8") {
		return CopyOptions{}, errs.New("IC3012", "ENCODING COPY hanya mendukung UTF8", nil)
	}
	return opts, nil
}

func validateCopyStmt(stmt *CopyStmt) (CopyOptions, error) {
	if stmt == nil {
		return CopyOptions{}, errs.New("IC3001", "pernyataan COPY nil", nil)
	}
	if stmt.Direction != CopyIn && stmt.Direction != CopyOut {
		return CopyOptions{}, errs.New("IC3001", "arah COPY tidak dikenal", nil)
	}
	if stmt.Query != nil {
		if len(stmt.Table) != 0 || len(stmt.Columns) != 0 {
			return CopyOptions{}, errs.New("IC3001", "COPY query tidak boleh menyertakan tabel/kolom", nil)
		}
		if stmt.Direction != CopyOut {
			return CopyOptions{}, errs.New("IC3012", "COPY query hanya mendukung TO STDOUT", nil)
		}
	} else if len(stmt.Table) == 0 {
		return CopyOptions{}, errs.New("IC3001", "COPY memerlukan nama tabel", nil)
	}
	return ResolveCopyOptions(stmt)
}

func copyColumnIndices(table Table, names []string) ([]int, error) {
	if len(names) == 0 {
		out := make([]int, len(table.Columns))
		for i := range out {
			out[i] = i
		}
		return out, nil
	}
	colIdx := make(map[string]int, len(table.Columns))
	for i, c := range table.Columns {
		colIdx[c.Name] = i
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]int, 0, len(names))
	for _, name := range names {
		if _, dup := seen[name]; dup {
			return nil, errs.New("IC3003", "kolom COPY duplikat: "+name, nil)
		}
		seen[name] = struct{}{}
		idx, ok := colIdx[name]
		if !ok {
			return nil, errs.New("IC3003", "kolom tidak ada: "+name, nil)
		}
		out = append(out, idx)
	}
	return out, nil
}

func tableCopyColumns(table Table, idxs []int) ([]ResultColumn, error) {
	cols := make([]ResultColumn, len(idxs))
	for i, idx := range idxs {
		ct, err := columnType(table.Columns[idx])
		if err != nil {
			return nil, err
		}
		cols[i] = ResultColumn{Name: table.Columns[idx].Name, Type: ct}
	}
	return cols, nil
}

// DescribeCopy mengembalikan metadata kolom yang terlibat dalam COPY: kolom
// target untuk COPY FROM atau kolom hasil untuk COPY TO.
func (s *Session) DescribeCopy(stmt *CopyStmt) ([]ResultColumn, error) {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	// Metadata COPY harus mengikuti CREATE/DROP yang belum di-commit.
	defer s.useTxnCatalogForDescribe()()
	cols, err := s.describeCopy(stmt)
	return cols, NormalizeError(err)
}

func (s *Session) describeCopy(stmt *CopyStmt) ([]ResultColumn, error) {
	if s == nil || s.catalog == nil || s.store == nil {
		return nil, errs.New("IC2004", "Session belum diinisialisasi", nil)
	}
	if _, err := validateCopyStmt(stmt); err != nil {
		return nil, err
	}
	if stmt.Query != nil {
		return describeStatement(s, stmt.Query, nil)
	}
	table, ok := s.catalog.LookupTable(stmt.Table)
	if !ok {
		return nil, errs.New("IC3002", "tabel tidak ada: "+strings.Join(stmt.Table, "."), nil)
	}
	idxs, err := copyColumnIndices(table, stmt.Columns)
	if err != nil {
		return nil, err
	}
	return tableCopyColumns(table, idxs)
}

// CopyFrom mem-parse data COPY text/csv/binary lalu memasukkan seluruh baris
// secara atomik dalam satu batch mutasi. Kolom yang tidak disebut memakai
// DEFAULT; NULL eksplisit tetap NULL. Bila satu baris gagal divalidasi tidak
// ada baris yang ditulis.
func (s *Session) CopyFrom(ctx context.Context, stmt *CopyStmt, data []byte) (int64, error) {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	if err := s.checkSessionTxnTimeouts(s.txnNow()); err != nil {
		return 0, NormalizeError(err)
	}
	defer s.touchTransactionActivityLocked()
	n, err := s.copyFrom(ctx, stmt, data)
	if err == nil {
		err = s.checkSessionTxnTimeouts(s.txnNow())
	}
	if err != nil {
		s.markTransactionFailedLocked()
	}
	return n, NormalizeError(err)
}

func (s *Session) copyFrom(ctx context.Context, stmt *CopyStmt, data []byte) (int64, error) {
	if s == nil || s.catalog == nil || s.store == nil {
		return 0, errs.New("IC2004", "Session belum diinisialisasi", nil)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	opts, err := validateCopyStmt(stmt)
	if err != nil {
		return 0, err
	}
	if stmt.Direction != CopyIn || stmt.Query != nil {
		return 0, errs.New("IC3012", "COPY FROM memerlukan tabel dengan FROM STDIN", nil)
	}
	if len(data) > MaxCopyDataSize {
		return 0, errs.New("IC6002", "data COPY melebihi batas 64 MiB", nil)
	}
	return withWriteTargets(ctx, s, []QualifiedName{stmt.Table}, func(run *Session) (int64, error) {
		return run.copyRows(ctx, stmt, opts, data)
	})
}

// copyRows menulis baris COPY FROM di dalam writeStatement.
func (s *Session) copyRows(ctx context.Context, stmt *CopyStmt, opts CopyOptions, data []byte) (int64, error) {
	table, ok := s.catalog.LookupTable(stmt.Table)
	if !ok {
		return 0, errs.New("IC3002", "tabel tidak ada: "+strings.Join(stmt.Table, "."), nil)
	}
	colIdxs, err := copyColumnIndices(table, stmt.Columns)
	if err != nil {
		return 0, err
	}
	records, err := parseCopyRecords(opts, len(colIdxs), data)
	if err != nil {
		return 0, err
	}
	if opts.Header && len(records) > 0 {
		records = records[1:]
	}
	d := s.newDMLExec(ctx, nil)
	newRows := make([]tableRow, 0, len(records))
	for ri, rec := range records {
		vals := make([]Value, len(table.Columns))
		provided := make([]bool, len(table.Columns))
		for j, idx := range colIdxs {
			col := table.Columns[idx]
			cell := rec[j]
			if cell.null {
				vals[idx] = NullValue()
				provided[idx] = true
				continue
			}
			ct, err := columnType(col)
			if err != nil {
				return 0, fmt.Errorf("baris %d kolom %s: %w", ri+1, col.Name, err)
			}
			var v Value
			if opts.Format == "binary" {
				v, err = decodeCopyBinaryValue(ct, cell.raw)
			} else {
				v, err = copyTextToValue(ct, cell.text)
			}
			if err != nil {
				return 0, fmt.Errorf("baris %d kolom %s: %w", ri+1, col.Name, err)
			}
			v, err = CastValue(v, ct)
			if err != nil {
				return 0, fmt.Errorf("baris %d kolom %s: %w", ri+1, col.Name, err)
			}
			vals[idx] = v
			provided[idx] = true
		}
		for i, col := range table.Columns {
			if provided[i] {
				continue
			}
			val, err := d.evalDefaultValue(col)
			if err != nil {
				return 0, fmt.Errorf("baris %d kolom %s: %w", ri+1, col.Name, err)
			}
			vals[i] = val
		}
		newRows = append(newRows, tableRow{vals: vals})
	}
	inserted, batch, err := d.prepareInsertRows(ctx, table, newRows)
	if err != nil {
		return 0, err
	}
	if err := batch.apply(ctx, s.store); err != nil {
		return 0, err
	}
	return int64(len(inserted)), nil
}

// CopyTo mengeksekusi sumber COPY TO (tabel atau SELECT) dan mengembalikan
// metadata kolom beserta barisnya untuk diserialisasi lapisan protokol.
func (s *Session) CopyTo(ctx context.Context, stmt *CopyStmt) (*CopyOutResult, error) {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	if err := s.checkSessionTxnTimeouts(s.txnNow()); err != nil {
		return nil, NormalizeError(err)
	}
	defer s.touchTransactionActivityLocked()
	res, err := s.copyTo(ctx, stmt)
	if err == nil {
		err = s.checkSessionTxnTimeouts(s.txnNow())
	}
	if err != nil {
		s.markTransactionFailedLocked()
	}
	return res, NormalizeError(err)
}

func (s *Session) copyTo(ctx context.Context, stmt *CopyStmt) (*CopyOutResult, error) {
	if s == nil || s.catalog == nil || s.store == nil {
		return nil, errs.New("IC2004", "Session belum diinisialisasi", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := validateCopyStmt(stmt); err != nil {
		return nil, err
	}
	if stmt.Direction != CopyOut {
		return nil, errs.New("IC3012", "COPY TO memerlukan arah TO STDOUT", nil)
	}
	return withReadStatement(ctx, s, func(run *Session) (*CopyOutResult, error) {
		return run.copyRowsOut(ctx, stmt)
	})
}

// copyRowsOut membaca sumber COPY TO di dalam readSnapshot.
func (s *Session) copyRowsOut(ctx context.Context, stmt *CopyStmt) (*CopyOutResult, error) {
	if stmt.Query != nil {
		res, err := s.execSelect(ctx, stmt.Query, nil)
		if err != nil {
			return nil, err
		}
		cols, derr := describeStatement(s, stmt.Query, nil)
		if derr != nil || len(cols) != len(res.Columns) {
			cols = runtimeCopyColumns(res)
		} else {
			for i := range cols {
				if i < len(res.Columns) {
					cols[i].Name = res.Columns[i]
				}
			}
		}
		return &CopyOutResult{Columns: cols, Rows: res.Rows}, nil
	}
	table, ok := s.catalog.LookupTable(stmt.Table)
	if !ok {
		return nil, errs.New("IC3002", "tabel tidak ada: "+strings.Join(stmt.Table, "."), nil)
	}
	idxs, err := copyColumnIndices(table, stmt.Columns)
	if err != nil {
		return nil, err
	}
	cols, err := tableCopyColumns(table, idxs)
	if err != nil {
		return nil, err
	}
	scanned, err := s.scanRowsForTable(ctx, table)
	if err != nil {
		return nil, err
	}
	rows := make([][]Value, len(scanned))
	for i, r := range scanned {
		row := make([]Value, len(idxs))
		for j, idx := range idxs {
			if idx < len(r.vals) {
				row[j] = r.vals[idx].Clone()
			} else {
				row[j] = NullValue()
			}
		}
		rows[i] = row
	}
	return &CopyOutResult{Columns: cols, Rows: rows}, nil
}

func runtimeCopyColumns(res *Result) []ResultColumn {
	cols := make([]ResultColumn, len(res.Columns))
	for i, name := range res.Columns {
		var ct ColumnType
		for _, row := range res.Rows {
			if i < len(row) && !row[i].IsNull() {
				ct = copyColumnTypeForValue(row[i])
				break
			}
		}
		cols[i] = ResultColumn{Name: name, Type: ct}
	}
	return cols
}

func copyColumnTypeForValue(v Value) ColumnType {
	switch v.Kind {
	case ValueBool:
		return ColumnType{Kind: DataBool}
	case ValueInt:
		return ColumnType{Kind: DataInt}
	case ValueText:
		return ColumnType{Kind: DataText}
	case ValueBytes:
		return ColumnType{Kind: DataBytes}
	case ValueTimestamp:
		return ColumnType{Kind: DataTimestamp}
	case ValueNumeric:
		return ColumnType{Kind: DataNumeric}
	case ValueUUID:
		return ColumnType{Kind: DataUUID}
	default:
		return ColumnType{}
	}
}

func copyTextToValue(ct ColumnType, text string) (Value, error) {
	if ct.Kind == DataBytes {
		raw, err := ParseBytes(text)
		if err != nil {
			return Value{}, err
		}
		return NewBytesValue(raw), nil
	}
	if !utf8.ValidString(text) {
		return Value{}, errs.New("IC3010", "teks COPY bukan UTF-8 valid", nil)
	}
	return NewTextValue(text), nil
}

func decodeCopyBinaryValue(ct ColumnType, raw []byte) (Value, error) {
	switch ct.Kind {
	case DataBool:
		if len(raw) != 1 || (raw[0] != 0 && raw[0] != 1) {
			return Value{}, errs.New("IC3010", "nilai BOOL biner COPY tidak valid", nil)
		}
		return NewBoolValue(raw[0] == 1), nil
	case DataInt:
		if len(raw) != 8 {
			return Value{}, errs.New("IC3010", "panjang INT biner COPY harus 8 byte", nil)
		}
		return NewIntValue(int64(binary.BigEndian.Uint64(raw))), nil
	case DataText:
		if !utf8.Valid(raw) {
			return Value{}, errs.New("IC3010", "teks biner COPY bukan UTF-8 valid", nil)
		}
		return NewTextValue(string(raw)), nil
	case DataBytes:
		return NewBytesValue(raw), nil
	case DataTimestamp:
		if len(raw) != 8 {
			return Value{}, errs.New("IC3010", "panjang TIMESTAMP biner COPY harus 8 byte", nil)
		}
		micros := int64(binary.BigEndian.Uint64(raw))
		if micros > math.MaxInt64-copyPGMicros {
			return Value{}, errs.New("IC3011", "timestamp biner COPY di luar rentang", nil)
		}
		return NewTimestampValue(micros + copyPGMicros), nil
	case DataNumeric:
		text, err := decodeCopyNumericBinary(raw)
		if err != nil {
			return Value{}, err
		}
		d, err := ParseDecimal(text)
		if err != nil {
			return Value{}, err
		}
		return NewNumericValue(d), nil
	case DataUUID:
		if len(raw) != 16 {
			return Value{}, errs.New("IC3010", "panjang UUID biner COPY harus 16 byte", nil)
		}
		var u [16]byte
		copy(u[:], raw)
		return NewUUIDValue(u), nil
	default:
		return Value{}, errs.New("IC3012", "tipe kolom COPY biner belum didukung", nil)
	}
}

func decodeCopyNumericBinary(raw []byte) (string, error) {
	if len(raw) < 8 || (len(raw)-8)%2 != 0 {
		return "", errs.New("IC3010", "panjang numerik biner tidak valid", nil)
	}
	ndigits := int(int16(binary.BigEndian.Uint16(raw[0:2])))
	weight := int(int16(binary.BigEndian.Uint16(raw[2:4])))
	sign := binary.BigEndian.Uint16(raw[4:6])
	dscale := int(int16(binary.BigEndian.Uint16(raw[6:8])))
	if ndigits < 0 || weight < -3000 || weight > 3000 || dscale < 0 || dscale > copyMaxNumericText ||
		ndigits*4 > copyMaxNumericText || len(raw) != 8+2*ndigits {
		return "", errs.New("IC3010", "header numerik biner tidak valid", nil)
	}
	if sign != copyNumericSignPos && sign != copyNumericSignNeg {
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
		if dscale+1 > copyMaxNumericText {
			return "", errs.New("IC3010", "numerik biner terlalu panjang", nil)
		}
		if dscale > 0 {
			return "0." + strings.Repeat("0", dscale), nil
		}
		return "0", nil
	}
	low := weight - ndigits + 1
	var b strings.Builder
	if sign == copyNumericSignNeg {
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
				writeCopyNumericGroup(&b, d)
			}
		}
	} else {
		b.WriteByte('0')
	}
	if dscale > 0 {
		fracGroups := (dscale + 3) / 4
		if -low > fracGroups {
			fracGroups = -low
		}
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
	if len(digitsOnly) > copyMaxNumericText {
		return "", errs.New("IC3010", "numerik biner terlalu panjang", nil)
	}
	return text, nil
}

func writeCopyNumericGroup(b *strings.Builder, d uint16) {
	b.WriteByte(byte('0' + d/1000))
	b.WriteByte(byte('0' + (d/100)%10))
	b.WriteByte(byte('0' + (d/10)%10))
	b.WriteByte(byte('0' + d%10))
}

func parseCopyRecords(opts CopyOptions, ncols int, data []byte) ([][]copyCell, error) {
	if ncols <= 0 {
		return nil, errs.New("IC3012", "COPY memerlukan setidaknya satu kolom", nil)
	}
	switch opts.Format {
	case "text":
		return parseCopyText(opts, ncols, data)
	case "csv":
		return parseCopyCSV(opts, ncols, data)
	case "binary":
		return parseCopyBinary(ncols, data)
	default:
		return nil, errs.New("IC3012", "format COPY tidak didukung", nil)
	}
}

func copyFieldError(row int, format string, got, want int) error {
	return errs.New("IC3010", fmt.Sprintf("baris %d %s: kolom %d, mau %d", row, format, got, want), nil)
}

func parseCopyText(opts CopyOptions, ncols int, data []byte) ([][]copyCell, error) {
	if !utf8.Valid(data) {
		return nil, errs.New("IC3010", "data COPY text bukan UTF-8 valid", nil)
	}
	delim := opts.Delimiter[0]
	var records [][]copyCell
	start := 0
	rowNum := 0
	for start < len(data) {
		end := bytes.IndexByte(data[start:], '\n')
		var line []byte
		if end >= 0 {
			line = data[start : start+end]
			start += end + 1
		} else {
			line = data[start:]
			start = len(data)
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if bytes.Equal(line, []byte(`\.`)) {
			break
		}
		rowNum++
		rawFields := splitCopyTextFields(line, delim)
		if len(rawFields) != ncols {
			return nil, copyFieldError(rowNum, "text", len(rawFields), ncols)
		}
		rec := make([]copyCell, ncols)
		for j, raw := range rawFields {
			if string(raw) == opts.Null {
				rec[j] = copyCell{null: true}
				continue
			}
			val, err := unescapeCopyText(raw)
			if err != nil {
				return nil, fmt.Errorf("baris %d kolom %d: %w", rowNum, j+1, err)
			}
			rec[j] = copyCell{text: string(val)}
		}
		records = append(records, rec)
	}
	return records, nil
}

func splitCopyTextFields(line []byte, delim byte) [][]byte {
	var fields [][]byte
	start := 0
	for i := 0; i < len(line); {
		c := line[i]
		if c == '\\' {
			if i+1 < len(line) {
				i += 2
			} else {
				i++
			}
			continue
		}
		if c == delim {
			fields = append(fields, line[start:i])
			start = i + 1
		}
		i++
	}
	fields = append(fields, line[start:])
	return fields
}

func unescapeCopyText(raw []byte) ([]byte, error) {
	if !bytes.ContainsRune(raw, '\\') {
		return raw, nil
	}
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c != '\\' {
			out = append(out, c)
			continue
		}
		if i+1 >= len(raw) {
			return nil, errs.New("IC3010", "escape COPY terpotong", nil)
		}
		i++
		switch raw[i] {
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'v':
			out = append(out, '\v')
		case '0', '1', '2', '3', '4', '5', '6', '7':
			val := int(raw[i] - '0')
			for k := 0; k < 2 && i+1 < len(raw) && raw[i+1] >= '0' && raw[i+1] <= '7'; k++ {
				i++
				val = val*8 + int(raw[i]-'0')
			}
			if val > 255 {
				return nil, errs.New("IC3010", "escape oktal COPY di luar rentang byte", nil)
			}
			out = append(out, byte(val))
		default:
			out = append(out, raw[i])
		}
	}
	return out, nil
}

func parseCopyCSV(opts CopyOptions, ncols int, data []byte) ([][]copyCell, error) {
	if !utf8.Valid(data) {
		return nil, errs.New("IC3010", "data COPY csv bukan UTF-8 valid", nil)
	}
	delim := opts.Delimiter[0]
	quote := opts.Quote[0]
	esc := opts.Escape[0]
	var records [][]copyCell
	pos := 0
	rowNum := 0
	for pos < len(data) {
		rowNum++
		var fields []copyCell
		for {
			field, quoted, next, err := parseCopyCSVField(data, pos, delim, quote, esc, rowNum)
			if err != nil {
				return nil, err
			}
			pos = next
			if !quoted && string(field) == opts.Null {
				fields = append(fields, copyCell{null: true})
			} else {
				if !utf8.Valid(field) {
					return nil, errs.New("IC3010", fmt.Sprintf("baris %d CSV bukan UTF-8 valid", rowNum), nil)
				}
				fields = append(fields, copyCell{text: string(field)})
			}
			if pos < len(data) && data[pos] == delim {
				pos++
				continue
			}
			if pos < len(data) {
				switch data[pos] {
				case '\r':
					pos++
					if pos < len(data) && data[pos] == '\n' {
						pos++
					}
				case '\n':
					pos++
				default:
					return nil, errs.New("IC3010", fmt.Sprintf("baris %d CSV tidak valid", rowNum), nil)
				}
			}
			break
		}
		if len(fields) != ncols {
			return nil, copyFieldError(rowNum, "csv", len(fields), ncols)
		}
		records = append(records, fields)
	}
	return records, nil
}

func parseCopyCSVField(data []byte, pos int, delim, quote, esc byte, row int) ([]byte, bool, int, error) {
	if pos < len(data) && data[pos] == quote {
		pos++
		out := make([]byte, 0, 16)
		for {
			if pos >= len(data) {
				return nil, true, pos, errs.New("IC3010", fmt.Sprintf("baris %d CSV: kutip tidak ditutup", row), nil)
			}
			c := data[pos]
			if esc == quote {
				if c == quote {
					if pos+1 < len(data) && data[pos+1] == quote {
						out = append(out, quote)
						pos += 2
						continue
					}
					pos++
					break
				}
				out = append(out, c)
				pos++
				continue
			}
			if c == esc {
				if pos+1 >= len(data) {
					return nil, true, pos, errs.New("IC3010", fmt.Sprintf("baris %d CSV: escape terpotong", row), nil)
				}
				out = append(out, data[pos+1])
				pos += 2
				continue
			}
			if c == quote {
				pos++
				break
			}
			out = append(out, c)
			pos++
		}
		return out, true, pos, nil
	}
	start := pos
	for pos < len(data) && data[pos] != delim && data[pos] != '\n' && data[pos] != '\r' {
		pos++
	}
	return data[start:pos], false, pos, nil
}

func parseCopyBinary(ncols int, data []byte) ([][]copyCell, error) {
	const headerLen = 19
	if len(data) < headerLen || string(data[:11]) != copyBinarySignature {
		return nil, errs.New("IC3010", "header COPY binary tidak valid", nil)
	}
	flags := binary.BigEndian.Uint32(data[11:15])
	if flags != 0 {
		return nil, errs.New("IC3012", "flag COPY binary tidak didukung", nil)
	}
	extLen := int64(binary.BigEndian.Uint32(data[15:19]))
	if extLen > int64(len(data)-headerLen) {
		return nil, errs.New("IC3010", "ekstensi COPY binary terpotong", nil)
	}
	pos := headerLen + int(extLen)
	var records [][]copyCell
	seenTrailer := false
	for pos < len(data) {
		if len(data)-pos < 2 {
			return nil, errs.New("IC3010", "tuple COPY binary terpotong", nil)
		}
		n := int(int16(binary.BigEndian.Uint16(data[pos : pos+2])))
		pos += 2
		if n == -1 {
			if pos != len(data) {
				return nil, errs.New("IC3010", "data berlebih setelah trailer COPY binary", nil)
			}
			seenTrailer = true
			break
		}
		if n < 0 || n != ncols {
			return nil, errs.New("IC3010", fmt.Sprintf("tuple COPY binary memiliki %d kolom, mau %d", n, ncols), nil)
		}
		rec := make([]copyCell, ncols)
		for j := 0; j < ncols; j++ {
			if len(data)-pos < 4 {
				return nil, errs.New("IC3010", "panjang field COPY binary terpotong", nil)
			}
			l := int32(binary.BigEndian.Uint32(data[pos : pos+4]))
			pos += 4
			if l == -1 {
				rec[j] = copyCell{null: true}
				continue
			}
			if l < 0 || int64(l) > int64(len(data)-pos) {
				return nil, errs.New("IC3010", "panjang field COPY binary tidak valid", nil)
			}
			rec[j] = copyCell{raw: data[pos : pos+int(l)]}
			pos += int(l)
		}
		records = append(records, rec)
	}
	if !seenTrailer {
		return nil, errs.New("IC3010", "trailer COPY binary tidak ditemukan", nil)
	}
	return records, nil
}
