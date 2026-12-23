package sql

import (
	"bytes"
	"context"
	"sort"
	"strings"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// planner.go berisi planner awal berbasis aturan: memilih indeks sekunder
// untuk memindai satu tabel dasar berdasarkan konjungsi predikat
// perbandingan (=, <, <=, >, >=, BETWEEN) kolom terhadap konstanta.
//
// Planner hanya mempersempit kandidat baris; WHERE tetap dievaluasi ulang
// oleh executor sehingga semantik tiga-nilai dan predikat residual tidak
// berubah.

// valuePredicate satu predikat sargable: kolom op nilai.
type valuePredicate struct {
	col string
	op  string // =, <, <=, >, >=
	val Value
}

// indexPlan rencana pemindaian satu indeks dengan rentang kunci [lower, upper).
type indexPlan struct {
	index    Index
	lower    []byte
	upper    []byte
	empty    bool
	fixed    int
	hasRange bool
}

// splitConjuncts memecah ekspresi AND menjadi daftar konjungsi.
func splitConjuncts(e Expr) []Expr {
	var out []Expr
	var walk func(Expr)
	walk = func(x Expr) {
		if bin, ok := x.(*BinaryExpr); ok && strings.EqualFold(bin.Op, "AND") {
			walk(bin.Left)
			walk(bin.Right)
			return
		}
		if x != nil {
			out = append(out, x)
		}
	}
	walk(e)
	return out
}

// predicateColumn mengembalikan nama kolom bila e adalah referensi kolom
// langsung yang dapat diresolusikan pada binding tabel.
func predicateColumn(e Expr, table Table, b binding) (string, bool) {
	ref, ok := e.(*ColumnRef)
	if !ok {
		return "", false
	}
	env := nullRowEnv([]binding{b})
	idx, err := env.resolveColumn(ref.Parts)
	if err != nil || idx < 0 || idx >= len(table.Columns) {
		return "", false
	}
	return table.Columns[idx].Name, true
}

// predicateConst mengevaluasi ekspresi konstanta (tanpa referensi kolom)
// dan memastikan tipenya sebanding dengan tipe kolom. Nilai NULL, parameter
// tanpa nilai terikat, dan ekspresi yang gagal dievaluasi dilewati agar
// planner tidak mengubah semantik/error evaluasi. Prepared statement yang
// menyediakan parameter dapat memakai parameter sebagai batas indeks.
func predicateConst(e Expr, col Column, ec *evalCtx) (Value, bool) {
	if e == nil || containsColumnRef(e) || containsAggregate(e) {
		return Value{}, false
	}
	v, err := evalExpr(e, nil, ec)
	if err != nil || v.IsNull() {
		return Value{}, false
	}
	return normalizePredicateConst(v, col)
}

func normalizePredicateConst(v Value, col Column) (Value, bool) {
	ct, err := columnType(col)
	if err != nil {
		return Value{}, false
	}
	if ct.Kind == DataNumeric {
		if v.Kind != ValueInt && v.Kind != ValueNumeric {
			return Value{}, false
		}
		nv, err := castToNumeric(v)
		if err != nil {
			return Value{}, false
		}
		return nv, true
	}
	want, ok := kindForDataType(ct.Kind)
	if !ok || v.Kind != want {
		return Value{}, false
	}
	return v, true
}

func flipComparisonOp(op string) string {
	switch op {
	case "<":
		return ">"
	case "<=":
		return ">="
	case ">":
		return "<"
	case ">=":
		return "<="
	default:
		return op
	}
}

// collectSargablePredicates mengekstrak predikat perbandingan sargable
// dari WHERE untuk satu tabel. Predikat yang tidak didukung diabaikan dan
// tetap dievaluasi sebagai residual.
func collectSargablePredicates(table Table, b binding, where Expr, ec *evalCtx) map[string][]valuePredicate {
	preds := make(map[string][]valuePredicate)
	if where == nil {
		return preds
	}
	if ec == nil {
		ec = &evalCtx{}
	}
	add := func(col string, op string, v Value) {
		preds[col] = append(preds[col], valuePredicate{col: col, op: op, val: v})
	}
	for _, conj := range splitConjuncts(where) {
		switch e := conj.(type) {
		case *BinaryExpr:
			op := strings.ToUpper(e.Op)
			switch op {
			case "=", "<", "<=", ">", ">=":
			default:
				continue
			}
			if col, ok := predicateColumn(e.Left, table, b); ok {
				column, _ := table.Column(col)
				if v, ok := predicateConst(e.Right, column, ec); ok {
					add(col, op, v)
				}
				continue
			}
			if col, ok := predicateColumn(e.Right, table, b); ok {
				column, _ := table.Column(col)
				if v, ok := predicateConst(e.Left, column, ec); ok {
					add(col, flipComparisonOp(op), v)
				}
			}
		case *BetweenExpr:
			if e.Not {
				continue
			}
			col, ok := predicateColumn(e.Expr, table, b)
			if !ok {
				continue
			}
			column, _ := table.Column(col)
			if v, ok := predicateConst(e.Low, column, ec); ok {
				add(col, ">=", v)
			}
			if v, ok := predicateConst(e.High, column, ec); ok {
				add(col, "<=", v)
			}
		case *InExpr:
			if e.Not {
				continue
			}
			col, ok := predicateColumn(e.Expr, table, b)
			if !ok {
				continue
			}
			column, _ := table.Column(col)
			vals := make([]Value, 0, len(e.List))
			valid := len(e.List) > 0
			for _, item := range e.List {
				if item == nil || containsColumnRef(item) || containsAggregate(item) {
					valid = false
					break
				}
				raw, err := evalExpr(item, nil, ec)
				if err != nil {
					valid = false
					break
				}
				if raw.IsNull() {
					continue
				}
				v, ok := normalizePredicateConst(raw, column)
				if !ok {
					valid = false
					break
				}
				vals = append(vals, v)
			}
			if !valid || len(vals) == 0 {
				continue
			}
			minV, maxV := vals[0], vals[0]
			same := true
			for _, v := range vals[1:] {
				cmpMin, err1 := CompareValues(v, minV)
				cmpMax, err2 := CompareValues(v, maxV)
				if err1 != nil || err2 != nil {
					valid = false
					break
				}
				if cmpMin != 0 {
					same = false
				}
				if cmpMin < 0 {
					minV = v
				}
				if cmpMax > 0 {
					maxV = v
				}
			}
			if !valid {
				continue
			}
			if same {
				add(col, "=", minV)
			} else {
				// Envelope min..max adalah superset aman; WHERE menapis celah.
				add(col, ">=", minV)
				add(col, "<=", maxV)
			}
		}
	}
	return preds
}

// planIndexScan memilih indeks terbaik untuk WHERE satu tabel dasar.
// Aturan: utamakan jumlah kolom awalan dengan kesamaan, lalu keberadaan
// batas rentang pada kolom berikutnya, lalu ID indeks terkecil.
func planIndexScan(table Table, b binding, where Expr, params []Value) (indexPlan, bool, error) {
	if where == nil || len(table.Indexes) == 0 {
		return indexPlan{}, false, nil
	}
	preds := collectSargablePredicates(table, b, where, &evalCtx{params: params})
	if len(preds) == 0 {
		return indexPlan{}, false, nil
	}
	var (
		best      indexPlan
		foundBest bool
	)
	for _, idx := range table.Indexes {
		plan, ok, err := planForIndex(table, idx, preds)
		if err != nil {
			return indexPlan{}, false, err
		}
		if !ok {
			continue
		}
		if !foundBest || betterIndexPlan(plan, best) {
			best = plan
			foundBest = true
		}
	}
	return best, foundBest, nil
}

func betterIndexPlan(a, b indexPlan) bool {
	if a.fixed != b.fixed {
		return a.fixed > b.fixed
	}
	if a.hasRange != b.hasRange {
		return a.hasRange
	}
	if a.empty != b.empty {
		return a.empty
	}
	return a.index.ID < b.index.ID
}

func planForIndex(table Table, idx Index, preds map[string][]valuePredicate) (indexPlan, bool, error) {
	if len(idx.Columns) == 0 {
		return indexPlan{}, false, nil
	}
	prefix, err := EncodeIndexPrefix(idx.ID)
	if err != nil {
		return indexPlan{}, false, err
	}
	lower := prefix
	upper := PrefixEnd(prefix)
	plan := indexPlan{index: idx}
	usable := false
	rangeUsed := false
	for _, colName := range idx.Columns {
		col, ok := table.Column(colName)
		if !ok {
			return indexPlan{}, false, errs.New("IC1003", "kolom indeks "+colName+" tidak ada di katalog", nil)
		}
		var (
			eqEnc  []byte
			ranges []valuePredicate
		)
		for _, p := range preds[colName] {
			if p.op != "=" {
				ranges = append(ranges, p)
				continue
			}
			enc, err := EncodeKeyTuple([]Column{col}, []Value{p.val})
			if err != nil {
				return indexPlan{}, false, err
			}
			if eqEnc == nil {
				eqEnc = enc
			} else if !bytes.Equal(eqEnc, enc) {
				plan.empty = true
				plan.fixed++
				return plan, true, nil
			}
		}
		if eqEnc != nil {
			prefix = append(prefix, eqEnc...)
			plan.fixed++
			usable = true
			continue
		}
		if len(ranges) > 0 {
			base := prefix
			// Semua perbandingan terhadap konstanta non-NULL tidak cocok
			// dengan entri NULL (tag 0x00), jadi lewati NULL sejak awal.
			lower = append(append([]byte(nil), base...), 0x01)
			upper = PrefixEnd(base)
			for _, p := range ranges {
				enc, err := EncodeKeyTuple([]Column{col}, []Value{p.val})
				if err != nil {
					return indexPlan{}, false, err
				}
				full := make([]byte, 0, len(base)+len(enc))
				full = append(full, base...)
				full = append(full, enc...)
				var candLower, candUpper []byte
				switch p.op {
				case ">":
					candLower = PrefixEnd(full)
				case ">=":
					candLower = full
				case "<":
					candUpper = full
				case "<=":
					candUpper = PrefixEnd(full)
				}
				if candLower != nil && bytes.Compare(candLower, lower) > 0 {
					lower = candLower
				}
				if candUpper != nil && bytes.Compare(candUpper, upper) < 0 {
					upper = candUpper
				}
			}
			plan.hasRange = true
			usable = true
			rangeUsed = true
			break
		}
		break
	}
	if !usable {
		return indexPlan{}, false, nil
	}
	if !rangeUsed {
		lower = prefix
		upper = PrefixEnd(prefix)
	}
	if upper != nil && bytes.Compare(lower, upper) >= 0 {
		plan.empty = true
		return plan, true, nil
	}
	plan.lower = lower
	plan.upper = upper
	return plan, true, nil
}

// scanIndexPlan memindai entri indeks dalam rentang rencana, mengambil
// barisnya, dan memvalidasi konsistensi kunci indeks terhadap payload.
func (s *Session) scanIndexPlan(ctx context.Context, table Table, plan indexPlan) ([]tableRow, error) {
	if plan.empty {
		return nil, nil
	}
	scanner, ok := s.store.(RangeScanner)
	if !ok {
		return nil, errs.New("IC3012", "store tidak mendukung range scan indeks", nil)
	}
	prefix, err := EncodeIndexPrefix(plan.index.ID)
	if err != nil {
		return nil, err
	}
	rows := make([]tableRow, 0, 16)
	err = scanner.ScanRange(ctx, plan.lower, plan.upper, func(key, value []byte) (bool, error) {
		if !bytes.HasPrefix(key, prefix) {
			return false, errs.New("IC1003", "kunci hasil scan indeks di luar prefix indeks", nil)
		}
		if len(value) != 1 || value[0] != indexEntryFormatVersion {
			return false, errs.New("IC1003", "payload entri indeks tidak valid", nil)
		}
		_, loc, err := ParseIndexEntryKey(table, plan.index, key)
		if err != nil {
			return false, err
		}
		row, found, err := s.mapper.GetRow(ctx, table, loc)
		if err != nil {
			return false, err
		}
		if !found {
			return false, errs.New("IC1003", "entri indeks menunjuk baris yang hilang", nil)
		}
		if table.PrimaryKey != nil {
			want, err := MakePrimaryKeyLocator(table, row)
			if err != nil {
				return false, err
			}
			if loc.Kind != LocatorPrimaryKey || !bytes.Equal(loc.KeyTuple, want.KeyTuple) {
				return false, errs.New("IC1003", "locator entri indeks tidak cocok dengan primary key baris", nil)
			}
		} else if loc.Kind != LocatorRowID {
			return false, errs.New("IC1003", "locator entri indeks tidak cocok dengan tabel tanpa primary key", nil)
		}
		wantKey, err := IndexEntryKey(table, plan.index, row, loc)
		if err != nil {
			return false, err
		}
		if !bytes.Equal(wantKey, key) {
			return false, errs.New("IC1003", "entri indeks tidak cocok dengan nilai baris", nil)
		}
		rows = append(rows, tableRow{loc: loc, vals: row})
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	// Kembalikan urutan clustered tabel agar hasil scan konsisten dengan
	// scan penuh (urutan akhir query tetap ditentukan ORDER BY).
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i].loc, rows[j].loc
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Kind == LocatorPrimaryKey {
			return bytes.Compare(a.KeyTuple, b.KeyTuple) < 0
		}
		return a.RowID < b.RowID
	})
	return rows, nil
}
