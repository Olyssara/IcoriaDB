package sql

import (
	"strconv"
	"strings"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// ResultColumn metadata satu kolom hasil pernyataan prepared. Type dengan
// Kind DataTypeUnknown dipakai bila tipe tidak dapat ditentukan secara
// statis (misalnya ekspresi kompleks atau parameter tanpa deklarasi).
type ResultColumn struct {
	Name string
	Type ColumnType
}

// Describe mengembalikan metadata kolom hasil tanpa mengeksekusi
// pernyataan. Untuk pernyataan tanpa baris hasil (DML tanpa RETURNING)
// hasilnya nil. Tipe kolom yang tidak dapat ditentukan statis dibiarkan
// DataTypeUnknown agar lapisan protokol memakai representasi teks.
func (p *PreparedStatement) Describe() ([]ResultColumn, error) {
	return p.DescribeWithParameterTypes(nil)
}

// DescribeWithParameterTypes seperti Describe tetapi memakai tipe parameter
// pengganti (misalnya OID dari Parse Extended Query) untuk menyelesaikan
// tipe kolom yang bergantung pada parameter. Bila paramTypes nil atau
// panjangnya tidak sama dengan ParameterCount, tipe deklarasi prepared
// statement dipakai.
func (p *PreparedStatement) DescribeWithParameterTypes(paramTypes []ColumnType) ([]ResultColumn, error) {
	if p == nil || p.session == nil || p.stmt == nil {
		return nil, errs.New("IC2004", "prepared statement belum diinisialisasi", nil)
	}
	p.session.mu.Lock()
	defer p.session.mu.Unlock()
	types := p.paramTypes
	if paramTypes != nil {
		if len(paramTypes) != p.paramCount {
			return nil, errs.New("IC2004", "jumlah tipe parameter describe tidak cocok", nil)
		}
		types = paramTypes
	}
	defer p.session.useTxnCatalogForDescribe()()
	return describeStatement(p.session, p.stmt, types)
}

// Describe mengembalikan metadata kolom hasil sebuah AST pernyataan tanpa
// mengeksekusinya. Dipakai Simple Query untuk mengisi RowDescription secara
// statis meskipun hasil tidak memiliki baris.
func (s *Session) Describe(stmt Statement) ([]ResultColumn, error) {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	defer s.useTxnCatalogForDescribe()()
	cols, err := s.describe(stmt)
	return cols, NormalizeError(err)
}

// useTxnCatalogForDescribe memilih katalog transaksi selama inferensi dan
// deskripsi. Pemanggil wajib memulihkannya sebelum melepas kunci Session.
func (s *Session) useTxnCatalogForDescribe() func() {
	if s == nil || s.txn == nil || s.txn.cat == nil {
		return func() {}
	}
	original := s.catalog
	s.catalog = s.txn.cat
	return func() { s.catalog = original }
}

func (s *Session) describe(stmt Statement) ([]ResultColumn, error) {
	if s == nil || s.catalog == nil || s.store == nil {
		return nil, errs.New("IC2004", "Session belum diinisialisasi", nil)
	}
	if stmt == nil {
		return nil, nil
	}
	return describeStatement(s, stmt, nil)
}

func describeStatement(s *Session, stmt Statement, paramTypes []ColumnType) ([]ResultColumn, error) {
	switch st := stmt.(type) {
	case *ConfigStmt:
		if !st.Show {
			return nil, nil
		}
		name := st.Name
		if strings.EqualFold(name, "transaction_isolation") {
			name = "transaction_isolation"
		} else if key, _, ok := s.sessionSettingCaseFold(name); ok {
			name = key
		}
		return []ResultColumn{{Name: name, Type: ColumnType{Kind: DataText}}}, nil
	case *SelectStmt:
		bindings, err := s.describeBindings(st.From)
		if err != nil {
			return nil, err
		}
		return describeProjection(st.Items, bindings, paramTypes)
	case *InsertStmt:
		if len(st.Returning) == 0 {
			return nil, nil
		}
		return describeReturningTable(s, st.Table, "", st.Returning, paramTypes)
	case *UpdateStmt:
		if len(st.Returning) == 0 {
			return nil, nil
		}
		return describeReturningTable(s, st.Table, st.Alias, st.Returning, paramTypes)
	case *DeleteStmt:
		if len(st.Returning) == 0 {
			return nil, nil
		}
		return describeReturningTable(s, st.Table, st.Alias, st.Returning, paramTypes)
	default:
		return nil, nil
	}
}

func describeReturningTable(s *Session, table QualifiedName, alias string, items []SelectItem, paramTypes []ColumnType) ([]ResultColumn, error) {
	t, ok := s.virtualTable(table)
	if !ok {
		t, ok = s.catalog.LookupTable(table)
	}
	if !ok {
		return nil, errs.New("IC3002", "tabel tidak ada: "+strings.Join(table, "."), nil)
	}
	b := newBinding(TableRef{Name: table, Alias: alias}, t)
	return describeProjection(items, []binding{b}, paramTypes)
}

// InferParameterTypes menebak tipe tiap parameter dari konteks pernyataan
// (perbandingan kolom, nilai INSERT/UPDATE, CAST, LIMIT/OFFSET, dan fungsi
// bawaan). Tipe deklarasi prepared statement selalu menang. Entri yang tidak
// dapat disimpulkan bernilai DataTypeUnknown.
func (p *PreparedStatement) InferParameterTypes() []ColumnType {
	if p == nil || p.stmt == nil || p.paramCount == 0 {
		return nil
	}
	out := make([]ColumnType, p.paramCount)
	for i, ct := range p.paramTypes {
		if i < len(out) && ct.Kind != DataTypeUnknown {
			out[i] = ct
		}
	}
	if p.session != nil {
		p.session.mu.Lock()
		defer p.session.mu.Unlock()
	}
	// Parse dan Describe harus melihat DDL transaksi yang sama agar klien
	// memilih enkoder Bind yang sesuai, termasuk sebelum COMMIT.
	defer p.session.useTxnCatalogForDescribe()()
	pi := &paramTypeInferrer{session: p.session, types: out}
	switch st := p.stmt.(type) {
	case *SelectStmt:
		if pi.session != nil {
			if bindings, err := pi.session.describeBindings(st.From); err == nil {
				pi.bindings = bindings
			}
		}
		pi.walkSelect(st)
	case *InsertStmt:
		pi.walkInsert(st)
	case *UpdateStmt:
		pi.walkUpdate(st)
	case *DeleteStmt:
		pi.walkDelete(st)
	}
	return out
}

type paramTypeInferrer struct {
	session  *Session
	bindings []binding
	types    []ColumnType
}

func (pi *paramTypeInferrer) assignParam(e Expr, ct ColumnType) {
	if ct.Kind == DataTypeUnknown {
		return
	}
	lit, ok := e.(*Literal)
	if !ok || lit.Kind != LiteralParameter || !strings.HasPrefix(lit.Value, "$") {
		return
	}
	n, err := strconv.Atoi(lit.Value[1:])
	if err != nil || n < 1 || n > len(pi.types) {
		return
	}
	if pi.types[n-1].Kind == DataTypeUnknown {
		pi.types[n-1] = ct
	}
}

func (pi *paramTypeInferrer) exprType(e Expr) ColumnType {
	return inferExprType(e, pi.bindings, pi.types)
}

func boolColumnType() ColumnType    { return ColumnType{Kind: DataBool} }
func textColumnType() ColumnType    { return ColumnType{Kind: DataText} }
func intColumnType() ColumnType     { return ColumnType{Kind: DataInt} }
func numericColumnType() ColumnType { return ColumnType{Kind: DataNumeric} }

func (pi *paramTypeInferrer) walkSelect(st *SelectStmt) {
	for _, from := range st.From {
		for _, join := range from.Joins {
			pi.walk(join.On, boolColumnType())
		}
	}
	for _, item := range st.Items {
		pi.walk(item.Expr, ColumnType{})
	}
	pi.walk(st.Where, boolColumnType())
	for _, e := range st.GroupBy {
		pi.walk(e, ColumnType{})
	}
	pi.walk(st.Having, boolColumnType())
	for _, ob := range st.OrderBy {
		pi.walk(ob.Expr, ColumnType{})
	}
	pi.walk(st.Limit, intColumnType())
	pi.walk(st.Offset, intColumnType())
}

func (pi *paramTypeInferrer) walkInsert(st *InsertStmt) {
	if pi.session != nil && st != nil {
		if t, ok := pi.session.catalog.LookupTable(st.Table); ok {
			if idxs, err := insertColumnIndices(t, st.Columns); err == nil {
				for _, row := range st.Rows {
					for j, expr := range row {
						expected := ColumnType{}
						if j < len(idxs) && idxs[j] >= 0 && idxs[j] < len(t.Columns) {
							if ct, err := columnType(t.Columns[idxs[j]]); err == nil {
								expected = ct
							}
						}
						pi.walk(expr, expected)
					}
				}
			}
			if len(st.Returning) > 0 {
				pi.bindings = []binding{dmlBinding(t, "")}
				for _, item := range st.Returning {
					pi.walk(item.Expr, ColumnType{})
				}
			}
		}
	}
}

func (pi *paramTypeInferrer) walkUpdate(st *UpdateStmt) {
	if pi.session == nil || st == nil {
		return
	}
	t, ok := pi.session.catalog.LookupTable(st.Table)
	if !ok {
		for _, a := range st.Assignments {
			pi.walk(a.Value, ColumnType{})
		}
		pi.walk(st.Where, boolColumnType())
		return
	}
	pi.bindings = []binding{dmlBinding(t, st.Alias)}
	for _, a := range st.Assignments {
		expected := ColumnType{}
		if idx, err := assignmentColumnIndex(t, st.Alias, a.Target); err == nil && idx >= 0 && idx < len(t.Columns) {
			if ct, err := columnType(t.Columns[idx]); err == nil {
				expected = ct
			}
		}
		pi.walk(a.Value, expected)
	}
	pi.walk(st.Where, boolColumnType())
	for _, item := range st.Returning {
		pi.walk(item.Expr, ColumnType{})
	}
}

func (pi *paramTypeInferrer) walkDelete(st *DeleteStmt) {
	if pi.session == nil || st == nil {
		return
	}
	if t, ok := pi.session.catalog.LookupTable(st.Table); ok {
		pi.bindings = []binding{dmlBinding(t, st.Alias)}
	}
	pi.walk(st.Where, boolColumnType())
	for _, item := range st.Returning {
		pi.walk(item.Expr, ColumnType{})
	}
}

func (pi *paramTypeInferrer) walk(e Expr, expected ColumnType) {
	if e == nil {
		return
	}
	pi.assignParam(e, expected)
	switch v := e.(type) {
	case *Literal, *ColumnRef, *Star:
	case *CastExpr:
		if ct, err := ParseTypeName(v.Type); err == nil {
			pi.walk(v.Expr, ct)
		} else {
			pi.walk(v.Expr, ColumnType{})
		}
	case *UnaryExpr:
		op := strings.ToUpper(v.Op)
		if op == "NOT" {
			pi.walk(v.Expr, boolColumnType())
			return
		}
		if expected.Kind == DataTypeUnknown {
			expected = pi.exprType(v.Expr)
		}
		pi.walk(v.Expr, expected)
	case *BinaryExpr:
		pi.walkBinary(v, expected)
	case *IsExpr:
		if strings.EqualFold(v.What, "TRUE") || strings.EqualFold(v.What, "FALSE") || strings.EqualFold(v.What, "UNKNOWN") {
			pi.walk(v.Expr, boolColumnType())
		} else {
			pi.walk(v.Expr, ColumnType{})
		}
	case *BetweenExpr:
		bt := pi.exprType(v.Expr)
		if bt.Kind == DataTypeUnknown {
			if lt := pi.exprType(v.Low); lt.Kind != DataTypeUnknown {
				bt = lt
			} else if ht := pi.exprType(v.High); ht.Kind != DataTypeUnknown {
				bt = ht
			}
		}
		pi.walk(v.Expr, bt)
		pi.walk(v.Low, bt)
		pi.walk(v.High, bt)
	case *InExpr:
		bt := pi.exprType(v.Expr)
		if bt.Kind == DataTypeUnknown {
			for _, item := range v.List {
				if t := pi.exprType(item); t.Kind != DataTypeUnknown {
					bt = t
					break
				}
			}
		}
		pi.walk(v.Expr, bt)
		for _, item := range v.List {
			pi.walk(item, bt)
		}
	case *LikeExpr:
		pi.walk(v.Expr, textColumnType())
		pi.walk(v.Pattern, textColumnType())
	case *FuncCall:
		pi.walkFunc(v)
	}
}

func (pi *paramTypeInferrer) walkBinary(v *BinaryExpr, expected ColumnType) {
	op := strings.ToUpper(v.Op)
	switch op {
	case "AND", "OR":
		pi.walk(v.Left, boolColumnType())
		pi.walk(v.Right, boolColumnType())
	case "=", "<>", "!=", "<", "<=", ">", ">=":
		lt := pi.exprType(v.Left)
		rt := pi.exprType(v.Right)
		if lt.Kind == DataTypeUnknown {
			lt = rt
		}
		if rt.Kind == DataTypeUnknown {
			rt = lt
		}
		pi.walk(v.Left, lt)
		pi.walk(v.Right, rt)
	case "||":
		t := textColumnType()
		pi.walk(v.Left, t)
		pi.walk(v.Right, t)
	default:
		lt := pi.exprType(v.Left)
		rt := pi.exprType(v.Right)
		if lt.Kind == DataTypeUnknown {
			lt = rt
		}
		if rt.Kind == DataTypeUnknown {
			rt = lt
		}
		if lt.Kind == DataTypeUnknown && (expected.Kind == DataInt || expected.Kind == DataNumeric) {
			lt, rt = expected, expected
		}
		pi.walk(v.Left, lt)
		pi.walk(v.Right, rt)
	}
}

func (pi *paramTypeInferrer) walkFunc(v *FuncCall) {
	name := strings.ToLower(v.Name)
	switch name {
	case "lower", "upper", "trim", "substring", "concat":
		for _, a := range v.Args {
			pi.walk(a, textColumnType())
		}
	case "length", "char_length":
		if len(v.Args) > 0 {
			pi.walk(v.Args[0], textColumnType())
		}
	case "abs":
		if len(v.Args) > 0 {
			pi.walk(v.Args[0], numericColumnType())
		}
	case "round":
		if len(v.Args) > 0 {
			pi.walk(v.Args[0], numericColumnType())
		}
		if len(v.Args) > 1 {
			pi.walk(v.Args[1], intColumnType())
		}
	case "coalesce":
		var known ColumnType
		for _, a := range v.Args {
			if t := pi.exprType(a); t.Kind != DataTypeUnknown {
				known = t
				break
			}
		}
		for _, a := range v.Args {
			pi.walk(a, known)
		}
	default:
		for _, a := range v.Args {
			pi.walk(a, ColumnType{})
		}
	}
}

// describeBindings membangun metadata binding FROM tanpa memindai data.
func (s *Session) describeBindings(from []FromClause) ([]binding, error) {
	total := 0
	for _, clause := range from {
		total += 1 + len(clause.Joins)
	}
	out := make([]binding, 0, total)
	for _, clause := range from {
		t, ok := s.virtualTable(clause.Base.Name)
		if !ok {
			t, ok = s.catalog.LookupTable(clause.Base.Name)
		}
		if !ok {
			return nil, errs.New("IC3002", "tabel tidak ada: "+strings.Join(clause.Base.Name, "."), nil)
		}
		out = append(out, newBinding(clause.Base, t))
		for _, join := range clause.Joins {
			jt, ok := s.virtualTable(join.Table.Name)
			if !ok {
				jt, ok = s.catalog.LookupTable(join.Table.Name)
			}
			if !ok {
				return nil, errs.New("IC3002", "tabel tidak ada: "+strings.Join(join.Table.Name, "."), nil)
			}
			out = append(out, newBinding(join.Table, jt))
		}
	}
	return out, nil
}

func describeProjection(items []SelectItem, bindings []binding, paramTypes []ColumnType) ([]ResultColumn, error) {
	layout, err := buildProjectionLayout(items, bindings)
	if err != nil {
		return nil, err
	}
	out := make([]ResultColumn, len(layout))
	for i, spec := range layout {
		out[i].Name = spec.name
		if spec.star {
			out[i].Type = bindingColumnType(bindings, spec.colIdx)
			continue
		}
		out[i].Type = inferExprType(spec.expr, bindings, paramTypes)
	}
	return out, nil
}

func bindingColumnType(bindings []binding, colIdx int) ColumnType {
	offset := 0
	for _, b := range bindings {
		n := len(b.columns)
		if colIdx >= offset && colIdx < offset+n {
			j := colIdx - offset
			if j < len(b.types) {
				return b.types[j]
			}
			return ColumnType{}
		}
		offset += n
	}
	return ColumnType{}
}

func resolveBindingColumnType(bindings []binding, parts []string) ColumnType {
	if len(parts) == 0 {
		return ColumnType{}
	}
	colName := parts[len(parts)-1]
	qualifier := ""
	if len(parts) > 1 {
		qualifier = strings.Join(parts[:len(parts)-1], ".")
	}
	found := -1
	foundType := ColumnType{}
	offset := 0
	for _, b := range bindings {
		if qualifier != "" && qualifier != b.alias && qualifier != b.object && qualifier != b.full {
			offset += len(b.columns)
			continue
		}
		for j, name := range b.columns {
			if name != colName {
				continue
			}
			if found >= 0 {
				return ColumnType{}
			}
			found = offset + j
			if j < len(b.types) {
				foundType = b.types[j]
			}
		}
		offset += len(b.columns)
	}
	if found < 0 {
		return ColumnType{}
	}
	return foundType
}

func inferExprType(e Expr, bindings []binding, paramTypes []ColumnType) ColumnType {
	switch v := e.(type) {
	case nil:
		return ColumnType{}
	case *ColumnRef:
		return resolveBindingColumnType(bindings, v.Parts)
	case *CastExpr:
		if ct, err := ParseTypeName(v.Type); err == nil {
			return ct
		}
		return ColumnType{}
	case *Literal:
		switch v.Kind {
		case LiteralBool:
			return ColumnType{Kind: DataBool}
		case LiteralNumber:
			if _, err := strconv.ParseInt(v.Value, 10, 64); err == nil && !strings.ContainsAny(v.Value, ".eE") {
				return ColumnType{Kind: DataInt}
			}
			return ColumnType{Kind: DataNumeric}
		case LiteralString:
			return ColumnType{Kind: DataText}
		case LiteralParameter:
			if strings.HasPrefix(v.Value, "$") {
				n, err := strconv.Atoi(v.Value[1:])
				if err == nil && n >= 1 && n <= len(paramTypes) {
					return paramTypes[n-1]
				}
			}
		}
		return ColumnType{}
	case *UnaryExpr:
		op := strings.ToUpper(v.Op)
		if op == "NOT" {
			return ColumnType{Kind: DataBool}
		}
		return inferExprType(v.Expr, bindings, paramTypes)
	case *BinaryExpr:
		op := strings.ToUpper(v.Op)
		switch op {
		case "AND", "OR", "=", "<>", "!=", "<", "<=", ">", ">=":
			return ColumnType{Kind: DataBool}
		case "||":
			return ColumnType{Kind: DataText}
		case "+", "-", "*", "/", "%":
			left := inferExprType(v.Left, bindings, paramTypes)
			right := inferExprType(v.Right, bindings, paramTypes)
			if left.Kind == DataNumeric || right.Kind == DataNumeric || op == "/" {
				return ColumnType{Kind: DataNumeric}
			}
			if left.Kind == DataInt && right.Kind == DataInt {
				return ColumnType{Kind: DataInt}
			}
			if left.Kind == DataInt || right.Kind == DataInt {
				return ColumnType{}
			}
		}
		return ColumnType{}
	case *IsExpr, *BetweenExpr, *InExpr, *LikeExpr:
		return ColumnType{Kind: DataBool}
	case *FuncCall:
		name := strings.ToLower(v.Name)
		switch name {
		case "version", "current_database", "current_user":
			return ColumnType{Kind: DataText}
		case "count", "length", "char_length":
			return ColumnType{Kind: DataInt}
		case "sum", "avg":
			return ColumnType{Kind: DataNumeric}
		case "lower", "upper", "concat", "substring", "trim":
			return ColumnType{Kind: DataText}
		case "now", "current_timestamp", "current_date":
			return ColumnType{Kind: DataTimestamp}
		case "min", "max", "coalesce", "abs", "round":
			if len(v.Args) > 0 {
				return inferExprType(v.Args[0], bindings, paramTypes)
			}
		}
	}
	return ColumnType{}
}
