package sql

import (
	"bytes"
	"context"
	"strings"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/txn"
)

// PrefixScanner antarmuka opsional Store untuk memindai rentang kunci.
// KVStore mengimplementasikannya di atas snapshot engine.
type PrefixScanner interface {
	ScanPrefix(ctx context.Context, prefix []byte, fn func(key, value []byte) (bool, error)) error
}

// RangeScanner antarmuka opsional Store untuk memindai rentang kunci
// setengah-terbuka [lower, upper). Dipakai planner untuk range scan indeks.
type RangeScanner interface {
	ScanRange(ctx context.Context, lower, upper []byte, fn func(key, value []byte) (bool, error)) error
}

// Result hasil eksekusi pernyataan SQL. Untuk SELECT/RETURNING, Columns
// dan Rows berisi baris hasil. RowsAffected berisi jumlah baris yang
// ditulis oleh DML.
type Result struct {
	Columns      []string
	Rows         [][]Value
	RowsAffected int64
}

// Session menjalankan query SQL di atas katalog dan store tertentu.
// Session tidak menyimpan state transaksi; pemanggil dapat memakai ulang
// Session lintas query. Executor saat ini memuat baris hasil scan ke
// memori (prototipe Fase 3).
type Session struct {
	catalog      *Catalog
	store        Store
	mapper       *KVMap
	tx           *txn.Txn
	prepared     preparedState
	systemTables map[string]virtualTable
	runtime      sessionRuntime
}

type sessionRuntime struct {
	user, database, version string
	settings                map[string]string
}

// sessionDefaults parameter sesi yang selalu dilaporkan ke klien. Nilai awal
// sama dengan ParameterStatus yang dikirim saat startup PostgreSQL.
var sessionDefaults = map[string]string{
	"application_name":            "",
	"client_encoding":             "UTF8",
	"DateStyle":                   "ISO, MDY",
	"integer_datetimes":           "on",
	"IntervalStyle":               "postgres",
	"server_encoding":             "UTF8",
	"standard_conforming_strings": "on",
	"TimeZone":                    "UTC",
}

