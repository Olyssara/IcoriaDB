package sql

import (
	"bytes"
	"context"
	"sort"
	"strconv"
	"strings"
	"sync"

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
	// CommandTag mengganti tag protokol bawaan bila tidak kosong
	// (mis. START TRANSACTION atau ROLLBACK saat COMMIT pada status E).
	CommandTag string
	// Notices berisi peringatan yang harus dikirim sebagai NoticeResponse.
	Notices []Notice
}

// Notice peringatan SQL non-fatal untuk protokol (mis. COMMIT di luar
// transaksi). Code berisi SQLSTATE PostgreSQL.
type Notice struct {
	Severity string
	Code     string
	Message  string
	Hint     string
}

// Session menjalankan query SQL di atas katalog dan store tertentu.
// Session tidak menyimpan state transaksi; pemanggil dapat memakai ulang
// Session lintas query. Executor saat ini memuat baris hasil scan ke
// memori (prototipe Fase 3).
type Session struct {
	mu           sync.Mutex // melindungi state transaksi terhadap pengawas timeout
	catalog      *Catalog
	store        Store
	mapper       *KVMap
	rowIDs       *rowIDAllocator // alokator rowid tingkat database
	wlocks       *writeLocks     // kunci pernyataan tulis aktif (Session sementara)
	tx           *txn.Txn
	txn          *sessionTxn // transaksi SQL eksplisit/implisit
	txnConfig    SessionTxnConfig
	fatalErr     error
	batchCap     int64 // kapasitas batch engine; 0 berarti tidak dibatasi engine
	stmtDepth    int
	wireActive   bool // handler sedang memproses/menulis satu pesan klien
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
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionSettingLocked(name)
}

