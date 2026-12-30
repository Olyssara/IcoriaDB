package sql

import (
	"context"
	"sort"
	"strconv"
	"strings"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// source hasil pembentukan FROM: binding dan baris-barisnya.
type source struct {
	bindings []binding
	rows     []*rowEnv
}

func (s *Session) buildFrom(ctx context.Context, from []FromClause, where Expr, params []Value) (*source, error) {
	if len(from) == 0 {
		return &source{rows: []*rowEnv{{}}}, nil
	}
	if len(from) == 1 && len(from[0].Joins) == 0 {
		baseB, baseRows, err := s.scanTableWithFilter(ctx, from[0].Base, where, params)
		if err != nil {
			return nil, err
		}
		return &source{bindings: []binding{baseB}, rows: baseRows}, nil
	}
	var cur *source
	for i, clause := range from {
		baseB, baseRows, err := s.scanTable(ctx, clause.Base)
		if err != nil {
			return nil, err
		}
		part := &source{bindings: []binding{baseB}, rows: baseRows}
		for _, join := range clause.Joins {
			part, err = s.applyJoin(ctx, part, join, params)
			if err != nil {
				return nil, err
			}
		}
		if i == 0 {
			cur = part
			continue
		}
		// FROM a, b = cross join.
		cur = crossJoin(cur, part)
	}
	return cur, nil
}

func crossJoin(left, right *source) *source {
	out := &source{
		bindings: make([]binding, 0, len(left.bindings)+len(right.bindings)),
		rows:     make([]*rowEnv, 0, len(left.rows)*len(right.rows)),
	}
	out.bindings = append(out.bindings, left.bindings...)
	out.bindings = append(out.bindings, right.bindings...)
	for _, l := range left.rows {
		for _, r := range right.rows {
			out.rows = append(out.rows, combineEnv(l, r, right.bindings))
		}
	}
	return out
}

// combineEnv menggabungkan baris kiri dan kanan; r nil berarti sisi kanan
// diisi NULL (outer join tanpa pasangan).
func combineEnv(l, r *rowEnv, rightBindings []binding) *rowEnv {
	totalRight := 0
	for _, b := range rightBindings {
		totalRight += len(b.columns)
	}
	bindings := make([]binding, 0, len(l.bindings)+len(rightBindings))
	bindings = append(bindings, l.bindings...)
	bindings = append(bindings, rightBindings...)
	vals := make([]Value, 0, len(l.vals)+totalRight)
	vals = append(vals, l.vals...)
	if r != nil {
		vals = append(vals, r.vals...)
	} else {
		for i := 0; i < totalRight; i++ {
			vals = append(vals, NullValue())
		}
	}
	out := &rowEnv{bindings: bindings, vals: vals}
	if len(l.prefer) > 0 {
		out.prefer = make(map[string]int, len(l.prefer))
		for k, v := range l.prefer {
			out.prefer[k] = v
		}
	}
	return out
}

// makeNullLeftEnv membuat lingkungan null untuk sisi kiri outer join.
func makeNullLeftEnv(bindings []binding) *rowEnv {
	return nullRowEnv(bindings)
}

type equiKey struct {
	left  Expr
	right Expr
}

// applyJoin menjalankan satu JoinClause. Join ekuivalensi memakai hash
// join; kondisi non-ekuivalensi/sisa kondisi dievaluasi pada kandidat.
func (s *Session) applyJoin(ctx context.Context, left *source, join JoinClause, params []Value) (*source, error) {
	rightB, rightRows, err := s.scanTable(ctx, join.Table)
	if err != nil {
		return nil, err
	}
	rightRowsEnv := make([]*rowEnv, len(rightRows))
	for i, r := range rightRows {
		rightRowsEnv[i] = &rowEnv{bindings: []binding{rightB}, vals: r.vals}
	}
	rightBindings := []binding{rightB}
	leftEnv := nullRowEnv(left.bindings)
	rightEnv := nullRowEnv(rightBindings)

	keys, err := buildJoinKeys(join, leftEnv, rightEnv)
	if err != nil {
		return nil, err
	}
	usingIdx, err := resolveUsingIndices(join, leftEnv, rightEnv)
	if err != nil {
		return nil, err
	}

	joined := &source{
		bindings: make([]binding, 0, len(left.bindings)+1),
		rows:     make([]*rowEnv, 0, len(left.rows)),
	}
	joined.bindings = append(joined.bindings, left.bindings...)
	joined.bindings = append(joined.bindings, rightB)

	matchCond := func(l, r *rowEnv) (bool, error) {
		if len(usingIdx) > 0 {
			for _, u := range usingIdx {
				lv := l.vals[u.left]
				rv := r.vals[u.right]
				eq, err := compareOp("=", lv, rv)
				if err != nil {
					return false, err
				}
				if eq.Kind != ValueBool || !eq.Bool {
					return false, nil
				}
			}
			return true, nil
		}
		if join.On == nil {
			return true, nil
		}
		combined := combineEnv(l, r, rightBindings)
		v, err := evalExpr(join.On, combined, s.evalContext(params))
		if err != nil {
			return false, err
		}
		return truthy(v)
	}

	makeRow := func(l, r *rowEnv) *rowEnv {
		out := combineEnv(l, r, rightBindings)
		if len(usingIdx) > 0 {
			if out.prefer == nil {
				out.prefer = make(map[string]int, len(usingIdx))
			}
			for _, u := range usingIdx {
				col := u.using
				if r != nil && l.vals[u.left].IsNull() && !r.vals[u.right].IsNull() {
					out.prefer[col] = len(l.vals) + u.right
				} else {
					out.prefer[col] = u.left
				}
			}
		}
		return out
	}

	matchedRight := make([]bool, len(rightRowsEnv))
	needRight := join.Type == "RIGHT" || join.Type == "FULL"
	needLeft := join.Type == "LEFT" || join.Type == "FULL"

	if join.Type == "CROSS" || len(keys) == 0 {
		for _, l := range left.rows {
			matchedLeft := false
			for ri, r := range rightRowsEnv {
				ok, err := matchCond(l, r)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
				matchedLeft = true
				if needRight {
					matchedRight[ri] = true
				}
				joined.rows = append(joined.rows, makeRow(l, r))
			}
			if needLeft && !matchedLeft {
				joined.rows = append(joined.rows, makeRow(l, nil))
			}
		}
	} else {
		rightIndex := make(map[string][]int, len(rightRowsEnv))
		for ri, r := range rightRowsEnv {
			key, ok, err := evalJoinKey(keys, r, true, s.evalContext(params))
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			rightIndex[key] = append(rightIndex[key], ri)
		}
		for _, l := range left.rows {
			matchedLeft := false
			key, ok, err := evalJoinKey(keys, l, false, s.evalContext(params))
			if err != nil {
				return nil, err
			}
			if ok {
				for _, ri := range rightIndex[key] {
					r := rightRowsEnv[ri]
					match, err := matchCond(l, r)
					if err != nil {
						return nil, err
					}
					if !match {
						continue
					}
					matchedLeft = true
					if needRight {
						matchedRight[ri] = true
					}
					joined.rows = append(joined.rows, makeRow(l, r))
				}
			}
			if needLeft && !matchedLeft {
				joined.rows = append(joined.rows, makeRow(l, nil))
			}
		}
	}
	if needRight {
		nullLeft := makeNullLeftEnv(left.bindings)
		for ri, r := range rightRowsEnv {
			if matchedRight[ri] {
				continue
			}
			joined.rows = append(joined.rows, makeRow(nullLeft, r))
		}
	}
	return joined, nil
}

type usingIndex struct {
	using string
	left  int
	right int
}

func resolveUsingIndices(join JoinClause, leftEnv, rightEnv *rowEnv) ([]usingIndex, error) {
	if len(join.Using) == 0 {
		return nil, nil
	}
	if join.On != nil {
		return nil, errs.New("IC3001", "JOIN tidak boleh memakai ON dan USING sekaligus", nil)
	}
	out := make([]usingIndex, 0, len(join.Using))
	seen := make(map[string]struct{}, len(join.Using))
	for _, col := range join.Using {
		if _, dup := seen[col]; dup {
			return nil, errs.New("IC3001", "kolom USING duplikat: "+col, nil)
		}
		seen[col] = struct{}{}
		li, err := leftEnv.resolveColumn([]string{col})
		if err != nil {
			return nil, errs.New("IC3003", "kolom USING "+col+" tidak ada di sisi kiri", err)
		}
		ri, err := rightEnv.resolveColumn([]string{col})
		if err != nil {
			return nil, errs.New("IC3003", "kolom USING "+col+" tidak ada di sisi kanan", err)
		}
		out = append(out, usingIndex{using: col, left: li, right: ri})
	}
	return out, nil
}

func buildJoinKeys(join JoinClause, leftEnv, rightEnv *rowEnv) ([]equiKey, error) {
	if len(join.Using) > 0 {
		keys := make([]equiKey, 0, len(join.Using))
		for _, col := range join.Using {
			keys = append(keys, equiKey{
				left:  &ColumnRef{Parts: []string{col}},
				right: &ColumnRef{Parts: []string{col}},
			})
		}
		return keys, nil
	}
	if join.On == nil {
		return nil, nil
	}
	var keys []equiKey
	collectEquiKeys(join.On, leftEnv, rightEnv, &keys)
	return keys, nil
}

const (
	sideNone = iota
	sideLeft
	sideRight
	sideBoth
)

func collectEquiKeys(e Expr, leftEnv, rightEnv *rowEnv, out *[]equiKey) {
	bin, ok := e.(*BinaryExpr)
	if !ok {
		return
	}
	op := strings.ToUpper(bin.Op)
	if op == "AND" {
		collectEquiKeys(bin.Left, leftEnv, rightEnv, out)
		collectEquiKeys(bin.Right, leftEnv, rightEnv, out)
		return
	}
	if op != "=" {
		return
	}
	ls := exprSides(bin.Left, leftEnv, rightEnv)
	rs := exprSides(bin.Right, leftEnv, rightEnv)
	switch {
	case ls == sideLeft && rs == sideRight:
		*out = append(*out, equiKey{left: bin.Left, right: bin.Right})
	case ls == sideRight && rs == sideLeft:
		*out = append(*out, equiKey{left: bin.Right, right: bin.Left})
	}
}

// exprSides mengklasifikasikan ekspresi terhadap binding kiri/kanan.
func exprSides(e Expr, leftEnv, rightEnv *rowEnv) int {
	switch v := e.(type) {
	case *ColumnRef:
		_, lerr := leftEnv.resolveColumn(v.Parts)
		_, rerr := rightEnv.resolveColumn(v.Parts)
		s := sideNone
		if lerr == nil {
			s |= sideLeft
		}
		if rerr == nil {
			s |= sideRight
		}
		return s
	case *Literal, *Star, nil:
		return sideNone
	case *UnaryExpr:
		return exprSides(v.Expr, leftEnv, rightEnv)
	case *BinaryExpr:
		return exprSides(v.Left, leftEnv, rightEnv) | exprSides(v.Right, leftEnv, rightEnv)
	case *IsExpr:
		return exprSides(v.Expr, leftEnv, rightEnv)
	case *BetweenExpr:
		return exprSides(v.Expr, leftEnv, rightEnv) | exprSides(v.Low, leftEnv, rightEnv) | exprSides(v.High, leftEnv, rightEnv)
	case *InExpr:
		s := exprSides(v.Expr, leftEnv, rightEnv)
		for _, item := range v.List {
			s |= exprSides(item, leftEnv, rightEnv)
		}
		return s
	case *LikeExpr:
		return exprSides(v.Expr, leftEnv, rightEnv) | exprSides(v.Pattern, leftEnv, rightEnv)
	case *FuncCall:
		s := sideNone
		for _, a := range v.Args {
			s |= exprSides(a, leftEnv, rightEnv)
		}
		return s
	case *CastExpr:
		return exprSides(v.Expr, leftEnv, rightEnv)
	default:
		return sideNone
	}
}

func evalJoinKey(keys []equiKey, row *rowEnv, right bool, ec *evalCtx) (string, bool, error) {
	var sb strings.Builder
	for _, k := range keys {
		expr := k.left
		if right {
			expr = k.right
		}
		v, err := evalExpr(expr, row, ec)
		if err != nil {
			return "", false, err
		}
		key, ok, err := canonicalValueKey(v)
		if err != nil {
			return "", false, err
		}
		if !ok {
			return "", false, nil
		}
		sb.WriteString(strconv.Itoa(len(key)))
		sb.WriteByte(':')
		sb.WriteString(key)
	}
	return sb.String(), true, nil
}

func truthy(v Value) (bool, error) {
	if v.IsNull() {
		return false, nil
	}
	if v.Kind != ValueBool {
		return false, errs.New("IC3010", "kondisi harus bertipe BOOLEAN", nil)
	}
	return v.Bool, nil
}

func (s *Session) execSelect(ctx context.Context, stmt *SelectStmt, params []Value) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if stmt == nil {
		return nil, errs.New("IC3001", "SELECT nil", nil)
	}
	if err := s.validateSelectLock(stmt); err != nil {
		return nil, err
	}
	if err := s.lockSelectTable(ctx, stmt); err != nil {
		return nil, err
	}
	src, err := s.buildFrom(ctx, stmt.From, stmt.Where, params)
	if err != nil {
		return nil, err
	}
	baseCtx := s.evalContext(params)

	filtered := make([]*rowEnv, 0, len(src.rows))
	for _, row := range src.rows {
		if stmt.Where != nil {
			if containsAggregate(stmt.Where) {
				return nil, errs.New("IC3001", "agregat tidak diizinkan di WHERE", nil)
			}
			v, err := evalExpr(stmt.Where, row, baseCtx)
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
		filtered = append(filtered, row)
	}

	aggQuery := len(stmt.GroupBy) > 0 || hasSelectAggregate(stmt)
	if aggQuery && len(stmt.GroupBy) == 0 {
		for _, item := range stmt.Items {
			if _, ok := item.Expr.(*Star); ok {
				return nil, errs.New("IC3001", "* tidak diizinkan pada query agregat tanpa GROUP BY", nil)
			}
			if !containsAggregate(item.Expr) && containsColumnRef(item.Expr) {
				return nil, errs.New("IC3001", "kolom proyeksi harus ada di GROUP BY atau fungsi agregat", nil)
			}
		}
	}
	layout, err := buildProjectionLayout(stmt.Items, src.bindings)
	if err != nil {
		return nil, err
	}
	columns := make([]string, len(layout))
	for i, spec := range layout {
		columns[i] = spec.name
	}

	type outRow struct {
		vals  []Value
		order []Value
		env   *rowEnv
	}
	out := make([]outRow, 0, len(filtered))

	appendProjected := func(env *rowEnv, agg *aggScope) error {
		ec := s.evalContext(params)
		ec.agg = agg
		vals := make([]Value, len(layout))
		for i, spec := range layout {
			if spec.star {
				vals[i] = env.vals[spec.colIdx].Clone()
				continue
			}
			v, err := evalExpr(spec.expr, env, ec)
			if err != nil {
				return err
			}
			vals[i] = v
		}
		out = append(out, outRow{vals: vals, env: env})
		if len(stmt.OrderBy) > 0 {
			aliases := make(map[string]Value, len(columns))
			for i, name := range columns {
				aliases[name] = vals[i]
			}
			oec := s.evalContext(ec.params)
			oec.aliases, oec.agg = aliases, agg
			keys := make([]Value, len(stmt.OrderBy))
			for i, ob := range stmt.OrderBy {
				if lit, ok := ob.Expr.(*Literal); ok && lit.Kind == LiteralNumber {
					if n, err := strconv.Atoi(lit.Value); err == nil {
						if n < 1 || n > len(vals) {
							return errs.New("IC3001", "nomor urut ORDER BY di luar rentang", nil)
						}
						keys[i] = vals[n-1]
						continue
					}
				}
				v, err := evalExpr(ob.Expr, env, oec)
				if err != nil {
					return err
				}
				keys[i] = v
			}
			out[len(out)-1].order = keys
		}
		return nil
	}

	if aggQuery {
		type group struct {
			rows []*rowEnv
		}
		groups := make([]*group, 0, len(filtered))
		if len(stmt.GroupBy) == 0 {
			groups = []*group{{rows: filtered}}
		} else {
			byKey := make(map[string]*group)
			for _, row := range filtered {
				key, err := groupKey(row, stmt.GroupBy, baseCtx)
				if err != nil {
					return nil, err
				}
				g, ok := byKey[key]
				if !ok {
					g = &group{}
					byKey[key] = g
					groups = append(groups, g)
				}
				g.rows = append(g.rows, row)
			}
		}
		for _, g := range groups {
			var rep *rowEnv
			if len(g.rows) > 0 {
				rep = g.rows[0]
			} else {
				rep = nullRowEnv(src.bindings)
			}
			scope := &aggScope{rows: g.rows}
			if stmt.Having != nil {
				hec := s.evalContext(params)
				hec.agg = scope
				v, err := evalExpr(stmt.Having, rep, hec)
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
			if err := appendProjected(rep, scope); err != nil {
				return nil, err
			}
		}
	} else {
		if stmt.Having != nil {
			return nil, errs.New("IC3001", "HAVING memerlukan GROUP BY atau agregat", nil)
		}
		for _, row := range filtered {
			if err := appendProjected(row, nil); err != nil {
				return nil, err
			}
		}
	}

	// ORDER BY sebelum DISTINCT agar ekspresi urutan dapat memakai kolom
	// yang tidak diproyeksikan; DISTINCT lalu membuang duplikat output.
	if len(stmt.OrderBy) > 0 && len(out) > 0 {
		var sortErr error
		sort.SliceStable(out, func(i, j int) bool {
			if sortErr != nil {
				return false
			}
			for k, ob := range stmt.OrderBy {
				cmp, err := compareForSort(out[i].order[k], out[j].order[k])
				if err != nil {
					sortErr = err
					return false
				}
				if cmp == 0 {
					continue
				}
				desc := ob.Desc
				// NULLS LAST untuk ASC, NULLS FIRST untuk DESC (default PG).
				iNull := out[i].order[k].IsNull()
				jNull := out[j].order[k].IsNull()
				if iNull != jNull {
					if desc {
						return iNull
					}
					return jNull
				}
				if desc {
					return cmp > 0
				}
				return cmp < 0
			}
			return false
		})
		if sortErr != nil {
			return nil, sortErr
		}
	}

	if stmt.Distinct {
		seen := make(map[string]struct{}, len(out))
		uniq := make([]outRow, 0, len(out))
		for _, r := range out {
			key, err := groupValuesKey(r.vals)
			if err != nil {
				return nil, err
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			uniq = append(uniq, r)
		}
		out = uniq
	}

	offset, err := evalLimitOffset(stmt.Offset, baseCtx)
	if err != nil {
		return nil, err
	}
	limit := int64(-1)
	if stmt.Limit != nil {
		limit, err = evalLimitOffset(stmt.Limit, baseCtx)
		if err != nil {
			return nil, err
		}
	}
	if stmt.Lock != nil {
		locked := make([]outRow, 0, len(out))
		skip := offset
		admitted := int64(0)
		for _, r := range out {
			if limit >= 0 && admitted >= limit {
				break
			}
			ok, err := s.lockSelectRow(ctx, r.env, stmt.Lock)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			if skip > 0 {
				skip--
				continue
			}
			locked = append(locked, r)
			admitted++
		}
		out = locked
	} else {
		if offset >= int64(len(out)) {
			out = out[:0]
		} else {
			out = out[offset:]
		}
		if limit >= 0 && int64(len(out)) > limit {
			out = out[:limit]
		}
	}

	res := &Result{Columns: columns, Rows: make([][]Value, len(out))}
	for i := range out {
		res.Rows[i] = out[i].vals
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return res, nil
}

func containsColumnRef(e Expr) bool {
	switch v := e.(type) {
	case nil:
		return false
	case *ColumnRef:
		return true
	case *UnaryExpr:
		return containsColumnRef(v.Expr)
	case *BinaryExpr:
		return containsColumnRef(v.Left) || containsColumnRef(v.Right)
	case *IsExpr:
		return containsColumnRef(v.Expr)
	case *BetweenExpr:
		return containsColumnRef(v.Expr) || containsColumnRef(v.Low) || containsColumnRef(v.High)
	case *InExpr:
		if containsColumnRef(v.Expr) {
			return true
		}
		for _, item := range v.List {
			if containsColumnRef(item) {
				return true
			}
		}
	case *LikeExpr:
		return containsColumnRef(v.Expr) || containsColumnRef(v.Pattern)
	case *FuncCall:
		for _, a := range v.Args {
			if containsColumnRef(a) {
				return true
			}
		}
	case *CastExpr:
		return containsColumnRef(v.Expr)
	}
	return false
}

func hasSelectAggregate(stmt *SelectStmt) bool {
	for _, item := range stmt.Items {
		if containsAggregate(item.Expr) {
			return true
		}
	}
	if containsAggregate(stmt.Having) {
		return true
	}
	for _, ob := range stmt.OrderBy {
		if containsAggregate(ob.Expr) {
			return true
		}
	}
	return false
}

type projectionSpec struct {
	star   bool
	colIdx int
	expr   Expr
	name   string
}

func buildProjectionLayout(items []SelectItem, bindings []binding) ([]projectionSpec, error) {
	if len(items) == 0 {
		return nil, errs.New("IC3001", "daftar SELECT kosong", nil)
	}
	layout := make([]projectionSpec, 0, len(items))
	for _, item := range items {
		if _, ok := item.Expr.(*Star); ok {
			if item.Alias != "" {
				return nil, errs.New("IC3001", "alias tidak sah untuk *", nil)
			}
			off := 0
			for _, b := range bindings {
				for _, name := range b.columns {
					layout = append(layout, projectionSpec{star: true, colIdx: off, name: name})
					off++
				}
			}
			continue
		}
		name := item.Alias
		if name == "" {
			name = exprLabel(item.Expr)
		}
		layout = append(layout, projectionSpec{expr: item.Expr, name: name})
	}
	if len(layout) == 0 {
		return nil, errs.New("IC3001", "proyeksi SELECT kosong", nil)
	}
	return layout, nil
}

func exprLabel(e Expr) string {
	switch v := e.(type) {
	case *ColumnRef:
		if len(v.Parts) > 0 {
			return v.Parts[len(v.Parts)-1]
		}
	case *FuncCall:
		return strings.ToLower(v.Name)
	case *CastExpr:
		return exprLabel(v.Expr)
	}
	return "?column?"
}

func groupKey(row *rowEnv, exprs []Expr, ec *evalCtx) (string, error) {
	vals := make([]Value, len(exprs))
	for i, e := range exprs {
		v, err := evalExpr(e, row, ec)
		if err != nil {
			return "", err
		}
		vals[i] = v
	}
	return groupValuesKey(vals)
}

func groupValuesKey(vals []Value) (string, error) {
	var sb strings.Builder
	for _, v := range vals {
		var part string
		if v.IsNull() {
			part = "z"
		} else {
			k, ok, err := canonicalValueKey(v)
			if err != nil {
				return "", err
			}
			if !ok {
				return "", errs.New("IC3010", "nilai tidak dapat dijadikan kunci", nil)
			}
			part = k
		}
		sb.WriteString(strconv.Itoa(len(part)))
		sb.WriteByte(':')
		sb.WriteString(part)
	}
	return sb.String(), nil
}

func compareForSort(a, b Value) (int, error) {
	if a.IsNull() || b.IsNull() {
		if a.IsNull() && b.IsNull() {
			return 0, nil
		}
		if a.IsNull() {
			return -1, nil
		}
		return 1, nil
	}
	a, b, err := coerceComparable(a, b)
	if err != nil {
		return 0, err
	}
	return CompareValues(a, b)
}

func evalLimitOffset(e Expr, ec *evalCtx) (int64, error) {
	if e == nil {
		return 0, nil
	}
	v, err := evalExpr(e, nil, ec)
	if err != nil {
		return 0, err
	}
	if v.IsNull() || v.Kind != ValueInt {
		return 0, errs.New("IC3010", "LIMIT/OFFSET harus bilangan bulat", nil)
	}
	if v.Int < 0 {
		return 0, errs.New("IC3010", "LIMIT/OFFSET tidak boleh negatif", nil)
	}
	return v.Int, nil
}