// SessionSetting mengembalikan nilai parameter sesi serta apakah nilainya
// berubah dari default. Nilai dikenal dipakai adapter protokol untuk mengirim
// ParameterStatus setelah SET.
func (s *Session) SessionSetting(name string) (string, bool) {
	if s == nil {
		return "", false
	}
	if v, ok := s.runtime.settings[name]; ok {
		return v, true
	}
	for k, v := range s.runtime.settings {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	v, ok := sessionDefaults[name]
	if ok {
		return v, true
	}
	for k, v := range sessionDefaults {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return "", false
}

// sessionSettingCaseFold mencari nama parameter tanpa memedulikan huruf
// besar/kecil, kecuali bila variabel katalog persis sudah di-set.
func (s *Session) sessionSettingCaseFold(name string) (string, string, bool) {
	if _, ok := s.runtime.settings[name]; ok {
		return name, s.runtime.settings[name], true
	}
	for k, v := range s.runtime.settings {
		if strings.EqualFold(k, name) {
			return k, v, true
		}
	}
	for k, v := range sessionDefaults {
		if strings.EqualFold(k, name) {
			return k, v, true
		}
	}
	return "", "", false
}

// execConfig melayani SHOW/SET untuk subset parameter sesi PostgreSQL.
func (s *Session) execConfig(st *ConfigStmt) (*Result, error) {
	if st == nil {
		return nil, errs.New("IC3001", "pernyataan konfigurasi nil", nil)
	}
	if strings.EqualFold(st.Name, "ALL") {
		return nil, errs.New("IC3012", "SHOW ALL belum didukung; sebutkan nama parameter", nil)
	}
	if st.Show {
		key, value, ok := s.sessionSettingCaseFold(st.Name)
		if !ok {
			return nil, errs.New("IC3012", "parameter sesi "+st.Name+" tidak dikenal", nil)
		}
		return &Result{Columns: []string{key}, Rows: [][]Value{{NewTextValue(value)}}}, nil
	}
	key, current, known := s.sessionSettingCaseFold(st.Name)
	if !known || !mutableSessionSetting(key) {
		return nil, errs.New("IC3012", "parameter sesi "+st.Name+" tidak dapat di-set", nil)
	}
	st.Name = key
	if st.Default {
		st.Value, _, _ = s.sessionSettingCaseFold(key)
		for defaultName, defaultValue := range sessionDefaults {
			if strings.EqualFold(defaultName, key) {
				st.Value = defaultValue
				break
			}
		}
	} else if err := validateSessionSetting(key, st.Value); err != nil {
		return nil, err
	}
	if current == st.Value {
		return &Result{}, nil
	}
	if s.runtime.settings == nil {
		s.runtime.settings = make(map[string]string)
	}
	s.runtime.settings[st.Name] = st.Value
	return &Result{}, nil
}

func mutableSessionSetting(name string) bool {
	switch name {
	case "application_name", "client_encoding", "DateStyle", "IntervalStyle", "TimeZone", "standard_conforming_strings":
		return true
	default:
		return false
	}
}

func validateSessionSetting(name, value string) error {
	valid := false
	switch name {
	case "application_name":
		valid = !strings.ContainsRune(value, 0) && len(value) <= 1024
	case "client_encoding":
		valid = strings.EqualFold(value, "UTF8") || strings.EqualFold(value, "UTF-8")
	case "DateStyle":
		valid = strings.EqualFold(strings.TrimSpace(value), "ISO, MDY") || strings.EqualFold(strings.TrimSpace(value), "ISO")
	case "IntervalStyle":
		valid = strings.EqualFold(value, "postgres")
	case "TimeZone":
		valid = strings.EqualFold(value, "UTC") || strings.EqualFold(value, "Etc/UTC")
	case "standard_conforming_strings":
		valid = strings.EqualFold(value, "on")
	}
	if !valid {
		return errs.New("IC3012", "nilai SET tidak didukung untuk "+name, nil)
	}
	return nil
}

type virtualTable struct {
	table Table
}

// NewSession membuat Session dengan katalog dan store yang wajib ada.
// Session ini tidak terikat transaksi; SELECT FOR UPDATE/SHARE memerlukan
// NewSessionWithTransaction.
func NewSession(catalog *Catalog, store Store) (*Session, error) {
	return newSession(catalog, store, nil)
}

// NewSessionWithTransaction membuat Session yang terikat pada transaksi
// untuk penguncian baris SELECT FOR UPDATE/SHARE. Store data tetap store
// yang diberikan; integrasi penuh store transaksi menyusul.
func NewSessionWithTransaction(catalog *Catalog, store Store, tx *txn.Txn) (*Session, error) {
	if tx == nil {
		return nil, errs.New("IC2004", "transaksi Session nil", nil)
	}
	return newSession(catalog, store, tx)
}

func newSession(catalog *Catalog, store Store, tx *txn.Txn) (*Session, error) {
	if catalog == nil || store == nil {
		return nil, errs.New("IC2004", "katalog atau store Session nil", nil)
	}
	mapper, err := NewKVMap(store)
	if err != nil {
		return nil, err
	}
	return &Session{
		catalog: catalog,
		store:   store,
		mapper:  mapper,
		tx:      tx,
		prepared: preparedState{
			items: make(map[string]*PreparedStatement),
		},
	}, nil
}

// Catalog mengembalikan katalog sesi.
func (s *Session) Catalog() *Catalog { return s.catalog }

// Store mengembalikan penyimpanan sesi; dipakai adapter protokol untuk
// metadata runtime yang tidak termasuk katalog SQL biasa.
func (s *Session) Store() Store {
	if s == nil {
		return nil
	}
	return s.store
}

// Mapper mengembalikan pemetaan KV sesi.
func (s *Session) Mapper() *KVMap { return s.mapper }

// Transaction mengembalikan transaksi yang terikat pada Session (boleh nil).
func (s *Session) Transaction() *txn.Txn {
	if s == nil {
		return nil
	}
	return s.tx
}

// SetRuntimeInfo menetapkan identitas koneksi untuk fungsi informasi sesi SQL.
func (s *Session) SetRuntimeInfo(user, database, version string) {
	if s != nil {
		s.runtime = sessionRuntime{user: user, database: database, version: version}
	}
}

// SetRuntimeSetting menetapkan nilai awal parameter sesi dari startup wire.
func (s *Session) SetRuntimeSetting(name, value string) {
	if s == nil {
		return
	}
	if s.runtime.settings == nil {
		s.runtime.settings = make(map[string]string)
	}
	s.runtime.settings[name] = value
}

func (s *Session) evalContext(params []Value) *evalCtx {
	return &evalCtx{params: params, runtime: &s.runtime}
}

// ExecuteSQL mem-parse src lalu mengeksekusi satu pernyataan SQL.
func (s *Session) ExecuteSQL(ctx context.Context, src string, dialect Dialect) (*Result, error) {
	stmts, err := Parse(src, dialect)
	if err != nil {
		return nil, NormalizeErrorWithSource(err, src)
	}
	if len(stmts) == 0 {
		return nil, errs.New("IC3001", "tidak ada pernyataan SQL", nil)
	}
	if len(stmts) > 1 {
		return nil, errs.New("IC3012", "ExecuteSQL hanya menerima satu pernyataan", nil)
	}
	res, err := s.executeStmt(ctx, stmts[0], nil, dialect)
	if err != nil {
		return nil, NormalizeError(err)
	}
	return res, nil
}

// Execute mengeksekusi pernyataan yang didukung executor: SELECT, DML
// INSERT/UPDATE/DELETE, DDL CREATE/DROP, serta PREPARE/EXECUTE/DEALLOCATE.
// Untuk pernyataan berparameter gunakan Session.Prepare atau EXECUTE SQL.
func (s *Session) Execute(ctx context.Context, stmt Statement) (*Result, error) {
	res, err := s.executeStmt(ctx, stmt, nil, Postgres)
	if err != nil {
		return nil, NormalizeError(err)
	}
	return res, nil
}

func (s *Session) executeStmt(ctx context.Context, stmt Statement, params []Value, dialect Dialect) (*Result, error) {
	if s == nil || s.catalog == nil || s.store == nil {
		return nil, errs.New("IC2004", "Session belum diinisialisasi", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch st := stmt.(type) {
	case *SelectStmt:
		return s.execSelect(ctx, st, params)
	case *ConfigStmt:
		return s.execConfig(st)
	case *InsertStmt:
		if st == nil {
			return nil, errs.New("IC3001", "pernyataan INSERT nil", nil)
		}
		return s.execInsert(ctx, st, params)
	case *UpdateStmt:
		if st == nil {
			return nil, errs.New("IC3001", "pernyataan UPDATE nil", nil)
		}
		return s.execUpdate(ctx, st, params)
	case *DeleteStmt:
		if st == nil {
			return nil, errs.New("IC3001", "pernyataan DELETE nil", nil)
		}
		return s.execDelete(ctx, st, params)
	case *CreateTableStmt, *DropTableStmt, *CreateIndexStmt, *DropIndexStmt:
		if _, err := s.catalog.ApplyDDL(ctx, st); err != nil {
			return nil, err
		}
		return &Result{}, nil
	case *CopyStmt:
		return nil, errs.New("IC3012", "COPY hanya didukung lewat protokol COPY atau API CopyFrom/CopyTo", nil)
	case *PrepareStmt:
		return s.execPrepare(ctx, st, dialect)
	case *ExecuteStmt:
		return s.execExecute(ctx, st, params)
	case *DeallocateStmt:
		return s.execDeallocate(ctx, st)
	case nil:
		return nil, errs.New("IC3001", "pernyataan nil", nil)
	default:
		return nil, errs.New("IC3012", "pernyataan belum didukung executor", nil)
	}
}

// SetSystemCatalog menyuntikkan tabel virtual baca-saja untuk katalog wire.
// Satu baris per tabel fisik di `pg_catalog.pg_tables`.
func (s *Session) SetSystemCatalog(name string, table Table) {
	if s == nil || s.catalog == nil || name != "pg_catalog.pg_tables" {
		return
	}
	valid := map[string]bool{
		"schemaname": true, "tablename": true, "tableowner": true,
		"tablespace": true, "hasindexes": true, "hasrules": true,
	}
	for _, col := range table.Columns {
		if !valid[col.Name] || (col.Type.Name != "TEXT" && col.Type.Name != "BOOLEAN") {
			return
		}
		delete(valid, col.Name)
	}
	if len(valid) != 0 {
		return
	}
	s.systemTables = map[string]virtualTable{name: {table: table}}
}

func (s *Session) virtualTable(name QualifiedName) (Table, bool) {
	if s == nil || len(name) != 2 {
		return Table{}, false
	}
	if name[0] != "pg_catalog" {
		return Table{}, false
	}
	v, ok := s.systemTables[name[0]+"."+name[1]]
	return v.table, ok
}

func (s *Session) systemTableRows(name QualifiedName) [][]Value {
	if len(name) != 2 || name[0]+"."+name[1] != "pg_catalog.pg_tables" {
		return nil
	}
	v := s.systemTables["pg_catalog.pg_tables"]
	rows := make([][]Value, 0)
	for _, physical := range s.catalog.Tables() {
		values := map[string]Value{
			"schemaname": NewTextValue(physical.Schema()),
			"tablename":  NewTextValue(physical.ObjectName()),
			"tableowner": NewTextValue(""),
			"tablespace": NullValue(),
			"hasindexes": NewBoolValue(len(physical.Indexes) > 0),
			"hasrules":   NewBoolValue(false),
		}
		row := make([]Value, len(v.table.Columns))
		for i, col := range v.table.Columns {
			row[i] = values[col.Name]
		}
		rows = append(rows, row)
	}
	return rows
}

// binding mendeskripsikan satu binding tabel dalam lingkungan evaluasi.
type binding struct {
	alias   string // alias eksplisit atau nama objek tabel
	object  string // nama objek tabel tanpa schema
	full    string // schema.objek
	columns []string
	types   []ColumnType // tipe kolom sejajar columns untuk metadata
}

func newBinding(ref TableRef, table Table) binding {
	alias := ref.Alias
	if alias == "" {
		alias = table.ObjectName()
	}
	types := make([]ColumnType, len(table.Columns))
	for i, col := range table.Columns {
		if ct, err := columnType(col); err == nil {
			types[i] = ct
		}
	}
	return binding{
		alias:   alias,
		object:  table.ObjectName(),
		full:    strings.Join(table.Name, "."),
		columns: columnNames(table.Columns),
		types:   types,
	}
}

func columnNames(cols []Column) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = c.Name
	}
	return out
}

// rowEnv lingkungan satu baris hasil scan/gabung: binding beserta nilai.
type rowEnv struct {
	bindings []binding
	vals     []Value
	prefer   map[string]int // kolom USING yang sudah digabung untuk referensi tanpa kualifier
	rowKey   []byte         // kunci baris KV untuk penguncian SELECT FOR UPDATE/SHARE
}

// nullRowEnv membuat lingkungan dengan binding yang sama dan seluruh nilai
// NULL; dipakai outer join dan agregasi tanpa baris masukan.
func nullRowEnv(bindings []binding) *rowEnv {
	n := 0
	for _, b := range bindings {
		n += len(b.columns)
	}
	vals := make([]Value, n)
	for i := range vals {
		vals[i] = NullValue()
	}
	return &rowEnv{bindings: append([]binding(nil), bindings...), vals: vals}
}

// resolveColumn mencari indeks nilai untuk referensi kolom. parts berisi
// satu bagian (nama kolom), dua bagian (tabel.kolom), atau tiga bagian
// (schema.tabel.kolom).
func (r *rowEnv) resolveColumn(parts []string) (int, error) {
	if len(parts) == 0 {
		return 0, errs.New("IC3003", "referensi kolom kosong", nil)
	}
	colName := parts[len(parts)-1]
	qualifier := ""
	if len(parts) > 1 {
		qualifier = strings.Join(parts[:len(parts)-1], ".")
	}
	if qualifier == "" && r.prefer != nil {
		if idx, ok := r.prefer[colName]; ok && idx < len(r.vals) {
			return idx, nil
		}
	}
	found := -1
	offset := 0
	for _, b := range r.bindings {
		if qualifier != "" && qualifier != b.alias && qualifier != b.object && qualifier != b.full {
			offset += len(b.columns)
			continue
		}
		for j, name := range b.columns {
			if name != colName {
				continue
			}
			if found >= 0 {
				return 0, errs.New("IC3003", "kolom ambigu: "+colName, nil)
			}
			found = offset + j
		}
		offset += len(b.columns)
	}
	if found < 0 {
		name := colName
		if qualifier != "" {
			name = qualifier + "." + colName
		}
		return 0, errs.New("IC3003", "kolom tidak ada: "+name, nil)
	}
	if found >= len(r.vals) {
		return 0, errs.New("IC1003", "lingkungan baris tidak konsisten", nil)
	}
	return found, nil
}

// tableRow satu baris beserta locatornya.
type tableRow struct {
	loc  RowLocator
	vals []Value
}

// scanRowsFromStore membaca seluruh baris satu tabel dari prefix KV-nya,
// memvalidasi kunci terhadap skema dan mencocokkan locator primary key
// dengan payload. Dipakai executor, DML, dan DDL (backfill indeks).
func scanRowsFromStore(ctx context.Context, store Store, table Table) ([]tableRow, error) {
	scanner, ok := store.(PrefixScanner)
	if !ok {
		return nil, errs.New("IC3012", "store tidak mendukung scan rentang", nil)
	}
	prefix, err := EncodeTablePrefix(table.ID)
	if err != nil {
		return nil, err
	}
	rows := make([]tableRow, 0, 16)
	err = scanner.ScanPrefix(ctx, prefix, func(key, value []byte) (bool, error) {
		loc, err := ParseRowKeyForTable(table, key)
		if err != nil {
			return false, err
		}
		vals, err := DecodeRow(table.Columns, value)
		if err != nil {
			return false, err
		}
		if table.PrimaryKey != nil {
			want, err := MakePrimaryKeyLocator(table, vals)
			if err != nil {
				return false, err
			}
			if !bytes.Equal(loc.KeyTuple, want.KeyTuple) {
				return false, errs.New("IC1003", "kunci baris tidak cocok dengan primary key payload", nil)
			}
		}
		rows = append(rows, tableRow{loc: loc, vals: vals})
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// scanRowsForTable membaca seluruh baris satu tabel melalui Session.
func (s *Session) scanRowsForTable(ctx context.Context, table Table) ([]tableRow, error) {
	return scanRowsFromStore(ctx, s.store, table)
}

func scannedRowsEnv(table Table, b binding, scanned []tableRow) ([]*rowEnv, error) {
	rows := make([]*rowEnv, len(scanned))
	for i := range scanned {
		key, err := RowKeyFor(table.ID, scanned[i].loc)
		if err != nil {
			return nil, err
		}
		rows[i] = &rowEnv{bindings: []binding{b}, vals: scanned[i].vals, rowKey: key}
	}
	return rows, nil
}

// scanTable membaca seluruh baris satu tabel menjadi lingkungan evaluasi.
func (s *Session) scanTable(ctx context.Context, ref TableRef) (binding, []*rowEnv, error) {
	if table, ok := s.virtualTable(ref.Name); ok {
		if err := ctx.Err(); err != nil {
			return binding{}, nil, err
		}
		rows := s.systemTableRows(ref.Name)
		b := newBinding(ref, table)
		result := make([]*rowEnv, len(rows))
		for i, row := range rows {
			result[i] = &rowEnv{bindings: []binding{b}, vals: row}
		}
		return b, result, nil
	}
	table, ok := s.catalog.LookupTable(ref.Name)
	if !ok {
		return binding{}, nil, errs.New("IC3002", "tabel tidak ada: "+strings.Join(ref.Name, "."), nil)
	}
	scanned, err := s.scanRowsForTable(ctx, table)
	if err != nil {
		return binding{}, nil, err
	}
	b := newBinding(ref, table)
	rows, err := scannedRowsEnv(table, b, scanned)
	if err != nil {
		return binding{}, nil, err
	}
	return b, rows, nil
}

// scanTableWithFilter memakai planner aturan untuk memilih indeks
// sekunder bila tersedia dan store mendukung range scan; jika tidak,
// fallback ke scan penuh tabel. WHERE tetap dievaluasi ulang oleh executor.
func (s *Session) scanTableWithFilter(ctx context.Context, ref TableRef, where Expr, params []Value) (binding, []*rowEnv, error) {
	if table, ok := s.virtualTable(ref.Name); ok {
		if err := ctx.Err(); err != nil {
			return binding{}, nil, err
		}
		rows := s.systemTableRows(ref.Name)
		b := newBinding(ref, table)
		result := make([]*rowEnv, len(rows))
		for i, row := range rows {
			result[i] = &rowEnv{bindings: []binding{b}, vals: row}
		}
		return b, result, nil
	}
	table, ok := s.catalog.LookupTable(ref.Name)
	if !ok {
		return binding{}, nil, errs.New("IC3002", "tabel tidak ada: "+strings.Join(ref.Name, "."), nil)
	}
	b := newBinding(ref, table)
	var scanned []tableRow
	usedIndex := false
	if plan, ok, err := planIndexScan(table, b, where, params); err != nil {
		return binding{}, nil, err
	} else if ok {
		if _, supports := s.store.(RangeScanner); supports {
			scanned, err = s.scanIndexPlan(ctx, table, plan)
			if err != nil {
				return binding{}, nil, err
			}
			usedIndex = true
		}
	}
	if !usedIndex {
		var err error
		scanned, err = s.scanRowsForTable(ctx, table)
		if err != nil {
			return binding{}, nil, err
		}
	}
	rows, err := scannedRowsEnv(table, b, scanned)
	if err != nil {
		return binding{}, nil, err
	}
	return b, rows, nil
}