func (s *Session) sessionSettingLocked(name string) (string, bool) {
	if strings.EqualFold(name, "transaction_isolation") {
		return s.transactionIsolationName(), true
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
	if st.Show && strings.EqualFold(st.Name, "transaction_isolation") {
		return &Result{Columns: []string{"transaction_isolation"}, Rows: [][]Value{{NewTextValue(s.transactionIsolationName())}}}, nil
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
	mapper, err := NewKVMap(committedStore{Store: store, commits: catalog.commits})
	if err != nil {
		return nil, err
	}
	s := &Session{
		catalog:   catalog,
		store:     store,
		mapper:    mapper,
		rowIDs:    catalog.rowIDs,
		tx:        tx,
		txnConfig: DefaultSessionTxnConfig(),
		prepared: preparedState{
			items: make(map[string]*PreparedStatement),
		},
	}
	if provider, ok := store.(BatchCapProvider); ok {
		s.batchCap = provider.MaxBatchBytes()
	}
	return s, nil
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
		s.mu.Lock()
		defer s.mu.Unlock()
		settings := s.runtime.settings
		s.runtime = sessionRuntime{user: user, database: database, version: version, settings: settings}
	}
}

// SetRuntimeSetting menetapkan nilai awal parameter sesi dari startup wire.
func (s *Session) SetRuntimeSetting(name, value string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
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
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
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
	if err == nil {
		err = s.checkSessionTxnTimeouts(s.txnNow())
	}
	if err != nil {
		return nil, NormalizeError(err)
	}
	return res, nil
}

// Execute mengeksekusi pernyataan yang didukung executor: SELECT, DML
// INSERT/UPDATE/DELETE, DDL CREATE/DROP, serta PREPARE/EXECUTE/DEALLOCATE.
// Untuk pernyataan berparameter gunakan Session.Prepare atau EXECUTE SQL.
func (s *Session) Execute(ctx context.Context, stmt Statement) (*Result, error) {
	return s.ExecuteDialect(ctx, stmt, Postgres)
}

// ExecuteDialect mempertahankan dialek setelah adapter memeriksa AST.
func (s *Session) ExecuteDialect(ctx context.Context, stmt Statement, dialect Dialect) (*Result, error) {
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	res, err := s.executeStmt(ctx, stmt, nil, dialect)
	if err == nil {
		err = s.checkSessionTxnTimeouts(s.txnNow())
	}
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
	if err := s.checkSessionTxnTimeouts(s.txnNow()); err != nil {
		return nil, err
	}
	s.stmtDepth++
	defer func() {
		s.stmtDepth--
		if s.stmtDepth == 0 && s.txn != nil {
			// Pernyataan aktif tidak dihitung sebagai waktu idle. Tanpa
			// sentuhan ini, pernyataan panjang dapat langsung kedaluwarsa
			// oleh pengawas begitu lock Session dilepas.
			s.txn.lastActivity = s.txnNow()
		}
	}()
	if res, handled, err := s.handleTransactionControl(ctx, stmt); handled {
		if err != nil && s.txn != nil && s.txn.status == txnStatusActive {
			s.txn.status = txnStatusFailed
		}
		return res, err
	}
	if s.txn != nil {
		if s.txn.status == txnStatusFailed {
			return nil, errs.New("IC2011", "transaksi dibatalkan; lakukan ROLLBACK", nil)
		}
		res, err := s.executeInTransaction(ctx, stmt, params, dialect)
		if err != nil && s.txn != nil && s.txn.status == txnStatusActive {
			s.txn.status = txnStatusFailed
		}
		return res, err
	}
	switch st := stmt.(type) {
	case *SelectStmt:
		if st != nil && len(st.From) == 0 {
			return s.execSelect(ctx, st, params) // tidak membaca tabel
		}
		return readSnapshot(s, func(run *Session) (*Result, error) {
			return run.execSelect(ctx, st, params)
		})
	case *ConfigStmt:
		return s.execConfig(st)
	case *InsertStmt:
		if st == nil {
			return nil, errs.New("IC3001", "pernyataan INSERT nil", nil)
		}
		return writeStatementTargets(ctx, s, []QualifiedName{st.Table}, func(run *Session) (*Result, error) {
			return run.execInsert(ctx, st, params)
		})
	case *UpdateStmt:
		if st == nil {
			return nil, errs.New("IC3001", "pernyataan UPDATE nil", nil)
		}
		return writeStatementTargets(ctx, s, []QualifiedName{st.Table}, func(run *Session) (*Result, error) {
			return run.execUpdate(ctx, st, params)
		})
	case *DeleteStmt:
		if st == nil {
			return nil, errs.New("IC3001", "pernyataan DELETE nil", nil)
		}
		return writeStatementTargets(ctx, s, []QualifiedName{st.Table}, func(run *Session) (*Result, error) {
			return run.execDelete(ctx, st, params)
		})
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
	if s == nil || s.catalog == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var valid map[string]DataType
	switch name {
	case "pg_catalog.pg_tables":
		valid = map[string]DataType{"schemaname": DataText, "tablename": DataText, "tableowner": DataText, "tablespace": DataText, "hasindexes": DataBool, "hasrules": DataBool}
	case "information_schema.schemata":
		valid = map[string]DataType{"catalog_name": DataText, "schema_name": DataText, "schema_owner": DataText}
	case "information_schema.tables":
		valid = map[string]DataType{"table_catalog": DataText, "table_schema": DataText, "table_name": DataText, "table_type": DataText, "is_insertable_into": DataText, "is_typed": DataText}
	case "pg_catalog.icoria_relations":
		valid = map[string]DataType{"oid": DataInt, "nspname": DataText, "relname": DataText}
	case "information_schema.views":
		valid = map[string]DataType{
			"table_catalog": DataText, "table_schema": DataText, "table_name": DataText, "view_definition": DataText,
			"check_option": DataText, "is_updatable": DataText, "is_insertable_into": DataText,
		}
	case "information_schema.routines":
		valid = map[string]DataType{
			"specific_catalog": DataText, "specific_schema": DataText, "specific_name": DataText, "routine_catalog": DataText,
			"routine_schema": DataText, "routine_name": DataText, "routine_type": DataText, "data_type": DataText,
		}
	case "information_schema.triggers":
		valid = map[string]DataType{
			"trigger_catalog": DataText, "trigger_schema": DataText, "trigger_name": DataText, "event_manipulation": DataText,
			"event_object_catalog": DataText, "event_object_schema": DataText, "event_object_table": DataText,
			"action_statement": DataText, "action_orientation": DataText, "action_timing": DataText,
		}
	case "information_schema.columns":
		valid = map[string]DataType{"table_catalog": DataText, "table_schema": DataText, "table_name": DataText, "column_name": DataText, "ordinal_position": DataInt, "column_default": DataText, "is_nullable": DataText, "data_type": DataText, "character_maximum_length": DataInt, "numeric_precision": DataInt, "numeric_scale": DataInt, "udt_catalog": DataText, "udt_schema": DataText, "udt_name": DataText, "is_identity": DataText, "is_generated": DataText}
	case "pg_catalog.pg_indexes":
		valid = map[string]DataType{"schemaname": DataText, "tablename": DataText, "indexname": DataText, "tablespace": DataText, "indexdef": DataText}
	case "pg_catalog.icoria_index_detail":
		valid = map[string]DataType{
			"schemaname": DataText, "tablename": DataText, "relname": DataText,
			"indisprimary": DataBool, "indisunique": DataBool, "indisclustered": DataBool,
			"indisvalid": DataBool, "indexdef": DataText, "constraintdef": DataText,
			"contype": DataText, "condeferrable": DataBool, "condeferred": DataBool,
			"indisreplident": DataBool, "reltablespace": DataInt,
		}
	case "pg_catalog.icoria_constraint_detail":
		valid = map[string]DataType{
			"schemaname": DataText, "tablename": DataText, "conname": DataText,
			"contype": DataText, "condef": DataText, "onschema": DataText,
			"ontable": DataText,
		}
	default:
		return
	}
	for _, col := range table.Columns {
		kind, ok := valid[col.Name]
		ct, err := columnType(col)
		if !ok || err != nil || ct.Kind != kind {
			return
		}
		delete(valid, col.Name)
	}
	if len(valid) != 0 {
		return
	}
	if s.systemTables == nil {
		s.systemTables = make(map[string]virtualTable)
	}
	s.systemTables[name] = virtualTable{table: table}
}

func isSystemSchema(name QualifiedName) bool {
	return len(name) == 2 && (strings.EqualFold(name[0], "pg_catalog") || strings.EqualFold(name[0], "information_schema"))
}

func (s *Session) virtualTable(name QualifiedName) (Table, bool) {
	if s == nil || len(name) != 2 {
		return Table{}, false
	}
	if !strings.EqualFold(name[0], "pg_catalog") && !strings.EqualFold(name[0], "information_schema") {
		return Table{}, false
	}
	v, ok := s.systemTables[name[0]+"."+name[1]]
	return v.table, ok
}

func (s *Session) systemTableRows(name QualifiedName) [][]Value {
	if s == nil || len(name) != 2 {
		return nil
	}
	key := name[0] + "." + name[1]
	v, ok := s.systemTables[key]
	if !ok {
		return nil
	}
	switch key {
	case "information_schema.views", "information_schema.routines", "information_schema.triggers":
		// Belum ada DDL untuk objek ini. Jangan menyalin katalog untuk hasil kosong.
		return nil
	}
	tables := s.catalog.Tables()
	values := make([]map[string]Value, 0)
	switch key {
	case "pg_catalog.icoria_relations":
		for _, table := range tables {
			values = append(values, map[string]Value{
				"oid": NewIntValue(int64(table.ID)), "nspname": NewTextValue(table.Schema()),
				"relname": NewTextValue(table.ObjectName()),
			})
		}
	case "pg_catalog.pg_tables":
		for _, table := range tables {
			values = append(values, map[string]Value{
				"schemaname": NewTextValue(table.Schema()), "tablename": NewTextValue(table.ObjectName()),
				"tableowner": NewTextValue(s.runtime.user), "tablespace": NullValue(),
				"hasindexes": NewBoolValue(len(table.Indexes) > 0), "hasrules": NewBoolValue(false),
			})
		}
	case "information_schema.schemata":
		schemas := map[string]struct{}{DefaultSchema: {}}
		for _, table := range tables {
			schemas[table.Schema()] = struct{}{}
		}
		ordered := make([]string, 0, len(schemas))
		for schema := range schemas {
			ordered = append(ordered, schema)
		}
		sort.Strings(ordered)
		for _, schema := range ordered {
			values = append(values, map[string]Value{"catalog_name": NewTextValue(s.runtime.database), "schema_name": NewTextValue(schema), "schema_owner": NewTextValue(s.runtime.user)})
		}
	case "information_schema.tables":
		for _, table := range tables {
			values = append(values, map[string]Value{
				"table_catalog": NewTextValue(s.runtime.database), "table_schema": NewTextValue(table.Schema()),
				"table_name": NewTextValue(table.ObjectName()), "table_type": NewTextValue("BASE TABLE"),
				"is_insertable_into": NewTextValue("YES"), "is_typed": NewTextValue("NO"),
			})
		}
	case "information_schema.columns":
		for _, table := range tables {
			for i, column := range table.Columns {
				ct, err := columnType(column)
				if err != nil {
					continue
				}
				dataType, udt := informationSchemaType(column.Type.Name, ct)
				maximum, precision, scale := NullValue(), NullValue(), NullValue()
				if ct.Length > 0 {
					maximum = NewIntValue(int64(ct.Length))
				}
				if ct.Precision > 0 {
					precision, scale = NewIntValue(int64(ct.Precision)), NewIntValue(int64(ct.Scale))
				}
				nullable := "YES"
				if column.NotNull {
					nullable = "NO"
				}
				values = append(values, map[string]Value{
					"table_catalog": NewTextValue(s.runtime.database), "table_schema": NewTextValue(table.Schema()),
					"table_name": NewTextValue(table.ObjectName()), "column_name": NewTextValue(column.Name),
					"ordinal_position": NewIntValue(int64(i + 1)), "column_default": textOrNull(column.Default),
					"is_nullable": NewTextValue(nullable), "data_type": NewTextValue(dataType),
					"character_maximum_length": maximum, "numeric_precision": precision, "numeric_scale": scale,
					"udt_catalog": NewTextValue(s.runtime.database), "udt_schema": NewTextValue("pg_catalog"), "udt_name": NewTextValue(udt),
					"is_identity": NewTextValue("NO"), "is_generated": NewTextValue("NEVER"),
				})
			}
		}
	case "pg_catalog.pg_indexes":
		for _, record := range virtualIndexRecords(tables) {
			values = append(values, map[string]Value{
				"schemaname": record["schemaname"], "tablename": record["tablename"],
				"indexname": record["relname"], "tablespace": NullValue(),
				"indexdef": record["indexdef"],
			})
		}
	case "pg_catalog.icoria_index_detail":
		values = append(values, virtualIndexRecords(tables)...)
	case "pg_catalog.icoria_constraint_detail":
		values = append(values, virtualConstraintRecords(tables)...)
	default:
		return nil
	}
	rows := make([][]Value, 0, len(values))
	for _, record := range values {
		row := make([]Value, len(v.table.Columns))
		for i, col := range v.table.Columns {
			if value, ok := record[col.Name]; ok {
				row[i] = value
			} else {
				row[i] = NullValue()
			}
		}
		for i := range row {
			cast, err := coerceColumnValue(v.table.Columns[i], row[i])
			if err != nil {
				row = nil
				break
			}
			row[i] = cast
			if v.table.Columns[i].NotNull && row[i].IsNull() {
				row = nil
				break
			}
		}
		if row == nil {
			continue
		}
		rows = append(rows, row)
	}
	return rows
}

func textOrNull(value string) Value {
	if value == "" {
		return NullValue()
	}
	return NewTextValue(value)
}

// virtualIndexRecords membentuk baris katalog indeks dari definisi tabel:
// primary key dan constraint UNIQUE disintesiskan seperti indeks PostgreSQL
// agar psql dapat menampilkan bagian Indexes, sedangkan indeks sekunder
// diekspos apa adanya.
func virtualIndexRecords(tables []Table) []map[string]Value {
	var records []map[string]Value
	for _, table := range tables {
		schema := table.Schema()
		name := table.ObjectName()
		add := func(indexName string, primary, unique bool, constraintDef, contype, indexDef string) {
			records = append(records, map[string]Value{
				"schemaname": NewTextValue(schema), "tablename": NewTextValue(name),
				"relname": NewTextValue(indexName), "indisprimary": NewBoolValue(primary),
				"indisunique": NewBoolValue(unique), "indisclustered": NewBoolValue(false),
				"indisvalid": NewBoolValue(true), "indexdef": NewTextValue(indexDef),
				"constraintdef": textOrNull(constraintDef), "contype": textOrNull(contype),
				"condeferrable": NewBoolValue(false), "condeferred": NewBoolValue(false),
				"indisreplident": NewBoolValue(false), "reltablespace": NullValue(),
			})
		}
		indexDef := func(indexName string, unique bool, columns []string) string {
			kind := "INDEX"
			if unique {
				kind = "UNIQUE INDEX"
			}
			return "CREATE " + kind + " " + indexName + " ON " + schema + "." + name + " USING btree (" + strings.Join(columns, ", ") + ")"
		}
		if table.PrimaryKey != nil {
			indexName := table.PrimaryKey.Name
			if indexName == "" {
				indexName = name + "_pkey"
			}
			columns := strings.Join(table.PrimaryKey.Columns, ", ")
			add(indexName, true, true, "PRIMARY KEY ("+columns+")", "p", indexDef(indexName, true, table.PrimaryKey.Columns))
		}
		for _, unique := range table.Uniques {
			indexName := unique.Name
			if indexName == "" {
				indexName = name + "_" + strings.Join(unique.Columns, "_") + "_key"
			}
			columns := strings.Join(unique.Columns, ", ")
			add(indexName, false, true, "UNIQUE ("+columns+")", "u", indexDef(indexName, true, unique.Columns))
		}
		for _, index := range table.Indexes {
			add(index.Name, false, index.Unique, "", "", indexDef(index.Name, index.Unique, index.Columns))
		}
	}
	return records
}

// virtualConstraintRecords membentuk baris CHECK dan FOREIGN KEY dari
// katalog tabel. Nama constraint yang tidak diberikan pengguna disintesiskan
// mengikuti pola default PostgreSQL agar psql dapat menampilkannya.
func virtualConstraintRecords(tables []Table) []map[string]Value {
	var records []map[string]Value
	for _, table := range tables {
		schema := table.Schema()
		name := table.ObjectName()
		used := make(map[string]struct{})
		uniqueName := func(preferred, base string) string {
			candidate := preferred
			if candidate == "" {
				candidate = base
			}
			if _, exists := used[candidate]; !exists {
				used[candidate] = struct{}{}
				return candidate
			}
			for suffix := 1; ; suffix++ {
				candidate = base + strconv.Itoa(suffix)
				if _, exists := used[candidate]; !exists {
					used[candidate] = struct{}{}
					return candidate
				}
			}
		}
		for _, check := range table.Checks {
			conname := uniqueName(check.Name, name+"_check")
			records = append(records, map[string]Value{
				"schemaname": NewTextValue(schema), "tablename": NewTextValue(name),
				"conname": NewTextValue(conname), "contype": NewTextValue("c"),
				"condef":   NewTextValue("CHECK (" + check.Expr + ")"),
				"onschema": NullValue(), "ontable": NullValue(),
			})
		}
		for _, fk := range table.ForeignKeys {
			base := name + "_" + strings.Join(fk.Columns, "_") + "_fkey"
			conname := uniqueName(fk.Name, base)
			refSchema, refTable := DefaultSchema, ""
			if len(fk.Ref) >= 2 {
				refSchema, refTable = fk.Ref[0], fk.Ref[1]
			} else if len(fk.Ref) == 1 {
				refTable = fk.Ref[0]
			}
			refColumns := fk.RefColumns
			def := "FOREIGN KEY (" + strings.Join(fk.Columns, ", ") + ") REFERENCES " + refSchema + "." + refTable
			if len(refColumns) > 0 {
				def += "(" + strings.Join(refColumns, ", ") + ")"
			}
			records = append(records, map[string]Value{
				"schemaname": NewTextValue(schema), "tablename": NewTextValue(name),
				"conname": NewTextValue(conname), "contype": NewTextValue("f"),
				"condef":   NewTextValue(def),
				"onschema": NewTextValue(refSchema), "ontable": NewTextValue(refTable),
			})
		}
	}
	return records
}

func informationSchemaType(original string, ct ColumnType) (dataType, udt string) {
	switch ct.Kind {
	case DataInt:
		switch strings.ToUpper(original) {
		case "SMALLINT":
			return "smallint", "int2"
		case "BIGINT":
			return "bigint", "int8"
		default:
			return "integer", "int4"
		}
	case DataBool:
		return "boolean", "bool"
	case DataText:
		switch strings.ToUpper(original) {
		case "CHAR", "CHARACTER":
			return "character", "bpchar"
		case "VARCHAR", "CHARACTER VARYING":
			return "character varying", "varchar"
		default:
			return "text", "text"
		}
	case DataBytes:
		return "bytea", "bytea"
	case DataTimestamp:
		return "timestamp without time zone", "timestamp"
	case DataNumeric:
		return "numeric", "numeric"
	case DataUUID:
		return "uuid", "uuid"
	default:
		return "unknown", "unknown"
	}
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
	if isSystemSchema(ref.Name) {
		table, ok := s.virtualTable(ref.Name)
		if !ok {
			return binding{}, nil, errs.New("IC3012", "relasi katalog sistem belum tersedia: "+strings.Join(ref.Name, "."), nil)
		}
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
	if isSystemSchema(ref.Name) {
		table, ok := s.virtualTable(ref.Name)
		if !ok {
			return binding{}, nil, errs.New("IC3012", "relasi katalog sistem belum tersedia: "+strings.Join(ref.Name, "."), nil)
		}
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
		if supportsRangeScan(s.store) {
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
