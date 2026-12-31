package sql

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// preparedState menyimpan prepared statement SQL-level milik satu Session.
// Prepared statement API-level tidak bergantung pada map ini.
type preparedState struct {
	mu    sync.RWMutex
	items map[string]*PreparedStatement
}

// PreparedStatement pernyataan SQL yang sudah diparse dan divalidasi
// parameternya. Objek ini immutable setelah dibuat sehingga aman dipakai
// ulang dan dieksekusi bersamaan pada Session yang sama.
type PreparedStatement struct {
	session    *Session
	dialect    Dialect
	source     string
	stmt       Statement
	paramCount int
	paramTypes []ColumnType
}

// Prepare mem-parse src (tepat satu pernyataan SELECT/INSERT/UPDATE/DELETE)
// dan menyiapkan parameter posisionalnya. Dialek MySQL menerima placeholder
// "?" yang dinomori ulang menjadi $1..$n sesuai urutan kemunculan; dialek
// PostgreSQL memakai $n.
func (s *Session) Prepare(src string, dialect Dialect) (*PreparedStatement, error) {
	if s == nil || s.catalog == nil || s.store == nil {
		return nil, errs.New("IC2004", "Session belum diinisialisasi", nil)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stmts, err := Parse(src, dialect)
	if err != nil {
		return nil, NormalizeErrorWithSource(err, src)
	}
	if len(stmts) == 0 {
		return nil, errs.New("IC3001", "tidak ada pernyataan SQL", nil)
	}
	if len(stmts) > 1 {
		return nil, errs.New("IC3012", "Prepare hanya menerima satu pernyataan", nil)
	}
	ps, err := newPreparedStatement(s, dialect, src, stmts[0], nil)
	if err != nil {
		return nil, NormalizeError(err)
	}
	return ps, nil
}

func newPreparedStatement(s *Session, dialect Dialect, src string, stmt Statement, types []TypeName) (*PreparedStatement, error) {
	switch stmt.(type) {
	case *SelectStmt, *InsertStmt, *UpdateStmt, *DeleteStmt:
	case nil:
		return nil, errs.New("IC3001", "pernyataan prepared nil", nil)
	default:
		return nil, errs.New("IC3012", "prepared statement hanya mendukung SELECT/INSERT/UPDATE/DELETE", nil)
	}
	paramCount, err := bindStatementParameters(stmt)
	if err != nil {
		return nil, err
	}
	var colTypes []ColumnType
	if len(types) > 0 {
		if len(types) != paramCount {
			return nil, errs.New("IC3001", fmt.Sprintf("PREPARE mendeklarasikan %d tipe untuk %d parameter", len(types), paramCount), nil)
		}
		colTypes = make([]ColumnType, len(types))
		for i, typ := range types {
			ct, err := ParseTypeName(typ)
			if err != nil {
				return nil, fmt.Errorf("parameter $%d: %w", i+1, err)
			}
			colTypes[i] = ct
		}
	}
	return &PreparedStatement{
		session:    s,
		dialect:    dialect,
		source:     src,
		stmt:       stmt,
		paramCount: paramCount,
		paramTypes: colTypes,
	}, nil
}

// SQL mengembalikan teks SQL asli yang dipakai saat Prepare API-level.
// Untuk PREPARE SQL-level sumber tidak disimpan (string kosong).
func (p *PreparedStatement) SQL() string {
	if p == nil {
		return ""
	}
	return p.source
}

// Dialect mengembalikan dialek yang dipakai saat menyiapkan pernyataan.
func (p *PreparedStatement) Dialect() Dialect {
	if p == nil {
		return Postgres
	}
	return p.dialect
}

// ParameterCount jumlah parameter terbesar yang dirujuk pernyataan.
func (p *PreparedStatement) ParameterCount() int {
	if p == nil {
		return 0
	}
	return p.paramCount
}

// ParameterTypes menyalin tipe parameter yang dideklarasikan lewat
// PREPARE name (tipe...). Nil berarti tanpa deklarasi tipe.
func (p *PreparedStatement) ParameterTypes() []ColumnType {
	if p == nil || len(p.paramTypes) == 0 {
		return nil
	}
	out := make([]ColumnType, len(p.paramTypes))
	copy(out, p.paramTypes)
	return out
}

// Execute menjalankan prepared statement dengan jumlah parameter yang harus
// sesuai ParameterCount. Parameter disalin dan, bila tipe dideklarasikan,
// dikonversi sesuai tipe tersebut sebelum evaluasi.
func (p *PreparedStatement) Execute(ctx context.Context, params ...Value) (*Result, error) {
	if p == nil || p.session == nil || p.stmt == nil {
		return nil, errs.New("IC2004", "prepared statement belum diinisialisasi", nil)
	}
	p.session.mu.Lock()
	defer p.session.mu.Unlock()
	return p.executeLocked(ctx, params...)
}

// executeLocked menjalankan prepared statement saat lock Session sudah
// dipegang (API publik atau EXECUTE SQL di dalam executeStmt).
func (p *PreparedStatement) executeLocked(ctx context.Context, params ...Value) (*Result, error) {
	if p == nil || p.session == nil || p.stmt == nil {
		return nil, errs.New("IC2004", "prepared statement belum diinisialisasi", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, NormalizeError(err)
	}
	if len(params) != p.paramCount {
		return nil, errs.New("IC3010", fmt.Sprintf("jumlah parameter tidak cocok: diberi %d, perlu %d", len(params), p.paramCount), nil)
	}
	bound := make([]Value, len(params))
	for i, v := range params {
		if len(p.paramTypes) > 0 {
			cv, err := CastValue(v, p.paramTypes[i])
			if err != nil {
				return nil, NormalizeError(fmt.Errorf("parameter $%d: %w", i+1, err))
			}
			bound[i] = cv
			continue
		}
		bound[i] = v.Clone()
	}
	res, err := p.session.executeStmt(ctx, p.stmt, bound, p.dialect)
	if err == nil {
		err = p.session.checkSessionTxnTimeouts(p.session.txnNow())
	}
	if err != nil {
		return nil, NormalizeError(err)
	}
	return res, nil
}

func (s *Session) execPrepare(ctx context.Context, stmt *PrepareStmt, dialect Dialect) (*Result, error) {
	if stmt == nil || stmt.Name == "" || stmt.Stmt == nil {
		return nil, errs.New("IC3001", "PREPARE tidak lengkap", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prepared, err := newPreparedStatement(s, dialect, "", stmt.Stmt, stmt.ParamTypes)
	if err != nil {
		return nil, err
	}
	s.prepared.mu.Lock()
	defer s.prepared.mu.Unlock()
	if s.prepared.items == nil {
		s.prepared.items = make(map[string]*PreparedStatement)
	}
	if _, exists := s.prepared.items[stmt.Name]; exists {
		return nil, errs.New("IC3004", "prepared statement "+stmt.Name+" sudah ada", nil)
	}
	s.prepared.items[stmt.Name] = prepared
	return &Result{}, nil
}

func (s *Session) execExecute(ctx context.Context, stmt *ExecuteStmt, params []Value) (*Result, error) {
	if stmt == nil || stmt.Name == "" {
		return nil, errs.New("IC3001", "EXECUTE memerlukan nama prepared statement", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.prepared.mu.RLock()
	prepared := s.prepared.items[stmt.Name]
	s.prepared.mu.RUnlock()
	if prepared == nil {
		return nil, errs.New("IC3002", "prepared statement "+stmt.Name+" tidak ada", nil)
	}
	args := make([]Value, len(stmt.Args))
	ec := s.evalContext(params)
	for i, arg := range stmt.Args {
		v, err := evalExpr(arg, nil, ec)
		if err != nil {
			return nil, fmt.Errorf("argumen EXECUTE %d: %w", i+1, err)
		}
		args[i] = v
	}
	return prepared.executeLocked(ctx, args...)
}

func (s *Session) execDeallocate(ctx context.Context, stmt *DeallocateStmt) (*Result, error) {
	if stmt == nil || (!stmt.All && stmt.Name == "") {
		return nil, errs.New("IC3001", "DEALLOCATE memerlukan nama atau ALL", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.prepared.mu.Lock()
	defer s.prepared.mu.Unlock()
	if stmt.All {
		s.prepared.items = make(map[string]*PreparedStatement)
		return &Result{}, nil
	}
	if _, exists := s.prepared.items[stmt.Name]; !exists {
		return nil, errs.New("IC3002", "prepared statement "+stmt.Name+" tidak ada", nil)
	}
	delete(s.prepared.items, stmt.Name)
	return &Result{}, nil
}

// bindStatementParameters memvalidasi literal parameter dan menomori ulang
// placeholder "?" MySQL menjadi $1..$n. Literal dikumpulkan dalam urutan
// tekstual SQL agar nomor parameter sesuai urutan kemunculan di teks.
func bindStatementParameters(stmt Statement) (int, error) {
	var lits []*Literal
	var walkExpr func(Expr)
	walkExpr = func(e Expr) {
		switch v := e.(type) {
		case nil:
		case *Literal:
			if v.Kind == LiteralParameter {
				lits = append(lits, v)
			}
		case *UnaryExpr:
			walkExpr(v.Expr)
		case *BinaryExpr:
			walkExpr(v.Left)
			walkExpr(v.Right)
		case *IsExpr:
			walkExpr(v.Expr)
		case *BetweenExpr:
			walkExpr(v.Expr)
			walkExpr(v.Low)
			walkExpr(v.High)
		case *InExpr:
			walkExpr(v.Expr)
			for _, item := range v.List {
				walkExpr(item)
			}
		case *LikeExpr:
			walkExpr(v.Expr)
			walkExpr(v.Pattern)
		case *FuncCall:
			for _, a := range v.Args {
				walkExpr(a)
			}
		case *CastExpr:
			walkExpr(v.Expr)
		}
	}
	walkItems := func(items []SelectItem) {
		for _, item := range items {
			walkExpr(item.Expr)
		}
	}
	switch st := stmt.(type) {
	case *SelectStmt:
		walkItems(st.Items)
		for _, from := range st.From {
			for _, join := range from.Joins {
				walkExpr(join.On)
			}
		}
		walkExpr(st.Where)
		for _, e := range st.GroupBy {
			walkExpr(e)
		}
		walkExpr(st.Having)
		for _, ob := range st.OrderBy {
			walkExpr(ob.Expr)
		}
		walkExpr(st.Limit)
		walkExpr(st.Offset)
	case *InsertStmt:
		for _, row := range st.Rows {
			for _, e := range row {
				walkExpr(e)
			}
		}
		walkItems(st.Returning)
	case *UpdateStmt:
		for _, a := range st.Assignments {
			walkExpr(a.Value)
		}
		walkExpr(st.Where)
		walkItems(st.Returning)
	case *DeleteStmt:
		walkExpr(st.Where)
		walkItems(st.Returning)
	}
	hasPositional := false
	hasNumbered := false
	maxNum := 0
	for _, lit := range lits {
		if lit.Value == "?" {
			hasPositional = true
			continue
		}
		if strings.HasPrefix(lit.Value, "$") {
			n, err := strconv.Atoi(lit.Value[1:])
			if err != nil || n < 1 {
				return 0, errs.New("IC3001", "parameter tidak valid: "+lit.Value, nil)
			}
			hasNumbered = true
			if n > maxNum {
				maxNum = n
			}
			continue
		}
		return 0, errs.New("IC3001", "parameter tidak dikenal: "+lit.Value, nil)
	}
	if hasPositional && hasNumbered {
		return 0, errs.New("IC3001", "parameter ? dan $n tidak boleh dicampur", nil)
	}
	if hasPositional {
		for i, lit := range lits {
			lit.Value = "$" + strconv.Itoa(i+1)
		}
		return len(lits), nil
	}
	return maxNum, nil
}
