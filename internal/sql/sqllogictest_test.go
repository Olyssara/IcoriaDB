package sql

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/kv"
)

type sltKind uint8

const (
	sltStatementOK sltKind = iota
	sltStatementError
	sltQuery
	sltQueryError
)

type sltRecord struct {
	line        int
	kind        sltKind
	sql         string
	errContains string
	types       string
	sortMode    string
	label       string
	expected    []string
}

func newSQLLogicSession(t *testing.T) (*Session, *kv.DB) {
	t.Helper()
	fs := vfs.NewMem()
	db, err := kv.Open("data", &kv.Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	c, err := OpenCatalog(&KVStore{DB: db})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	s, err := NewSession(c, &KVStore{DB: db})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	return s, db
}

// parseSQLLogic mem-parse subset sqllogictest yang didukung: komentar #,
// pemisah record baris kosong, statement ok/error, query (I/R/T, nosort,
// rowsort, valuesort, label opsional), dan query error. Hasil query ditulis
// satu nilai per baris setelah pemisah ----.
func parseSQLLogic(src string) ([]sltRecord, error) {
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	var (
		records []sltRecord
		block   []string
		start   int
	)
	flush := func() error {
		if len(block) == 0 {
			return nil
		}
		rec, err := parseSQLLogicRecord(start, block)
		block = nil
		if err != nil {
			return err
		}
		records = append(records, rec)
		return nil
	}
	for i, raw := range lines {
		line := strings.TrimRight(raw, "\r")
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if strings.TrimSpace(line) == "" {
			if err := flush(); err != nil {
				return nil, err
			}
			continue
		}
		if len(block) == 0 {
			start = i + 1
		}
		block = append(block, line)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return records, nil
}

func parseSQLLogicRecord(start int, lines []string) (sltRecord, error) {
	header := strings.TrimSpace(lines[0])
	rec := sltRecord{line: start}
	body := lines[1:]
	joinSQL := func(ls []string) string {
		return strings.TrimSpace(strings.Join(ls, "\n"))
	}
	switch {
	case header == "statement ok":
		rec.kind = sltStatementOK
		rec.sql = joinSQL(body)
		if rec.sql == "" {
			return rec, fmt.Errorf("baris %d: statement ok tanpa SQL", start)
		}
	case header == "statement error" || strings.HasPrefix(header, "statement error "):
		rec.kind = sltStatementError
		rec.errContains = strings.TrimSpace(strings.TrimPrefix(header, "statement error"))
		rec.sql = joinSQL(body)
		if rec.sql == "" {
			return rec, fmt.Errorf("baris %d: statement error tanpa SQL", start)
		}
	case header == "query error" || strings.HasPrefix(header, "query error "):
		rec.kind = sltQueryError
		rec.errContains = strings.TrimSpace(strings.TrimPrefix(header, "query error"))
		rec.sql = joinSQL(body)
		if rec.sql == "" {
			return rec, fmt.Errorf("baris %d: query error tanpa SQL", start)
		}
	case header == "query" || strings.HasPrefix(header, "query "):
		rec.kind = sltQuery
		fields := strings.Fields(header)
		if len(fields) < 2 || len(fields) > 4 {
			return rec, fmt.Errorf("baris %d: header query tidak valid: %q", start, header)
		}
		rec.types = fields[1]
		if rec.types == "" {
			return rec, fmt.Errorf("baris %d: tipe kolom query kosong", start)
		}
		for i := 0; i < len(rec.types); i++ {
			switch rec.types[i] {
			case 'I', 'R', 'T':
			default:
				return rec, fmt.Errorf("baris %d: tipe kolom query tidak dikenal %q", start, rec.types[i])
			}
		}
		rec.sortMode = "nosort"
		switch len(fields) {
		case 3:
			if isSLTSortMode(fields[2]) {
				rec.sortMode = fields[2]
			} else {
				rec.label = fields[2]
			}
		case 4:
			if !isSLTSortMode(fields[2]) {
				return rec, fmt.Errorf("baris %d: mode sort query tidak dikenal %q", start, fields[2])
			}
			rec.sortMode = fields[2]
			rec.label = fields[3]
		}
		sep := -1
		for i, line := range body {
			if strings.TrimSpace(line) == "----" {
				sep = i
				break
			}
		}
		sqlLines := body
		if sep >= 0 {
			sqlLines = body[:sep]
			for _, line := range body[sep+1:] {
				rec.expected = append(rec.expected, strings.TrimSpace(line))
			}
		}
		rec.sql = joinSQL(sqlLines)
		if rec.sql == "" {
			return rec, fmt.Errorf("baris %d: query tanpa SQL", start)
		}
		if err := validateSLTExpected(rec.types, rec.expected); err != nil {
			return rec, fmt.Errorf("baris %d: %w", start, err)
		}
	case header == "statement" || strings.HasPrefix(header, "statement "):
		return rec, fmt.Errorf("baris %d: direktif statement tidak lengkap: %q", start, header)
	default:
		return rec, fmt.Errorf("baris %d: direktif sqllogictest belum didukung: %q", start, header)
	}
	return rec, nil
}

func isSLTSortMode(s string) bool {
	return s == "nosort" || s == "rowsort" || s == "valuesort"
}

func validateSLTExpected(types string, expected []string) error {
	if len(expected) == 0 {
		return nil
	}
	cols := len(types)
	if len(expected)%cols != 0 {
		return fmt.Errorf("jumlah nilai hasil %d bukan kelipatan %d kolom", len(expected), cols)
	}
	for i, val := range expected {
		if val == "NULL" {
			continue
		}
		switch types[i%cols] {
		case 'I':
			if _, err := strconv.ParseInt(val, 10, 64); err != nil {
				return fmt.Errorf("nilai hasil %q bukan integer", val)
			}
		case 'R':
			if _, err := ParseDecimal(val); err != nil {
				return fmt.Errorf("nilai hasil %q bukan numerik: %w", val, err)
			}
		}
	}
	return nil
}

func sltRenderValue(v Value, typ byte) (string, error) {
	if v.IsNull() {
		return "NULL", nil
	}
	switch typ {
	case 'I':
		switch v.Kind {
		case ValueInt:
			return strconv.FormatInt(v.Int, 10), nil
		case ValueBool:
			if v.Bool {
				return "1", nil
			}
			return "0", nil
		}
	case 'R':
		if v.Kind == ValueNumeric && v.Num != nil {
			return v.Num.String(), nil
		}
	case 'T':
		switch v.Kind {
		case ValueText:
			return v.Text, nil
		case ValueUUID:
			return FormatUUID(v.UUID), nil
		case ValueTimestamp:
			return FormatTimestamp(v.Int), nil
		}
	}
	return "", fmt.Errorf("nilai bertipe %s tidak sesuai tipe kolom %c", v.Kind, typ)
}

func sltResultRows(res *Result, types string) ([][]string, error) {
	if len(res.Columns) != len(types) {
		return nil, fmt.Errorf("jumlah kolom hasil %d, mau %d (%s)", len(res.Columns), len(types), types)
	}
	rows := make([][]string, len(res.Rows))
	for r, vals := range res.Rows {
		if len(vals) != len(types) {
			return nil, fmt.Errorf("baris %d memiliki %d kolom, mau %d", r+1, len(vals), len(types))
		}
		row := make([]string, len(vals))
		for c, v := range vals {
			s, err := sltRenderValue(v, types[c])
			if err != nil {
				return nil, fmt.Errorf("baris %d kolom %d: %w", r+1, c+1, err)
			}
			row[c] = s
		}
		rows[r] = row
	}
	return rows, nil
}

func sltJoinRows(rows [][]string) []string {
	var flat []string
	for _, row := range rows {
		flat = append(flat, row...)
	}
	return flat
}

func sltSortRows(rows [][]string) {
	sort.SliceStable(rows, func(i, j int) bool {
		return strings.Join(rows[i], " ") < strings.Join(rows[j], " ")
	})
}

func sltChunkRows(flat []string, cols int) [][]string {
	rows := make([][]string, 0, len(flat)/cols)
	for len(flat) > 0 {
		rows = append(rows, append([]string(nil), flat[:cols]...))
		flat = flat[cols:]
	}
	return rows
}

func compareSLTResult(rec sltRecord, res *Result) error {
	actualRows, err := sltResultRows(res, rec.types)
	if err != nil {
		return err
	}
	actual := sltJoinRows(actualRows)
	expected := append([]string(nil), rec.expected...)
	cols := len(rec.types)
	switch rec.sortMode {
	case "rowsort":
		expRows := sltChunkRows(expected, cols)
		sltSortRows(actualRows)
		sltSortRows(expRows)
		actual = sltJoinRows(actualRows)
		expected = sltJoinRows(expRows)
	case "valuesort":
		sort.Strings(actual)
		sort.Strings(expected)
	}
	if len(actual) != len(expected) {
		return fmt.Errorf("jumlah nilai hasil %d, mau %d (aktual=%q, harapan=%q)",
			len(actual), len(expected), actual, expected)
	}
	for i := range actual {
		if actual[i] != expected[i] {
			return fmt.Errorf("nilai hasil ke-%d = %q, mau %q (aktual=%q, harapan=%q)",
				i+1, actual[i], expected[i], actual, expected)
		}
	}
	return nil
}

func runSQLLogic(ctx context.Context, s *Session, dialect Dialect, src string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	records, err := parseSQLLogic(src)
	if err != nil {
		return err
	}
	for _, rec := range records {
		res, execErr := s.ExecuteSQL(ctx, rec.sql, dialect)
		switch rec.kind {
		case sltStatementOK:
			if execErr != nil {
				return fmt.Errorf("baris %d: statement ok gagal: %w\nSQL: %s", rec.line, execErr, rec.sql)
			}
		case sltStatementError:
			if execErr == nil {
				return fmt.Errorf("baris %d: statement seharusnya error tetapi berhasil\nSQL: %s", rec.line, rec.sql)
			}
			if rec.errContains != "" && !strings.Contains(execErr.Error(), rec.errContains) {
				return fmt.Errorf("baris %d: error %w tidak memuat %q\nSQL: %s", rec.line, execErr, rec.errContains, rec.sql)
			}
		case sltQueryError:
			if execErr == nil {
				return fmt.Errorf("baris %d: query seharusnya error tetapi berhasil\nSQL: %s", rec.line, rec.sql)
			}
			if rec.errContains != "" && !strings.Contains(execErr.Error(), rec.errContains) {
				return fmt.Errorf("baris %d: error %w tidak memuat %q\nSQL: %s", rec.line, execErr, rec.errContains, rec.sql)
			}
		case sltQuery:
			if execErr != nil {
				return fmt.Errorf("baris %d: query gagal: %w\nSQL: %s", rec.line, execErr, rec.sql)
			}
			if err := compareSLTResult(rec, res); err != nil {
				return fmt.Errorf("baris %d: hasil query tidak cocok: %w\nSQL: %s", rec.line, err, rec.sql)
			}
		}
	}
	return nil
}

func TestSQLLogicTest_dasar(t *testing.T) {
	root := filepath.Join("testdata", "sqllogictest")
	for _, dialectDir := range []struct {
		name    string
		dialect Dialect
	}{
		{"postgres", Postgres},
		{"mysql", MySQL},
	} {
		dir := filepath.Join(root, dialectDir.name)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("membaca %s: %v", dir, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".slt") {
				continue
			}
			name := dialectDir.name + "/" + entry.Name()
			t.Run(name, func(t *testing.T) {
				src, err := os.ReadFile(filepath.Join(dir, entry.Name())) // #nosec G304 -- path fixture dari os.ReadDir di testdata/sqllogictest.
				if err != nil {
					t.Fatal(err)
				}
				s, db := newSQLLogicSession(t)
				defer func() { _ = db.Close() }()
				if err := runSQLLogic(context.Background(), s, dialectDir.dialect, string(src)); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestSQLLogicTest_parseDanError(t *testing.T) {
	// Komentar dan baris kosong tidak memecah record; SQL multi-baris.
	recs, err := parseSQLLogic("# komentar\nstatement ok\nCREATE TABLE t (id INT PRIMARY KEY, nama TEXT)\n\nquery IT rowsort label-x\nSELECT id, nama\n  FROM t\n----\n1\nA\n2\nB\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || recs[0].kind != sltStatementOK || recs[1].kind != sltQuery ||
		recs[1].sortMode != "rowsort" || recs[1].label != "label-x" || len(recs[1].expected) != 4 {
		t.Fatalf("record = %+v", recs)
	}

	invalid := []struct {
		src  string
		want string
	}{
		{"statement ok\n", "tanpa SQL"},
		{"query\nSELECT 1\n", "header query tidak valid"},
		{"query I nosort label extra\nSELECT 1\n", "header query tidak valid"},
		{"query X\nSELECT 1\n", "tipe kolom query tidak dikenal"},
		{"query I badsort label\nSELECT 1\n", "mode sort query tidak dikenal"},
		{"query II\nSELECT 1, 2\n----\n1\n", "bukan kelipatan 2"},
		{"query I\nSELECT 1\n----\nabc\n", "bukan integer"},
		{"query R\nSELECT 1\n----\nabc\n", "bukan numerik"},
		{"hash-threshold 8\n", "belum didukung"},
		{"statement\nCREATE TABLE t (a INT)\n", "tidak lengkap"},
		{"query I\n----\n1\n", "query tanpa SQL"},
		{"statement error IC3001\n", "statement error tanpa SQL"},
		{"query error IC3002\n", "query error tanpa SQL"},
	}
	for _, tc := range invalid {
		if _, err := parseSQLLogic(tc.src); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("parseSQLLogic(%q) error = %v, mau memuat %q", tc.src, err, tc.want)
		}
	}
}

func TestSQLLogicTest_perbandinganDanKegagalan(t *testing.T) {
	s, db := newSQLLogicSession(t)
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	okScript := `
# semua mode sort, NULL, bool sebagai 1/0, error+pesan
statement ok
CREATE TABLE t (id INT PRIMARY KEY, nama TEXT, n INT)

statement ok
INSERT INTO t VALUES (1, 'b', 10), (2, 'a', 20), (3, NULL, 30)

query IT rowsort
SELECT id, nama FROM t WHERE id > 1
----
2
a
3
NULL

query I valuesort
SELECT n FROM t
----
10
20
30

query I nosort
SELECT 1 = 1
----
1

query T nosort
SELECT nama FROM t WHERE id = 1
----
b

statement error IC3005
INSERT INTO t VALUES (1, 'dup', 1)

query error IC3002
SELECT * FROM tidak_ada
`
	if err := runSQLLogic(ctx, s, Postgres, okScript); err != nil {
		t.Fatal(err)
	}

	failCases := []struct {
		name string
		src  string
		want string
	}{
		{"wrong result", "query I\nSELECT 1\n----\n2\n", "hasil query tidak cocok"},
		{"wrong row count", "query I\nSELECT 1\n----\n1\n2\n", "jumlah nilai hasil"},
		{"wrong type", "query T\nSELECT 1\n----\n1\n", "tidak sesuai tipe kolom"},
		{"statement ok error", "statement ok\nSELECT * FROM tidak_ada\n", "statement ok gagal"},
		{"statement error success", "statement error\nSELECT 1\n", "seharusnya error"},
		{"statement error mismatch", "statement error IC9999\nSELECT * FROM tidak_ada\n", "tidak memuat"},
		{"query error success", "query error\nSELECT 1\n", "seharusnya error"},
		{"query gagal", "query I\nSELECT * FROM tidak_ada\n----\n", "query gagal"},
		{"column mismatch", "query II\nSELECT 1\n----\n1\n1\n", "jumlah kolom hasil"},
	}
	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := runSQLLogic(ctx, s, Postgres, tc.src); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("runSQLLogic error = %v, mau memuat %q", err, tc.want)
			}
		})
	}
}

func TestSQLLogicTest_dialectMySQL(t *testing.T) {
	s, db := newSQLLogicSession(t)
	defer func() { _ = db.Close() }()
	script := `
statement ok
PREPARE cari AS SELECT ? + 1

query I nosort
EXECUTE cari (41)
----
42

statement ok
DEALLOCATE PREPARE cari

statement error IC3002
EXECUTE cari (1)
`
	if err := runSQLLogic(context.Background(), s, MySQL, script); err != nil {
		t.Fatal(err)
	}
}
