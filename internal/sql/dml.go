package sql

import (
	"context"
	"fmt"
	"strings"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// dmlExec menjalankan satu pernyataan DML dengan cache scan tabel agar
// validasi constraint (terutama foreign key) tidak memindai tabel yang
// sama berulang kali.
type dmlExec struct {
	session *Session
	ctx     context.Context
	ec      *evalCtx
	cache   map[uint64][]tableRow
}

func (s *Session) newDMLExec(ctx context.Context, params []Value) *dmlExec {
	return &dmlExec{
		session: s,
		ctx:     ctx,
		ec:      &evalCtx{params: params},
		cache:   make(map[uint64][]tableRow),
	}
}

func (d *dmlExec) lookupTable(name QualifiedName) (Table, error) {
	if len(name) == 2 && (strings.EqualFold(name[0], "pg_catalog") || strings.EqualFold(name[0], "information_schema")) {
		return Table{}, errs.New("IC3001", "DML pada schema sistem tidak diizinkan", nil)
	}
	table, ok := d.session.catalog.LookupTable(name)
	if !ok {
		return Table{}, errs.New("IC3002", "tabel tidak ada: "+strings.Join(name, "."), nil)
	}
	return table, nil
}

func (d *dmlExec) loadRows(table Table) ([]tableRow, error) {
	if rows, ok := d.cache[table.ID]; ok {
		return rows, nil
	}
	rows, err := d.session.scanRowsForTable(d.ctx, table)
	if err != nil {
		return nil, err
	}
	d.cache[table.ID] = rows
	return rows, nil
}

func dmlBinding(table Table, alias string) binding {
	return newBinding(TableRef{Name: table.Name, Alias: alias}, table)
}

func rowEnvForTable(table Table, alias string, vals []Value) *rowEnv {
	return &rowEnv{
		bindings: []binding{dmlBinding(table, alias)},
		vals:     vals,
	}
}

func cloneValues(vals []Value) []Value {
	out := make([]Value, len(vals))
	for i := range vals {
		out[i] = vals[i].Clone()
	}
	return out
}

// parseStoredExpr mem-parse ekspresi SQL yang tersimpan di katalog
// (DEFAULT/CHECK) menjadi AST.
func parseStoredExpr(src, what string) (Expr, error) {
	stmts, err := Parse("SELECT "+src, Postgres)
	if err != nil {
		return nil, errs.New("IC1003", "ekspresi "+what+" katalog korup", err)
	}
	if len(stmts) != 1 {
		return nil, errs.New("IC1003", "ekspresi "+what+" katalog tidak tunggal", nil)
	}
	sel, ok := stmts[0].(*SelectStmt)
	if !ok || len(sel.Items) != 1 || len(sel.From) != 0 || sel.Where != nil {
		return nil, errs.New("IC1003", "ekspresi "+what+" katalog tidak valid", nil)
	}
	expr := sel.Items[0].Expr
	if expr == nil {
		return nil, errs.New("IC1003", "ekspresi "+what+" katalog kosong", nil)
	}
	if containsAggregate(expr) {
		return nil, errs.New("IC1003", "ekspresi "+what+" katalog memuat agregat", nil)
	}
	return expr, nil
}

func validateNoAggregate(e Expr, clause string) error {
	if containsAggregate(e) {
		return errs.New("IC3001", "agregat tidak diizinkan di "+clause, nil)
	}
	return nil
}

func coerceColumnValue(col Column, v Value) (Value, error) {
	ct, err := ParseTypeName(col.Type)
	if err != nil {
		return Value{}, err
	}
	out, err := CastValue(v, ct)
	if err != nil {
		return Value{}, fmt.Errorf("kolom %s: %w", col.Name, err)
	}
	return out, nil
}

func (d *dmlExec) evalDefaultValue(col Column) (Value, error) {
	if col.Default == "" {
		return NullValue(), nil
	}
	expr, err := parseStoredExpr(col.Default, "DEFAULT "+col.Name)
	if err != nil {
		return Value{}, err
	}
	// Ekspresi katalog tidak boleh membaca parameter bind pernyataan DML.
	v, err := evalExpr(expr, nil, &evalCtx{})
	if err != nil {
		return Value{}, fmt.Errorf("DEFAULT kolom %s: %w", col.Name, err)
	}
	return coerceColumnValue(col, v)
}

// evalAssignmentExpr mengevaluasi nilai INSERT/UPDATE untuk satu kolom,
// termasuk DEFAULT dan koersi tipe kolom.
func (d *dmlExec) evalAssignmentExpr(col Column, e Expr, env *rowEnv) (Value, error) {
	if lit, ok := e.(*Literal); ok && lit.Kind == LiteralDefault {
		return d.evalDefaultValue(col)
	}
	if err := validateNoAggregate(e, "nilai DML"); err != nil {
		return Value{}, err
	}
	v, err := evalExpr(e, env, d.ec)
	if err != nil {
		return Value{}, err
	}
	return coerceColumnValue(col, v)
}

func insertColumnIndices(table Table, names []string) ([]int, error) {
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
			return nil, errs.New("IC3003", "kolom INSERT duplikat: "+name, nil)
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

// assignmentColumnIndex memvalidasi target kolom UPDATE terhadap binding
// tabel/alias.
func assignmentColumnIndex(table Table, alias string, ref *ColumnRef) (int, error) {
	if ref == nil || len(ref.Parts) == 0 {
		return 0, errs.New("IC3003", "target UPDATE kosong", nil)
	}
	env := nullRowEnv([]binding{dmlBinding(table, alias)})
	return env.resolveColumn(ref.Parts)
}

func columnValueIndices(table Table, names []string) ([]int, error) {
	idx := make(map[string]int, len(table.Columns))
	for i, c := range table.Columns {
		idx[c.Name] = i
	}
	out := make([]int, len(names))
	for i, name := range names {
		j, ok := idx[name]
		if !ok {
			return nil, errs.New("IC1003", "kolom constraint "+name+" tidak ada di katalog", nil)
		}
		out[i] = j
	}
	return out, nil
}

func tupleKeyAt(vals []Value, idxs []int) (string, bool, error) {
	selected := make([]Value, len(idxs))
	for i, idx := range idxs {
		if idx < 0 || idx >= len(vals) {
			return "", false, errs.New("IC1003", "indeks kolom constraint tidak valid", nil)
		}
		if vals[idx].IsNull() {
			return "", true, nil
		}
		selected[i] = vals[idx]
	}
	key, err := groupValuesKey(selected)
	if err != nil {
		return "", false, err
	}
	return key, false, nil
}

func encodeKeyAt(table Table, cols []string, row []Value) ([]byte, bool, error) {
	colDefs := make([]Column, len(cols))
	vals := make([]Value, len(cols))
	idx := make(map[string]int, len(table.Columns))
	for i, c := range table.Columns {
		idx[c.Name] = i
	}
	for i, name := range cols {
		j, ok := idx[name]
		if !ok {
			return nil, false, errs.New("IC1003", "kolom constraint "+name+" tidak ada di katalog", nil)
		}
		if row[j].IsNull() {
			return nil, true, nil
		}
		colDefs[i] = table.Columns[j]
		vals[i] = row[j]
	}
	key, err := EncodeKeyTuple(colDefs, vals)
	if err != nil {
		return nil, false, err
	}
	return key, false, nil
}

func constraintLabel(name string, cols []string) string {
	if name != "" {
		return name
	}
	return "(" + strings.Join(cols, ", ") + ")"
}

func tableLabel(table Table) string {
	return strings.Join(table.Name, ".")
}

func validateNotNull(table Table, rows []tableRow) error {
	for i, row := range rows {
		if len(row.vals) != len(table.Columns) {
			return errs.New("IC3010", "jumlah nilai tidak sama dengan kolom tabel", nil)
		}
		for j, col := range table.Columns {
			if col.NotNull && row.vals[j].IsNull() {
				return errs.New("IC3007", fmt.Sprintf("kolom %s.%s baris %d tidak boleh NULL", tableLabel(table), col.Name, i), nil)
			}
		}
	}
	return nil
}

func assignPrimaryKeyLocators(table Table, rows []tableRow) error {
	if table.PrimaryKey == nil {
		return nil
	}
	for i := range rows {
		loc, err := MakePrimaryKeyLocator(table, rows[i].vals)
		if err != nil {
			return err
		}
		rows[i].loc = loc
	}
	return nil
}

func validateUniqueConstraints(table Table, rows []tableRow) error {
	if table.PrimaryKey != nil {
		seen := make(map[string]struct{}, len(rows))
		for _, row := range rows {
			key := string(row.loc.KeyTuple)
			if _, dup := seen[key]; dup {
				return errs.New("IC3005", fmt.Sprintf("duplikat primary key %s pada tabel %s", constraintLabel(table.PrimaryKey.Name, table.PrimaryKey.Columns), tableLabel(table)), nil)
			}
			seen[key] = struct{}{}
		}
	}
	checkUnique := func(name string, cols []string) error {
		seen := make(map[string]struct{}, len(rows))
		for _, row := range rows {
			key, hasNull, err := encodeKeyAt(table, cols, row.vals)
			if err != nil {
				return err
			}
			if hasNull {
				continue
			}
			s := string(key)
			if _, dup := seen[s]; dup {
				return errs.New("IC3005", fmt.Sprintf("duplikat unique %s pada tabel %s", constraintLabel(name, cols), tableLabel(table)), nil)
			}
			seen[s] = struct{}{}
		}
		return nil
	}
	for _, u := range table.Uniques {
		if err := checkUnique(u.Name, u.Columns); err != nil {
			return err
		}
	}
	for _, idx := range table.Indexes {
		if !idx.Unique {
			continue
		}
		if err := checkUnique(idx.Name, idx.Columns); err != nil {
			return err
		}
	}
	return nil
}

func validateCheckConstraints(table Table, rows []tableRow, ec *evalCtx) error {
	for _, chk := range table.Checks {
		expr, err := parseStoredExpr(chk.Expr, "CHECK")
		if err != nil {
			return err
		}
		label := chk.Name
		if label == "" {
			label = chk.Expr
		}
		for i, row := range rows {
			env := rowEnvForTable(table, "", row.vals)
			v, err := evalExpr(expr, env, ec)
			if err != nil {
				return fmt.Errorf("check %s baris %d: %w", label, i, err)
			}
			if v.IsNull() {
				continue
			}
			if v.Kind != ValueBool {
				return errs.New("IC3010", "constraint CHECK "+label+" harus bertipe BOOLEAN", nil)
			}
			if !v.Bool {
				return errs.New("IC3008", fmt.Sprintf("pelanggaran check %s pada tabel %s baris %d", label, tableLabel(table), i), nil)
			}
		}
	}
	return nil
}

func buildTupleSet(table Table, cols []string, rows []tableRow) (map[string]struct{}, error) {
	idxs, err := columnValueIndices(table, cols)
	if err != nil {
		return nil, err
	}
	set := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if len(row.vals) != len(table.Columns) {
			return nil, errs.New("IC3010", "jumlah nilai tidak sama dengan kolom tabel", nil)
		}
		key, hasNull, err := tupleKeyAt(row.vals, idxs)
		if err != nil {
			return nil, err
		}
		if !hasNull {
			set[key] = struct{}{}
		}
	}
	return set, nil
}

func fkLabel(fk ForeignKey, child Table) string {
	if fk.Name != "" {
		return fk.Name
	}
	return strings.Join(child.Name, ".") + "(" + strings.Join(fk.Columns, ", ") + ")"
}

// validateLocalForeignKeys memastikan setiap baris tabel target yang
// memiliki nilai FK non-NULL cocok dengan baris induk. Bila induk adalah
// tabel itu sendiri, finalRows dipakai sebagai state induk.
func (d *dmlExec) validateLocalForeignKeys(table Table, finalRows []tableRow) error {
	for _, fk := range table.ForeignKeys {
		parent, ok := d.session.catalog.LookupTable(fk.Ref)
		if !ok {
			return errs.New("IC1003", "tabel referensi foreign key "+strings.Join(fk.Ref, ".")+" tidak ada di katalog", nil)
		}
		var parentRows []tableRow
		if parent.ID == table.ID {
			parentRows = finalRows
		} else {
			var err error
			parentRows, err = d.loadRows(parent)
			if err != nil {
				return err
			}
		}
		parentSet, err := buildTupleSet(parent, fk.RefColumns, parentRows)
		if err != nil {
			return err
		}
		localIdxs, err := columnValueIndices(table, fk.Columns)
		if err != nil {
			return err
		}
		for i, row := range finalRows {
			key, hasNull, err := tupleKeyAt(row.vals, localIdxs)
			if err != nil {
				return err
			}
			if hasNull {
				continue
			}
			if _, ok := parentSet[key]; !ok {
				return errs.New("IC3006", fmt.Sprintf("pelanggaran foreign key %s pada tabel %s baris %d", fkLabel(fk, table), tableLabel(table), i), nil)
			}
		}
	}
	return nil
}

// validateReferencingForeignKeys memeriksa tabel lain (dan tabel sendiri)
// yang mereferensikan tabel target agar tidak ada baris anak yatim setelah
// perubahan state target.
func (d *dmlExec) validateReferencingForeignKeys(target Table, finalRows []tableRow) error {
	for _, child := range d.session.catalog.Tables() {
		for _, fk := range child.ForeignKeys {
			if tableKey(fk.Ref) != tableKey(target.Name) {
				continue
			}
			var childRows []tableRow
			if child.ID == target.ID {
				childRows = finalRows
			} else {
				var err error
				childRows, err = d.loadRows(child)
				if err != nil {
					return err
				}
			}
			parentSet, err := buildTupleSet(target, fk.RefColumns, finalRows)
			if err != nil {
				return err
			}
			localIdxs, err := columnValueIndices(child, fk.Columns)
			if err != nil {
				return err
			}
			for i, row := range childRows {
				key, hasNull, err := tupleKeyAt(row.vals, localIdxs)
				if err != nil {
					return err
				}
				if hasNull {
					continue
				}
				if _, ok := parentSet[key]; !ok {
					return errs.New("IC3006", fmt.Sprintf("pelanggaran foreign key %s: baris %d tabel %s merujuk %s yang tidak ada", fkLabel(fk, child), i, tableLabel(child), tableLabel(target)), nil)
				}
			}
		}
	}
	return nil
}

func (d *dmlExec) validateTableRows(table Table, finalRows []tableRow) error {
	if err := validateNotNull(table, finalRows); err != nil {
		return err
	}
	if err := assignPrimaryKeyLocators(table, finalRows); err != nil {
		return err
	}
	if err := validateUniqueConstraints(table, finalRows); err != nil {
		return err
	}
	if err := validateCheckConstraints(table, finalRows, &evalCtx{}); err != nil {
		return err
	}
	if err := d.validateLocalForeignKeys(table, finalRows); err != nil {
		return err
	}
	if err := d.validateReferencingForeignKeys(table, finalRows); err != nil {
		return err
	}
	return nil
}

// mutationBatch mengumpulkan puts/deletes satu pernyataan DML agar dapat
// diterapkan atomik dalam satu Store.Apply.
type mutationBatch struct {
	puts    []KeyValue
	deletes [][]byte
}

func (b *mutationBatch) putRow(table Table, loc RowLocator, vals []Value) error {
	key, err := RowKeyFor(table.ID, loc)
	if err != nil {
		return err
	}
	payload, err := EncodeRow(table.Columns, vals)
	if err != nil {
		return err
	}
	b.puts = append(b.puts, KeyValue{Key: key, Value: payload})
	return nil
}

func (b *mutationBatch) deleteRow(table Table, loc RowLocator) error {
	key, err := RowKeyFor(table.ID, loc)
	if err != nil {
		return err
	}
	b.deletes = append(b.deletes, key)
	return nil
}

func (b *mutationBatch) putIndexes(table Table, vals []Value, loc RowLocator) error {
	for _, idx := range table.Indexes {
		key, err := IndexEntryKey(table, idx, vals, loc)
		if err != nil {
			return err
		}
		b.puts = append(b.puts, KeyValue{Key: key, Value: []byte{indexEntryFormatVersion}})
	}
	return nil
}

func (b *mutationBatch) deleteIndexes(table Table, vals []Value, loc RowLocator) error {
	for _, idx := range table.Indexes {
		key, err := IndexEntryKey(table, idx, vals, loc)
		if err != nil {
			return err
		}
		b.deletes = append(b.deletes, key)
	}
	return nil
}

func (b *mutationBatch) apply(ctx context.Context, store Store) error {
	if len(b.puts) == 0 && len(b.deletes) == 0 {
		return nil
	}
	putSet := make(map[string]struct{}, len(b.puts))
	for _, p := range b.puts {
		putSet[string(p.Key)] = struct{}{}
	}
	deletes := make([][]byte, 0, len(b.deletes))
	seenDel := make(map[string]struct{}, len(b.deletes))
	for _, k := range b.deletes {
		if _, overwritten := putSet[string(k)]; overwritten {
			continue
		}
		if _, dup := seenDel[string(k)]; dup {
			continue
		}
		seenDel[string(k)] = struct{}{}
		deletes = append(deletes, k)
	}
	return store.Apply(ctx, b.puts, deletes)
}

// validateExprColumns memastikan seluruh referensi kolom pada ekspresi
// dapat diresolusikan ke lingkungan baris tanpa mengevaluasi nilainya.
// Dipakai agar kesalahan kolom RETURNING terdeteksi juga saat nol baris
// terdampak.
func validateExprColumns(e Expr, env *rowEnv) error {
	switch v := e.(type) {
	case nil, *Literal, *Star:
		return nil
	case *ColumnRef:
		if env == nil || len(v.Parts) == 0 {
			if len(v.Parts) == 0 {
				return errs.New("IC3003", "referensi kolom kosong", nil)
			}
			return errs.New("IC3003", "referensi kolom tanpa FROM: "+strings.Join(v.Parts, "."), nil)
		}
		_, err := env.resolveColumn(v.Parts)
		return err
	case *UnaryExpr:
		return validateExprColumns(v.Expr, env)
	case *BinaryExpr:
		if err := validateExprColumns(v.Left, env); err != nil {
			return err
		}
		return validateExprColumns(v.Right, env)
	case *IsExpr:
		return validateExprColumns(v.Expr, env)
	case *BetweenExpr:
		if err := validateExprColumns(v.Expr, env); err != nil {
			return err
		}
		if err := validateExprColumns(v.Low, env); err != nil {
			return err
		}
		return validateExprColumns(v.High, env)
	case *InExpr:
		if err := validateExprColumns(v.Expr, env); err != nil {
			return err
		}
		for _, item := range v.List {
			if err := validateExprColumns(item, env); err != nil {
				return err
			}
		}
		return nil
	case *LikeExpr:
		if err := validateExprColumns(v.Expr, env); err != nil {
			return err
		}
		return validateExprColumns(v.Pattern, env)
	case *FuncCall:
		for _, a := range v.Args {
			if err := validateExprColumns(a, env); err != nil {
				return err
			}
		}
		return nil
	case *CastExpr:
		return validateExprColumns(v.Expr, env)
	}
	return nil
}

func (d *dmlExec) buildReturningResult(table Table, alias string, items []SelectItem, rows []tableRow) (*Result, error) {
	if len(items) == 0 {
		return &Result{}, nil
	}
	layout, err := buildProjectionLayout(items, []binding{dmlBinding(table, alias)})
	if err != nil {
		return nil, err
	}
	columns := make([]string, len(layout))
	checkEnv := nullRowEnv([]binding{dmlBinding(table, alias)})
	for i, spec := range layout {
		columns[i] = spec.name
		if !spec.star {
			if err := validateNoAggregate(spec.expr, "RETURNING"); err != nil {
				return nil, err
			}
			if err := validateExprColumns(spec.expr, checkEnv); err != nil {
				return nil, err
			}
		}
	}
	out := make([][]Value, 0, len(rows))
	for _, row := range rows {
		env := rowEnvForTable(table, alias, row.vals)
		vals := make([]Value, len(layout))
		for i, spec := range layout {
			if spec.star {
				if spec.colIdx < 0 || spec.colIdx >= len(env.vals) {
					return nil, errs.New("IC1003", "proyeksi RETURNING tidak konsisten", nil)
				}
				vals[i] = env.vals[spec.colIdx].Clone()
				continue
			}
			v, err := evalExpr(spec.expr, env, d.ec)
			if err != nil {
				return nil, err
			}
			vals[i] = v
		}
		out = append(out, vals)
	}
	return &Result{Columns: columns, Rows: out}, nil
}

func (s *Session) execInsert(ctx context.Context, stmt *InsertStmt, params []Value) (*Result, error) {
	d := s.newDMLExec(ctx, params)
	table, err := d.lookupTable(stmt.Table)
	if err != nil {
		return nil, err
	}
	if len(stmt.Rows) == 0 {
		return nil, errs.New("IC3001", "INSERT memerlukan setidaknya satu baris VALUES", nil)
	}
	colIdxs, err := insertColumnIndices(table, stmt.Columns)
	if err != nil {
		return nil, err
	}
	newRows := make([]tableRow, 0, len(stmt.Rows))
	for ri, exprs := range stmt.Rows {
		if len(exprs) != len(colIdxs) {
			return nil, errs.New("IC3001", fmt.Sprintf("baris VALUES %d memiliki %d nilai, mau %d", ri, len(exprs), len(colIdxs)), nil)
		}
		vals := make([]Value, len(table.Columns))
		provided := make([]bool, len(table.Columns))
		for j, expr := range exprs {
			colIdx := colIdxs[j]
			val, err := d.evalAssignmentExpr(table.Columns[colIdx], expr, nil)
			if err != nil {
				return nil, err
			}
			vals[colIdx] = val
			provided[colIdx] = true
		}
		for i, col := range table.Columns {
			if provided[i] {
				continue
			}
			val, err := d.evalDefaultValue(col)
			if err != nil {
				return nil, err
			}
			vals[i] = val
		}
		newRows = append(newRows, tableRow{vals: vals})
	}
	inserted, batch, err := d.prepareInsertRows(ctx, table, newRows)
	if err != nil {
		return nil, err
	}
	res, err := d.buildReturningResult(table, "", stmt.Returning, inserted)
	if err != nil {
		return nil, err
	}
	if err := batch.apply(ctx, s.store); err != nil {
		return nil, err
	}
	res.RowsAffected = int64(len(newRows))
	return res, nil
}

// prepareInsertRows memvalidasi baris baru terhadap seluruh constraint atas
// state final tabel dan menyiapkan batch mutasi baris+indeks. Batch baru
// diterapkan pemanggil agar dapat membangun hasil RETURNING terlebih dahulu.
func (d *dmlExec) prepareInsertRows(ctx context.Context, table Table, newRows []tableRow) ([]tableRow, *mutationBatch, error) {
	if len(newRows) > 0 {
		reqs := make(map[string]lockRequest)
		if err := addRowUniqueGuards(reqs, table, newRows); err != nil {
			return nil, nil, err
		}
		if err := d.session.addRowForeignKeyGuards(reqs, table, newRows); err != nil {
			return nil, nil, err
		}
		if err := d.session.acquireLockRequests(ctx, reqs); err != nil {
			return nil, nil, err
		}
	}
	existing, err := d.loadRows(table)
	if err != nil {
		return nil, nil, err
	}
	newStart := len(existing)
	finalRows := make([]tableRow, 0, len(existing)+len(newRows))
	finalRows = append(finalRows, existing...)
	finalRows = append(finalRows, newRows...)
	if err := d.validateTableRows(table, finalRows); err != nil {
		return nil, nil, err
	}
	if table.PrimaryKey == nil {
		for i := newStart; i < len(finalRows); i++ {
			id, err := d.session.rowIDs.AllocateRowID(ctx, table.ID)
			if err != nil {
				return nil, nil, err
			}
			loc, err := MakeRowIDLocator(id)
			if err != nil {
				return nil, nil, err
			}
			finalRows[i].loc = loc
		}
	}
	batch := &mutationBatch{}
	for i := newStart; i < len(finalRows); i++ {
		if err := batch.putRow(table, finalRows[i].loc, finalRows[i].vals); err != nil {
			return nil, nil, err
		}
		if err := batch.putIndexes(table, finalRows[i].vals, finalRows[i].loc); err != nil {
			return nil, nil, err
		}
	}
	return finalRows[newStart:], batch, nil
}

type updateChange struct {
	idx int
	old tableRow
}

func (s *Session) execUpdate(ctx context.Context, stmt *UpdateStmt, params []Value) (*Result, error) {
	d := s.newDMLExec(ctx, params)
	table, err := d.lookupTable(stmt.Table)
	if err != nil {
		return nil, err
	}
	if len(stmt.Assignments) == 0 {
		return nil, errs.New("IC3001", "UPDATE memerlukan klausa SET", nil)
	}
	existing, err := d.loadRows(table)
	if err != nil {
		return nil, err
	}
	type assign struct {
		idx  int
		expr Expr
	}
	assigns := make([]assign, 0, len(stmt.Assignments))
	seenCols := make(map[int]struct{}, len(stmt.Assignments))
	for _, a := range stmt.Assignments {
		idx, err := assignmentColumnIndex(table, stmt.Alias, a.Target)
		if err != nil {
			return nil, err
		}
		if _, dup := seenCols[idx]; dup {
			return nil, errs.New("IC3001", "kolom "+table.Columns[idx].Name+" ditetapkan lebih dari sekali", nil)
		}
		seenCols[idx] = struct{}{}
		if err := validateNoAggregate(a.Value, "SET"); err != nil {
			return nil, err
		}
		assigns = append(assigns, assign{idx: idx, expr: a.Value})
	}
	if err := validateNoAggregate(stmt.Where, "WHERE"); err != nil {
		return nil, err
	}

	finalRows := make([]tableRow, len(existing))
	copy(finalRows, existing)
	changes := make([]updateChange, 0, len(existing))
	affected := make([]tableRow, 0, len(existing))
	oldBinding := dmlBinding(table, stmt.Alias)
	for i, old := range existing {
		env := &rowEnv{bindings: []binding{oldBinding}, vals: old.vals}
		if stmt.Where != nil {
			v, err := evalExpr(stmt.Where, env, d.ec)
			if err != nil {
				return nil, err
			}
			ok, err := truthy(v)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		newVals := cloneValues(old.vals)
		for _, a := range assigns {
			val, err := d.evalAssignmentExpr(table.Columns[a.idx], a.expr, env)
			if err != nil {
				return nil, err
			}
			newVals[a.idx] = val
		}
		newLoc := old.loc
		if table.PrimaryKey != nil {
			newLoc, err = MakePrimaryKeyLocator(table, newVals)
			if err != nil {
				return nil, err
			}
		}
		updated := tableRow{loc: newLoc, vals: newVals}
		finalRows[i] = updated
		changes = append(changes, updateChange{idx: i, old: old})
		affected = append(affected, updated)
	}
	res, err := d.buildReturningResult(table, stmt.Alias, stmt.Returning, affected)
	if err != nil {
		return nil, err
	}
	if len(changes) == 0 {
		return res, nil
	}
	oldRows := make([]tableRow, 0, len(changes))
	newRows := make([]tableRow, 0, len(changes))
	for _, ch := range changes {
		oldRows = append(oldRows, ch.old)
		newRows = append(newRows, finalRows[ch.idx])
	}
	reqs := make(map[string]lockRequest)
	if err := addRowExclusiveLocks(reqs, table, oldRows); err != nil {
		return nil, err
	}
	if err := addRowExclusiveLocks(reqs, table, newRows); err != nil {
		return nil, err
	}
	if err := addRowUniqueGuards(reqs, table, oldRows); err != nil {
		return nil, err
	}
	if err := addRowUniqueGuards(reqs, table, newRows); err != nil {
		return nil, err
	}
	if err := s.addRowForeignKeyGuards(reqs, table, oldRows); err != nil {
		return nil, err
	}
	if err := s.addRowForeignKeyGuards(reqs, table, newRows); err != nil {
		return nil, err
	}
	if err := s.acquireLockRequests(ctx, reqs); err != nil {
		return nil, err
	}
	if err := d.validateTableRows(table, finalRows); err != nil {
		return nil, err
	}
	batch := &mutationBatch{}
	for _, ch := range changes {
		updated := finalRows[ch.idx]
		if err := batch.deleteRow(table, ch.old.loc); err != nil {
			return nil, err
		}
		if err := batch.putRow(table, updated.loc, updated.vals); err != nil {
			return nil, err
		}
		if err := batch.deleteIndexes(table, ch.old.vals, ch.old.loc); err != nil {
			return nil, err
		}
		if err := batch.putIndexes(table, updated.vals, updated.loc); err != nil {
			return nil, err
		}
	}
	if err := batch.apply(ctx, s.store); err != nil {
		return nil, err
	}
	res.RowsAffected = int64(len(changes))
	return res, nil
}

func (s *Session) execDelete(ctx context.Context, stmt *DeleteStmt, params []Value) (*Result, error) {
	d := s.newDMLExec(ctx, params)
	table, err := d.lookupTable(stmt.Table)
	if err != nil {
		return nil, err
	}
	existing, err := d.loadRows(table)
	if err != nil {
		return nil, err
	}
	if err := validateNoAggregate(stmt.Where, "WHERE"); err != nil {
		return nil, err
	}
	oldBinding := dmlBinding(table, stmt.Alias)
	finalRows := make([]tableRow, 0, len(existing))
	deleted := make([]tableRow, 0, len(existing))
	for _, row := range existing {
		match := true
		if stmt.Where != nil {
			env := &rowEnv{bindings: []binding{oldBinding}, vals: row.vals}
			v, err := evalExpr(stmt.Where, env, d.ec)
			if err != nil {
				return nil, err
			}
			ok, err := truthy(v)
			if err != nil {
				return nil, err
			}
			match = ok
		}
		if match {
			deleted = append(deleted, row)
		} else {
			finalRows = append(finalRows, row)
		}
	}
	res, err := d.buildReturningResult(table, stmt.Alias, stmt.Returning, deleted)
	if err != nil {
		return nil, err
	}
	if len(deleted) == 0 {
		return res, nil
	}
	reqs := make(map[string]lockRequest)
	if err := addRowExclusiveLocks(reqs, table, deleted); err != nil {
		return nil, err
	}
	if err := addRowUniqueGuards(reqs, table, deleted); err != nil {
		return nil, err
	}
	if err := s.acquireLockRequests(ctx, reqs); err != nil {
		return nil, err
	}
	if err := d.validateReferencingForeignKeys(table, finalRows); err != nil {
		return nil, err
	}
	batch := &mutationBatch{}
	for _, row := range deleted {
		if err := batch.deleteRow(table, row.loc); err != nil {
			return nil, err
		}
		if err := batch.deleteIndexes(table, row.vals, row.loc); err != nil {
			return nil, err
		}
	}
	if err := batch.apply(ctx, s.store); err != nil {
		return nil, err
	}
	res.RowsAffected = int64(len(deleted))
	return res, nil
}
