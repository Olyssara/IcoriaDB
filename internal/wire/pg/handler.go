package pg

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/sql"
)

// ServerVersion dilaporkan lewat ParameterStatus server_version.
const ServerVersion = "16.0 (IcoriaDB)"

type pgStatement struct {
	source     string
	empty      bool
	ast        sql.Statement
	prepared   *sql.PreparedStatement
	paramCount int
	paramOIDs  []uint32
	paramTypes []sql.ColumnType
	columns    []sql.ResultColumn
}

type pgPortal struct {
	stmt     *pgStatement
	params   []sql.Value
	formats  []int16
	result   *sql.Result
	executed bool
	sentRows int
	complete bool
	tag      string
}

type queryHandler struct {
	conn          *Conn
	session       *sql.Session
	w             *bufio.Writer
	statements    map[string]*pgStatement
	portals       map[string]*pgPortal
	extendedError bool
	reported      map[string]string
}

// Serve menjalankan sesi query pada koneksi yang sudah lulus handshake:
// mengirim ParameterStatus, BackendKeyData, dan ReadyForQuery awal, lalu
// memproses Simple Query, Extended Query (Parse/Bind/Describe/Execute/
// Close/Flush/Sync), pipelining, dan Terminate sampai koneksi ditutup atau
// context dibatalkan. Serve tidak menutup koneksi; pemanggil tetap
// bertanggung jawab menutupnya.
func (c *Conn) Serve(ctx context.Context, session *sql.Session) error {
	if c == nil || c.conn == nil {
		return errs.New("IC4002", "koneksi belum terhubung", nil)
	}
	if session == nil {
		return errs.New("IC2004", "Session SQL nil", nil)
	}
	defer session.RollbackActive()
	database, ok := c.Param("database")
	if !ok || database == "" {
		database = c.User()
	}
	session.SetRuntimeInfo(c.User(), database, "PostgreSQL "+ServerVersion)
	if app, ok := c.Param("application_name"); ok {
		session.SetRuntimeSetting("application_name", app)
	}
	session.SetSystemCatalog("pg_catalog.pg_tables", sql.Table{
		Name: sql.QualifiedName{"pg_catalog", "pg_tables"},
		Columns: []sql.Column{
			{Name: "schemaname", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "tablename", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "tableowner", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "tablespace", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "hasindexes", Type: sql.TypeName{Name: "BOOLEAN"}},
			{Name: "hasrules", Type: sql.TypeName{Name: "BOOLEAN"}},
		},
	})
	session.SetSystemCatalog("information_schema.schemata", systemTable("schemata", []string{"catalog_name", "schema_name", "schema_owner"}))
	session.SetSystemCatalog("pg_catalog.icoria_relations", sql.Table{
		Name: sql.QualifiedName{"pg_catalog", "icoria_relations"},
		Columns: []sql.Column{
			{Name: "oid", Type: sql.TypeName{Name: "BIGINT"}},
			{Name: "nspname", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "relname", Type: sql.TypeName{Name: "TEXT"}},
		},
	})
	session.SetSystemCatalog("information_schema.tables", systemTable("tables", []string{"table_catalog", "table_schema", "table_name", "table_type", "is_insertable_into", "is_typed"}))
	session.SetSystemCatalog("information_schema.views", systemTable("views", []string{
		"table_catalog", "table_schema", "table_name", "view_definition", "check_option", "is_updatable", "is_insertable_into",
	}))
	session.SetSystemCatalog("information_schema.routines", systemTable("routines", []string{
		"specific_catalog", "specific_schema", "specific_name", "routine_catalog", "routine_schema", "routine_name", "routine_type", "data_type",
	}))
	session.SetSystemCatalog("information_schema.triggers", systemTable("triggers", []string{
		"trigger_catalog", "trigger_schema", "trigger_name", "event_manipulation", "event_object_catalog", "event_object_schema", "event_object_table", "action_statement", "action_orientation", "action_timing",
	}))
	session.SetSystemCatalog("information_schema.columns", systemTable("columns", []string{
		"table_catalog", "table_schema", "table_name", "column_name", "ordinal_position", "column_default", "is_nullable", "data_type",
		"character_maximum_length", "numeric_precision", "numeric_scale", "udt_catalog", "udt_schema", "udt_name", "is_identity", "is_generated",
	}))
	session.SetSystemCatalog("pg_catalog.pg_indexes", sql.Table{
		Name: sql.QualifiedName{"pg_catalog", "pg_indexes"},
		Columns: []sql.Column{
			{Name: "schemaname", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "tablename", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "indexname", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "tablespace", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "indexdef", Type: sql.TypeName{Name: "TEXT"}},
		},
	})
	session.SetSystemCatalog("pg_catalog.icoria_index_detail", sql.Table{
		Name: sql.QualifiedName{"pg_catalog", "icoria_index_detail"},
		Columns: []sql.Column{
			{Name: "schemaname", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "tablename", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "relname", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "indisprimary", Type: sql.TypeName{Name: "BOOLEAN"}},
			{Name: "indisunique", Type: sql.TypeName{Name: "BOOLEAN"}},
			{Name: "indisclustered", Type: sql.TypeName{Name: "BOOLEAN"}},
			{Name: "indisvalid", Type: sql.TypeName{Name: "BOOLEAN"}},
			{Name: "indexdef", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "constraintdef", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "contype", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "condeferrable", Type: sql.TypeName{Name: "BOOLEAN"}},
			{Name: "condeferred", Type: sql.TypeName{Name: "BOOLEAN"}},
			{Name: "indisreplident", Type: sql.TypeName{Name: "BOOLEAN"}},
			{Name: "reltablespace", Type: sql.TypeName{Name: "BIGINT"}},
		},
	})
	session.SetSystemCatalog("pg_catalog.icoria_constraint_detail", sql.Table{
		Name: sql.QualifiedName{"pg_catalog", "icoria_constraint_detail"},
		Columns: []sql.Column{
			{Name: "schemaname", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "tablename", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "conname", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "contype", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "condef", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "onschema", Type: sql.TypeName{Name: "TEXT"}},
			{Name: "ontable", Type: sql.TypeName{Name: "TEXT"}},
		},
	})
	if ctx == nil {
		return errs.New("IC2004", "context Serve nil", nil)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("pg: serve dibatalkan: %w", err)
	}
	serveCtx, cancelServe := context.WithCancel(ctx)
	stopSupervisor := c.startTxnSupervisor(serveCtx, session)
	defer func() {
		cancelServe()
		if stopSupervisor != nil {
			stopSupervisor()
		}
	}()
	h := &queryHandler{
		conn:       c,
		session:    session,
		w:          bufio.NewWriterSize(c.conn, 64*1024),
		statements: make(map[string]*pgStatement),
		portals:    make(map[string]*pgPortal),
		reported: map[string]string{
			"application_name":            "",
			"client_encoding":             "UTF8",
			"DateStyle":                   "ISO, MDY",
			"IntervalStyle":               "postgres",
			"standard_conforming_strings": "on",
			"TimeZone":                    "UTC",
		},
	}
	return h.serve(serveCtx)
}

// startTxnSupervisor menjalankan goroutine pengawas timeout transaksi milik
// satu koneksi. Goroutine selalu selesai saat context dibatalkan dan
// dikembalikan fungsi tunggu. Nilai nil berarti pengawas nonaktif.
func (c *Conn) startTxnSupervisor(ctx context.Context, session *sql.Session) func() {
	if c == nil || c.env == nil || session == nil {
		return nil
	}
	idleTimeout, maxAge := session.TransactionTimeouts()
	if idleTimeout <= 0 && maxAge <= 0 {
		return nil
	}
	shortest := idleTimeout
	if shortest <= 0 || (maxAge > 0 && maxAge < shortest) {
		shortest = maxAge
	}
	interval := shortest / 4
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	if interval > time.Second {
		interval = time.Second
	}
	clock := c.env.Clock()
	var wg sync.WaitGroup
	wg.Add(1)
	c.env.Go(func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case <-clock.After(interval):
			}
			if err := session.ExpireTransactionIfTimedOut(clock.Now()); err != nil {
				return
			}
		}
	})
	return wg.Wait
}

func systemTable(name string, columns []string) sql.Table {
	table := sql.Table{Name: sql.QualifiedName{"information_schema", name}, Columns: make([]sql.Column, len(columns))}
	for i, column := range columns {
		typ := "TEXT"
		if column == "ordinal_position" || column == "character_maximum_length" || column == "numeric_precision" || column == "numeric_scale" {
			typ = "BIGINT"
		}
		table.Columns[i] = sql.Column{Name: column, Type: sql.TypeName{Name: typ}}
	}
	return table
}

func (h *queryHandler) serve(ctx context.Context) error {
	if err := h.writeStartup(); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("pg: serve dibatalkan: %w", err)
		}
		msg, err := h.conn.ReadMessage()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			var ie *errs.Error
			if errors.As(err, &ie) {
				return h.fatal(ie)
			}
			return errs.Wrap(err, "IC4002", "baca pesan protokol gagal")
		}
		if err := h.consumeFatalError(); err != nil {
			return err
		}
		// Klien dapat menunggu hasil Parse/Describe sebelum mengirim Sync.
		// Flush hanya mengirim keluaran; status gagal tetap aktif.
		if h.extendedError && msg.Type != MsgFlush && msg.Type != MsgSync && msg.Type != MsgTerminate {
			continue
		}
		switch msg.Type {
		case MsgQuery:
			h.extendedError = false
			if err := h.handleSimple(ctx, msg.Payload); err != nil {
				return err
			}
		case MsgParse:
			if err := h.handleParse(msg.Payload); err != nil {
				return err
			}
		case MsgBind:
			if err := h.handleBind(msg.Payload); err != nil {
				return err
			}
		case MsgDescribe:
			if err := h.handleDescribe(msg.Payload); err != nil {
				return err
			}
		case MsgExecute:
			if err := h.handleExecute(ctx, msg.Payload); err != nil {
				return err
			}
		case MsgClose:
			if err := h.handleClose(msg.Payload); err != nil {
				return err
			}
		case MsgFlush:
			if err := h.flush(); err != nil {
				return err
			}
		case MsgSync:
			h.extendedError = false
			if h.session.ImplicitTransaction() {
				commitErr := h.session.FinishImplicit(ctx, true)
				h.closePortals()
				if commitErr != nil {
					if werr := h.writeQueryError(normalizeQueryError(commitErr)); werr != nil {
						return werr
					}
				}
				if err := h.writeReportedDiff(); err != nil {
					return err
				}
			}
			if err := h.writeReady(); err != nil {
				return err
			}
			if err := h.flush(); err != nil {
				return err
			}
		case MsgTerminate:
			if len(msg.Payload) != 0 {
				return h.fatal(protocolErr("Terminate membawa payload"))
			}
			return nil
		default:
			return h.fatal(protocolErr("tipe pesan frontend tidak dikenal"))
		}
	}
}

func (h *queryHandler) writeStartup() error {
	params := [][2]string{
		{"server_version", ServerVersion},
		{"server_encoding", "UTF8"},
		{"client_encoding", "UTF8"},
		{"DateStyle", "ISO, MDY"},
		{"TimeZone", "UTC"},
		{"integer_datetimes", "on"},
		{"standard_conforming_strings", "on"},
		{"IntervalStyle", "postgres"},
	}
	if app, ok := h.conn.Param("application_name"); ok && app != "" {
		params = append(params, [2]string{"application_name", app})
	}
	for _, p := range params {
		if err := wrapWriteErr(WriteParameterStatus(h.w, p[0], p[1])); err != nil {
			return err
		}
		h.reported[p[0]] = p[1]
	}
	r, err := env.NewCryptoRand()
	if err != nil {
		return errs.Wrap(err, "IC4002", "gagal menyiapkan backend key")
	}
	var key [8]byte
	if err := r.SecureBytes(key[:]); err != nil {
		return errs.Wrap(err, "IC4002", "gagal membuat backend key")
	}
	if err := wrapWriteErr(WriteBackendKeyData(h.w, binary.BigEndian.Uint32(key[:4]), binary.BigEndian.Uint32(key[4:]))); err != nil {
		return err
	}
	if err := h.writeReady(); err != nil {
		return err
	}
	return h.flush()
}

func (h *queryHandler) writeReady() error {
	return wrapWriteErr(WriteReadyForQuery(h.w, h.session.TransactionStatus()))
}

// closePortals menutup seluruh portal saat transaksi selesai. Prepared
// statement tetap dipertahankan.
func (h *queryHandler) closePortals() {
	h.portals = make(map[string]*pgPortal)
}

func (h *queryHandler) writeNotices(notices []sql.Notice) error {
	for _, notice := range notices {
		if err := wrapWriteErr(writeNoticeResponse(h.w, notice)); err != nil {
			return err
		}
	}
	return nil
}

// writeReportedDiff mengirim ParameterStatus untuk parameter yang nilainya
// berubah karena rollback transaksi (mis. SET di dalam transaksi dibatalkan).
func (h *queryHandler) writeReportedDiff() error {
	names := make([]string, 0, len(h.reported))
	for name := range h.reported {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		value, known := h.session.SessionSetting(name)
		if !known || value == h.reported[name] {
			continue
		}
		if err := wrapWriteErr(WriteParameterStatus(h.w, name, value)); err != nil {
			return err
		}
		h.reported[name] = value
	}
	return nil
}

func (h *queryHandler) flush() error {
	if err := h.w.Flush(); err != nil {
		return errs.Wrap(err, "IC4002", "flush pesan protokol gagal")
	}
	return nil
}

func (h *queryHandler) fatal(err error) error {
	_ = writeErrorResponse(h.w, err, "FATAL")
	_ = h.w.Flush()
	return err
}

// consumeFatalError mengirim dan menghapus error fatal dari pengawas timeout.
// Pemeriksaan di tengah Simple Query penting karena beberapa pernyataan
// dijalankan dalam satu pesan dan pengawas dapat mengakhiri transaksi di
// sela-sela pernyataan tersebut.
func (h *queryHandler) consumeFatalError() error {
	if fatalErr := h.session.ConsumeFatalError(); fatalErr != nil {
		return h.fatal(normalizeQueryError(fatalErr))
	}
	return nil
}

func (h *queryHandler) writeQueryError(err error) error {
	return wrapWriteErr(writeErrorResponse(h.w, err, "ERROR"))
}

func (h *queryHandler) failExtended(err error) error {
	h.session.MarkTransactionFailed()
	if werr := h.writeQueryError(normalizeQueryError(err)); werr != nil {
		return werr
	}
	// ErrorResponse disimpan di buffer keluaran dan baru di-flush pada Sync
	// atau Flush. Perintah berikutnya diabaikan sampai Sync sesuai protokol
	// Extended Query, sehingga pipelining tidak memblokir klien yang masih
	// menulis sisa batch.
	h.extendedError = true
	return nil
}

func (h *queryHandler) finishSimpleError(err error) error {
	h.session.MarkTransactionFailed()
	if h.session.ImplicitTransaction() {
		h.session.AbortImplicit()
		h.closePortals()
	}
	if werr := h.writeReportedDiff(); werr != nil {
		return werr
	}
	if werr := h.writeQueryError(normalizeQueryError(err)); werr != nil {
		return werr
	}
	if werr := h.writeReady(); werr != nil {
		return werr
	}
	return h.flush()
}

func wrapWriteErr(err error) error {
	if err == nil {
		return nil
	}
	var ie *errs.Error
	if errors.As(err, &ie) {
		return err
	}
	return errs.Wrap(err, "IC4002", "tulis pesan protokol gagal")
}

func normalizeQueryError(err error) error {
	return sql.NormalizeError(err)
}

func rewritePSQLTableList(query string) string {
	const compatible = `SELECT table_schema AS "Schema", table_name AS "Name", 'table' AS "Type", current_user AS "Owner"
FROM information_schema.tables
WHERE table_schema <> 'pg_catalog' AND table_schema <> 'information_schema'`
	trimmed := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(query), ";"))
	normalized := strings.Join(strings.Fields(trimmed), " ")
	lower := strings.ToLower(normalized)
	if !strings.Contains(lower, "from pg_catalog.pg_class c") {
		return query
	}
	visible := strings.Contains(lower, "pg_catalog.pg_table_is_visible(c.oid)")
	if !visible && !strings.Contains(lower, "n.nspname operator(pg_catalog.~)") {
		return query
	}
	filter, ok := psqlFilters(normalized)
	if !ok {
		return query
	}
	if strings.Contains(lower, "c.relkind in (") {
		kinds := psqlRelKinds(lower)
		if strings.Contains(kinds, "'r'") || strings.Contains(kinds, "'p'") {
			if strings.Contains(lower, "c.relacl") && strings.Contains(lower, "attacl") {
				return `SELECT table_schema AS "Schema", table_name AS "Name", 'table' AS "Type", NULL AS "Access privileges", NULL AS "Column privileges", NULL AS "Policies" FROM information_schema.tables WHERE true` + filter.where("table_schema", "table_name") + " ORDER BY 1,2"
			}
			return compatible + filter.where("table_schema", "table_name") + "\nORDER BY 1,2"
		}
		if strings.Contains(kinds, "'i'") {
			return `SELECT schemaname AS "Schema", relname AS "Name", 'index' AS "Type", current_user AS "Owner", tablename AS "Table" FROM pg_catalog.icoria_index_detail WHERE true` + filter.where("schemaname", "relname") + " ORDER BY 1,2"
		}
		return `SELECT NULL AS "Schema", NULL AS "Name", NULL AS "Type", NULL AS "Owner" WHERE false`
	}
	if strings.HasPrefix(lower, "select c.oid, n.nspname, c.relname from pg_catalog.pg_class c ") && strings.HasSuffix(lower, "order by 2, 3") {
		return `SELECT oid, nspname, relname FROM pg_catalog.icoria_relations WHERE true` + filter.where("nspname", "relname") + " ORDER BY 2, 3"
	}
	return query
}

type psqlFilter [2]string

func (f psqlFilter) where(schema, relation string) string {
	var suffix string
	for i, col := range []string{schema, relation} {
		if f[i] != "" {
			suffix += " AND " + col + f[i]
		}
	}
	return suffix
}

// psqlFilters mengenali nama eksak dan awalan dari psql. Pola yang tidak
// dikenali tidak boleh diam-diam memperluas hasil ke semua tabel.
func psqlFilters(query string) (psqlFilter, bool) {
	var predicates psqlFilter
	matched := 0
	for i, field := range []string{"n.nspname", "c.relname"} {
		_, tail, found := strings.Cut(query, field+" OPERATOR(pg_catalog.~) '")
		if !found {
			continue
		}
		matched++
		pattern, _, ok := strings.Cut(tail, "' COLLATE pg_catalog.default")
		if !ok {
			return psqlFilter{}, false
		}
		prefix := strings.HasSuffix(pattern, ".*)$")
		if prefix {
			pattern = strings.TrimSuffix(pattern, ".*)$") + ")$"
		}
		name, ok := psqlExactName(pattern)
		if !ok || strings.ContainsAny(name, "'\\") {
			return psqlFilter{}, false
		}
		predicates[i] = " = '" + name + "'"
		if prefix {
			escaped := strings.NewReplacer("_", `\_`, "%", `\%`).Replace(name)
			predicates[i] = " LIKE '" + escaped + "%'"
		}
	}
	if strings.Count(strings.ToLower(query), "operator(pg_catalog.~)") != matched {
		return psqlFilter{}, false
	}
	if predicates[0] == "" {
		predicates[0] = " = 'public'"
	}
	return predicates, true
}

// ID katalog tetap membedakan tabel bernama sama antar-skema. Nama teks
// masih diterima untuk kueri deskripsi dari versi sebelumnya.
func psqlDetail(name, schema, table string) string {
	id, err := strconv.ParseInt(name, 10, 64)
	if err != nil || id <= 0 {
		return " WHERE " + table + " = '" + strings.ReplaceAll(name, "'", "''") + "'"
	}
	return " JOIN pg_catalog.icoria_relations r ON r.nspname = " + schema +
		" AND r.relname = " + table + " WHERE r.oid = " + strconv.FormatInt(id, 10)
}

func psqlRelationName(query string) (string, bool) {
	for _, key := range []string{
		"where c.oid = '", "where a.attrelid = '", "where conrelid = '", "where i.indrelid = '",
		"where r.conrelid = '", "where r.confrelid = '", "where confrelid = '", "pg_partition_ancestors('",
	} {
		start := strings.Index(query, key)
		if start < 0 {
			continue
		}
		valueStart := start + len(key)
		end := strings.IndexByte(query[valueStart:], '\'')
		if end > 0 {
			return query[valueStart : valueStart+end], true
		}
	}
	return "", false
}

// psqlRelKinds mengambil daftar literal relkind dari klausa IN psql. Hasil
// kosong berarti pola tidak dikenali dan query tidak ditulis ulang.
func psqlRelKinds(lower string) string {
	start := strings.Index(lower, "c.relkind in (")
	if start < 0 {
		return ""
	}
	start += len("c.relkind in (")
	end := strings.IndexByte(lower[start:], ')')
	if end <= 0 {
		return ""
	}
	return lower[start : start+end]
}

func psqlExactName(pattern string) (string, bool) {
	if !strings.HasPrefix(pattern, "^(") || !strings.HasSuffix(pattern, ")$") {
		return "", false
	}
	pattern = pattern[2 : len(pattern)-2]
	var name strings.Builder
	for i := 0; i < len(pattern); i++ {
		if pattern[i] == '\\' {
			i++
			if i == len(pattern) {
				return "", false
			}
			name.WriteByte(pattern[i])
			continue
		}
		if strings.ContainsRune(`.+*?[](){}|^$`, rune(pattern[i])) {
			return "", false
		}
		name.WriteByte(pattern[i])
	}
	return name.String(), name.Len() > 0
}

func (h *queryHandler) handleSimple(ctx context.Context, payload []byte) error {
	query, err := DecodeQuery(payload)
	if err != nil {
		return h.finishSimpleError(err)
	}
	query = rewritePSQLQuery(query)
	h.session.SetWireActive(true)
	defer h.session.SetWireActive(false)
	stmts, err := sql.Parse(query, sql.Postgres)
	if err != nil {
		return h.finishSimpleError(sql.NormalizeErrorWithSource(err, query))
	}
	if len(stmts) == 0 {
		if werr := wrapWriteErr(writeEmptyQueryResponse(h.w)); werr != nil {
			return werr
		}
		if werr := h.writeReady(); werr != nil {
			return werr
		}
		return h.flush()
	}
	if len(stmts) > 1 && !h.session.InTransaction() {
		if err := h.session.BeginImplicitMulti(ctx); err != nil {
			return h.finishSimpleError(err)
		}
	}
	for i, stmt := range stmts {
		if err := h.consumeFatalError(); err != nil {
			return err
		}
		if copyStmt, ok := stmt.(*sql.CopyStmt); ok {
			stop, err := h.handleCopySimple(ctx, copyStmt)
			if err != nil {
				return err
			}
			if stop {
				return nil
			}
			if err := h.consumeFatalError(); err != nil {
				return err
			}
			continue
		}
		prevInTxn := h.session.InTransaction()
		var previous string
		if cfg, ok := stmt.(*sql.ConfigStmt); ok {
			previous, _ = h.session.SessionSetting(cfg.Name)
		}
		res, err := h.session.Execute(ctx, stmt)
		if fatalErr := h.session.ConsumeFatalError(); fatalErr != nil {
			return h.fatal(normalizeQueryError(fatalErr))
		}
		if err != nil {
			return h.finishSimpleError(err)
		}
		if prevInTxn && !h.session.InTransaction() {
			h.closePortals()
			if err := h.writeReportedDiff(); err != nil {
				return err
			}
		}
		if !h.session.InTransaction() && i < len(stmts)-1 {
			if err := h.session.BeginImplicit(ctx); err != nil {
				return h.finishSimpleError(err)
			}
		}
		if res != nil {
			if err := h.writeNotices(res.Notices); err != nil {
				return h.finishSimpleError(err)
			}
		}
		if err := h.writeSimpleResult(stmt, res); err != nil {
			return h.finishSimpleError(err)
		}
		if value, changed := h.settingChanged(stmt, previous); changed {
			name := stmt.(*sql.ConfigStmt).Name
			if werr := wrapWriteErr(WriteParameterStatus(h.w, name, value)); werr != nil {
				return werr
			}
			h.reported[name] = value
		}
		if _, ok := stmt.(*sql.RollbackToStmt); ok {
			if werr := h.writeReportedDiff(); werr != nil {
				return werr
			}
		}
	}
	if err := h.consumeFatalError(); err != nil {
		return err
	}
	if h.session.ImplicitTransaction() {
		commitErr := h.session.FinishImplicit(ctx, true)
		h.closePortals()
		if commitErr != nil {
			return h.finishSimpleError(commitErr)
		}
		if err := h.writeReportedDiff(); err != nil {
			return err
		}
	}
	if werr := h.writeReady(); werr != nil {
		return werr
	}
	return h.flush()
}

// settingChanged melaporkan nilai parameter sesi baru bila SET mengubahnya.
// ParameterStatus hanya dikirim untuk perubahan agar klien seperti pgx yang
// memantau ParameterStatus tidak menerima nilai ganda.
func (h *queryHandler) settingChanged(stmt sql.Statement, previous string) (string, bool) {
	cfg, ok := stmt.(*sql.ConfigStmt)
	if !ok || cfg.Show {
		return "", false
	}
	value, known := h.session.SessionSetting(cfg.Name)
	if !known || value == previous {
		return "", false
	}
	return value, true
}

func (h *queryHandler) handleCopySimple(ctx context.Context, stmt *sql.CopyStmt) (bool, error) {
	if stmt.Direction == sql.CopyIn {
		return h.handleCopyIn(ctx, stmt)
	}
	return h.handleCopyOut(ctx, stmt)
}

// handleCopyIn menjalankan COPY FROM STDIN: mengirim CopyInResponse lalu
// membaca CopyData hingga CopyDone/CopyFail. Data diakumulasi dengan batas
// MaxCopyDataSize dan dimasukkan secara atomik setelah CopyDone.
func (h *queryHandler) handleCopyIn(ctx context.Context, stmt *sql.CopyStmt) (bool, error) {
	cols, err := h.session.DescribeCopy(stmt)
	if err != nil {
		return true, h.finishSimpleError(err)
	}
	opts, err := sql.ResolveCopyOptions(stmt)
	if err != nil {
		return true, h.finishSimpleError(err)
	}
	var overall int16
	perCol := make([]int16, len(cols))
	if opts.Format == "binary" {
		overall = 1
		for i := range perCol {
			perCol[i] = 1
		}
	}
	if werr := wrapWriteErr(writeCopyInResponse(h.w, overall, perCol)); werr != nil {
		return true, werr
	}
	if err := h.flush(); err != nil {
		return true, err
	}
	var data []byte
	var copyErr error
	failed := false
	for {
		if err := ctx.Err(); err != nil {
			return true, err
		}
		msg, err := h.conn.ReadMessage()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return true, nil
			}
			var ie *errs.Error
			if errors.As(err, &ie) {
				return true, h.fatal(ie)
			}
			return true, errs.Wrap(err, "IC4002", "baca pesan protokol gagal")
		}
		switch msg.Type {
		case MsgCopyData:
			if failed {
				continue
			}
			if len(data) > sql.MaxCopyDataSize-len(msg.Payload) {
				copyErr = errs.New("IC6002", "data COPY melebihi batas 64 MiB", nil)
				failed = true
				data = nil
				continue
			}
			data = append(data, msg.Payload...)
		case MsgCopyDone:
			if err := DecodeCopyDone(msg.Payload); err != nil {
				return true, h.fatal(err)
			}
			if failed {
				return true, h.finishSimpleError(copyErr)
			}
			n, err := h.session.CopyFrom(ctx, stmt, data)
			if err != nil {
				return true, h.finishSimpleError(err)
			}
			if werr := wrapWriteErr(writeCommandComplete(h.w, fmt.Sprintf("COPY %d", n))); werr != nil {
				return true, werr
			}
			return false, nil
		case MsgCopyFail:
			reason, err := DecodeCopyFail(msg.Payload)
			if err != nil {
				return true, h.fatal(err)
			}
			if failed {
				return true, h.finishSimpleError(copyErr)
			}
			return true, h.finishSimpleError(errs.New("IC3013", "COPY dibatalkan klien: "+reason, nil))
		default:
			return true, h.fatal(protocolErr("pesan tidak valid selama COPY IN"))
		}
	}
}

// handleCopyOut menjalankan COPY TO STDOUT: seluruh data diserialisasi lebih
// dulu (dengan batas MaxCopyDataSize), lalu dikirim sebagai CopyOutResponse,
// CopyData, CopyDone, dan CommandComplete.
func (h *queryHandler) handleCopyOut(ctx context.Context, stmt *sql.CopyStmt) (bool, error) {
	res, err := h.session.CopyTo(ctx, stmt)
	if err != nil {
		return true, h.finishSimpleError(err)
	}
	opts, err := sql.ResolveCopyOptions(stmt)
	if err != nil {
		return true, h.finishSimpleError(err)
	}
	chunks, err := encodeCopyOutChunks(opts, res)
	if err != nil {
		return true, h.finishSimpleError(err)
	}
	var overall int16
	perCol := make([]int16, len(res.Columns))
	if opts.Format == "binary" {
		overall = 1
		for i := range perCol {
			perCol[i] = 1
		}
	}
	if werr := wrapWriteErr(writeCopyOutResponse(h.w, overall, perCol)); werr != nil {
		return true, werr
	}
	for _, chunk := range chunks {
		if werr := wrapWriteErr(writeCopyData(h.w, chunk)); werr != nil {
			return true, werr
		}
	}
	if werr := wrapWriteErr(writeCopyDone(h.w)); werr != nil {
		return true, werr
	}
	if werr := wrapWriteErr(writeCommandComplete(h.w, fmt.Sprintf("COPY %d", len(res.Rows)))); werr != nil {
		return true, werr
	}
	return false, nil
}

func (h *queryHandler) writeSimpleResult(stmt sql.Statement, res *sql.Result) error {
	if res == nil {
		res = &sql.Result{}
	}
	if len(res.Columns) > 0 {
		cols, derr := h.session.Describe(stmt)
		if derr != nil || len(cols) != len(res.Columns) {
			cols = runtimeResultColumns(res)
		} else {
			for i := range cols {
				cols[i].Name = res.Columns[i]
			}
		}
		if cfg, ok := stmt.(*sql.ConfigStmt); ok && cfg.Show {
			for i := range cols {
				cols[i].Type = sql.ColumnType{Kind: sql.DataText}
			}
		}
		fields := make([]RowDescriptionField, len(cols))
		for i, col := range cols {
			info := infoForColumnType(col.Type)
			fields[i] = RowDescriptionField{
				Name:         col.Name,
				TypeOID:      info.oid,
				TypeSize:     info.size,
				TypeModifier: info.typmod,
				Format:       0,
			}
		}
		if err := wrapWriteErr(writeRowDescription(h.w, fields)); err != nil {
			return err
		}
		for _, row := range res.Rows {
			fields := make([]DataRowField, len(cols))
			for j := range cols {
				if j >= len(row) || row[j].IsNull() {
					fields[j] = DataRowField{Null: true}
					continue
				}
				data, err := encodeValue(row[j], cols[j].Type, 0)
				if err != nil {
					return err
				}
				fields[j] = DataRowField{Data: data}
			}
			if err := wrapWriteErr(writeDataRow(h.w, fields)); err != nil {
				return err
			}
		}
	}
	return wrapWriteErr(writeCommandComplete(h.w, commandTag(stmt, res)))
}

func runtimeResultColumns(res *sql.Result) []sql.ResultColumn {
	cols := make([]sql.ResultColumn, len(res.Columns))
	for i, name := range res.Columns {
		var ct sql.ColumnType
		for _, row := range res.Rows {
			if i < len(row) && !row[i].IsNull() {
				ct = columnTypeForValue(row[i])
				break
			}
		}
		cols[i] = sql.ResultColumn{Name: name, Type: ct}
	}
	return cols
}

func (h *queryHandler) handleParse(payload []byte) error {
	m, err := DecodeParse(payload)
	if err != nil {
		return h.failExtended(err)
	}
	stmt, err := h.buildStatement(m)
	if err != nil {
		return h.failExtended(err)
	}
	if m.Statement != "" {
		if _, exists := h.statements[m.Statement]; exists {
			return h.failExtended(errs.New("IC3004", "prepared statement "+m.Statement+" sudah ada", nil))
		}
	} else {
		delete(h.portals, "")
	}
	h.statements[m.Statement] = stmt
	return wrapWriteErr(writeParseComplete(h.w))
}

func (h *queryHandler) buildStatement(m ParseMessage) (*pgStatement, error) {
	query := rewritePSQLQuery(m.Query)
	stmts, err := sql.Parse(query, sql.Postgres)
	if err != nil {
		return nil, sql.NormalizeErrorWithSource(err, query)
	}
	if len(stmts) == 0 {
		return &pgStatement{source: query, empty: true}, nil
	}
	if len(stmts) > 1 {
		return nil, errs.New("IC3001", "Parse hanya menerima satu pernyataan", nil)
	}
	ast := stmts[0]
	switch ast.(type) {
	case *sql.CopyStmt:
		return nil, errs.New("IC3012", "COPY hanya didukung pada Simple Query", nil)
	case *sql.ConfigStmt:
		columns, err := h.session.Describe(ast)
		if err != nil {
			return nil, err
		}
		return &pgStatement{source: query, ast: ast, columns: columns}, nil
	case *sql.SelectStmt, *sql.InsertStmt, *sql.UpdateStmt, *sql.DeleteStmt:
	default:
		if len(m.ParamOIDs) != 0 {
			return nil, errs.New("IC3001", "pernyataan ini tidak menerima parameter", nil)
		}
		return &pgStatement{source: query, ast: ast}, nil
	}
	ps, err := h.session.Prepare(query, sql.Postgres)
	if err != nil {
		return nil, err
	}
	paramCount := ps.ParameterCount()
	if len(m.ParamOIDs) > paramCount {
		return nil, protocolErr("jumlah tipe parameter Parse melebihi parameter pernyataan")
	}
	inferred := ps.InferParameterTypes()
	declared := ps.ParameterTypes()
	paramOIDs := make([]uint32, paramCount)
	paramTypes := make([]sql.ColumnType, paramCount)
	for i := 0; i < paramCount; i++ {
		var explicit uint32
		if i < len(m.ParamOIDs) {
			explicit = m.ParamOIDs[i]
		}
		ct := sql.ColumnType{}
		if declared != nil && i < len(declared) && declared[i].Kind != sql.DataTypeUnknown {
			ct = declared[i]
		}
		if inferred != nil && i < len(inferred) && inferred[i].Kind != sql.DataTypeUnknown && ct.Kind == sql.DataTypeUnknown {
			ct = inferred[i]
		}
		if explicit != 0 {
			if mapped, ok := columnTypeFromOID(explicit); ok {
				ct = mapped
				paramOIDs[i] = explicit
			} else if ct.Kind != sql.DataTypeUnknown {
				// OID tak dikenal jatuh kembali ke tipe hasil inferensi/deklarasi.
				paramOIDs[i] = infoForColumnType(ct).oid
			} else {
				ct = sql.ColumnType{Kind: sql.DataText}
				paramOIDs[i] = OIDText
			}
		} else {
			if ct.Kind == sql.DataTypeUnknown {
				ct = sql.ColumnType{Kind: sql.DataText}
			}
			paramOIDs[i] = infoForColumnType(ct).oid
		}
		paramTypes[i] = ct
	}
	columns, err := ps.DescribeWithParameterTypes(paramTypes)
	if err != nil {
		return nil, err
	}
	return &pgStatement{
		source:     m.Query,
		ast:        ast,
		prepared:   ps,
		paramCount: paramCount,
		paramOIDs:  paramOIDs,
		paramTypes: paramTypes,
		columns:    columns,
	}, nil
}

func (h *queryHandler) handleDescribe(payload []byte) error {
	m, err := DecodeDescribe(payload)
	if err != nil {
		return h.failExtended(err)
	}
	switch m.Target {
	case 'S':
		stmt, ok := h.statements[m.Name]
		if !ok {
			return h.failExtended(errs.New("IC3002", "prepared statement tidak ada", nil))
		}
		if err := wrapWriteErr(writeParameterDescription(h.w, stmt.paramOIDs)); err != nil {
			return err
		}
		if len(stmt.columns) == 0 {
			return wrapWriteErr(writeNoData(h.w))
		}
		return wrapWriteErr(writeRowDescription(h.w, rowDescriptionFields(stmt.columns, nil)))
	case 'P':
		portal, ok := h.portals[m.Name]
		if !ok {
			return h.failExtended(errs.New("IC3002", "portal tidak ada", nil))
		}
		if len(portal.stmt.columns) == 0 {
			return wrapWriteErr(writeNoData(h.w))
		}
		return wrapWriteErr(writeRowDescription(h.w, rowDescriptionFields(portal.stmt.columns, portal.formats)))
	default:
		return h.failExtended(protocolErr("target Describe tidak valid"))
	}
}

func rowDescriptionFields(cols []sql.ResultColumn, formats []int16) []RowDescriptionField {
	fields := make([]RowDescriptionField, len(cols))
	for i, col := range cols {
		info := infoForColumnType(col.Type)
		var format int16
		if i < len(formats) {
			format = formats[i]
		}
		fields[i] = RowDescriptionField{
			Name:         col.Name,
			TypeOID:      info.oid,
			TypeSize:     info.size,
			TypeModifier: info.typmod,
			Format:       format,
		}
	}
	return fields
}

func resolveFormatCodes(codes []int16, count int, what string) ([]int16, error) {
	out := make([]int16, count)
	switch len(codes) {
	case 0:
		return out, nil
	case 1:
		for i := range out {
			out[i] = codes[0]
		}
		return out, nil
	default:
		if len(codes) != count {
			return nil, protocolErr("jumlah format " + what + " tidak cocok")
		}
		copy(out, codes)
		return out, nil
	}
}

func (h *queryHandler) handleBind(payload []byte) error {
	m, err := DecodeBind(payload)
	if err != nil {
		return h.failExtended(err)
	}
	stmt, ok := h.statements[m.Statement]
	if !ok {
		return h.failExtended(errs.New("IC3002", "prepared statement tidak ada", nil))
	}
	if len(m.Params) != stmt.paramCount {
		return h.failExtended(protocolErr("jumlah parameter Bind tidak cocok"))
	}
	paramFormats, err := resolveFormatCodes(m.ParamFormats, stmt.paramCount, "parameter")
	if err != nil {
		return h.failExtended(err)
	}
	resultFormats, err := resolveFormatCodes(m.ResultFormats, len(stmt.columns), "hasil")
	if err != nil {
		return h.failExtended(err)
	}
	params := make([]sql.Value, stmt.paramCount)
	for i, p := range m.Params {
		var oid uint32
		if i < len(stmt.paramOIDs) {
			oid = stmt.paramOIDs[i]
		}
		ct := sql.ColumnType{Kind: sql.DataText}
		if i < len(stmt.paramTypes) {
			ct = stmt.paramTypes[i]
		}
		v, err := decodeBindParam(oid, ct, paramFormats[i], p.Value, p.Null)
		if err != nil {
			return h.failExtended(fmt.Errorf("parameter $%d: %w", i+1, err))
		}
		params[i] = v
	}
	if m.Portal != "" {
		if _, exists := h.portals[m.Portal]; exists {
			return h.failExtended(errs.New("IC3004", "portal "+m.Portal+" sudah ada", nil))
		}
	}
	h.portals[m.Portal] = &pgPortal{
		stmt:    stmt,
		params:  params,
		formats: resultFormats,
	}
	return wrapWriteErr(writeBindComplete(h.w))
}

func (h *queryHandler) handleExecute(ctx context.Context, payload []byte) error {
	m, err := DecodeExecute(payload)
	if err != nil {
		return h.failExtended(err)
	}
	portal, ok := h.portals[m.Portal]
	if !ok {
		return h.failExtended(errs.New("IC3002", "portal tidak ada", nil))
	}
	h.session.SetWireActive(true)
	defer h.session.SetWireActive(false)
	stmt := portal.stmt
	if stmt.empty {
		portal.complete = true
		return wrapWriteErr(writeEmptyQueryResponse(h.w))
	}
	if h.session.TransactionStatus() == 'E' {
		if !isTransactionExitStatement(stmt.ast) {
			return h.failExtended(errs.New("IC2011", "transaksi dibatalkan; lakukan ROLLBACK", nil))
		}
		// COMMIT/ROLLBACK pada status E harus dieksekusi ulang walaupun portal
		// sebelumnya sudah selesai, agar transaksi benar-benar diakhiri.
		portal.complete = false
		portal.executed = false
		portal.result = nil
		portal.sentRows = 0
	}
	var previousSetting string
	if cfg, ok := stmt.ast.(*sql.ConfigStmt); ok {
		previousSetting, _ = h.session.SessionSetting(cfg.Name)
	}
	if portal.complete {
		return wrapWriteErr(writeCommandComplete(h.w, portal.tag))
	}
	if !portal.executed {
		if !h.session.InTransaction() {
			if err := h.session.BeginImplicit(ctx); err != nil {
				return h.failExtended(err)
			}
		}
		prevInTxn := h.session.InTransaction()
		res, err := h.executeStatement(ctx, stmt, portal.params)
		if fatalErr := h.session.ConsumeFatalError(); fatalErr != nil {
			return h.fatal(normalizeQueryError(fatalErr))
		}
		if err != nil {
			return h.failExtended(err)
		}
		if res == nil {
			res = &sql.Result{}
		}
		portal.result = res
		portal.executed = true
		if prevInTxn && !h.session.InTransaction() {
			h.closePortals()
			if err := h.writeReportedDiff(); err != nil {
				return err
			}
		}
		if err := h.writeNotices(res.Notices); err != nil {
			return err
		}
	}
	res := portal.result
	if cfg, ok := stmt.ast.(*sql.ConfigStmt); ok && cfg.Show && len(res.Rows) == 1 && len(res.Columns) == 1 && portal.sentRows == 0 {
		fields := []DataRowField{{Data: []byte(res.Rows[0][0].Text)}}
		if err := wrapWriteErr(writeDataRow(h.w, fields)); err != nil {
			return err
		}
		portal.sentRows = 1
	}
	cols := stmt.columns
	if len(cols) == 0 && len(res.Columns) > 0 {
		cols = runtimeResultColumns(res)
	}
	// SHOW menghasilkan satu baris teks yang dikirim di atas; PostgreSQL tidak
	// pernah memenggal SHOW menjadi PortalSuspended sehingga baris itu juga
	// dihitung untuk CommandComplete.
	specialShow := false
	if cfg, ok := stmt.ast.(*sql.ConfigStmt); ok && cfg.Show {
		specialShow = true
	}
	total := len(res.Rows)
	remaining := total - portal.sentRows
	limit := remaining
	if m.MaxRows > 0 && uint64(limit) > uint64(m.MaxRows) {
		limit = int(m.MaxRows)
	}
	for i := 0; i < limit; i++ {
		row := res.Rows[portal.sentRows+i]
		fields, err := encodeDataRow(row, cols, portal.formats)
		if err != nil {
			return h.failExtended(err)
		}
		if err := wrapWriteErr(writeDataRow(h.w, fields)); err != nil {
			return err
		}
	}
	portal.sentRows += limit
	if !specialShow && m.MaxRows > 0 && portal.sentRows < total {
		return wrapWriteErr(writePortalSuspended(h.w))
	}
	portal.complete = true
	portal.tag = commandTag(stmt.ast, res)
	if _, ok := stmt.ast.(*sql.RollbackToStmt); ok {
		if err := h.writeReportedDiff(); err != nil {
			return err
		}
	}
	if value, changed := h.settingChanged(stmt.ast, previousSetting); changed {
		name := stmt.ast.(*sql.ConfigStmt).Name
		if err := wrapWriteErr(WriteParameterStatus(h.w, name, value)); err != nil {
			return err
		}
		h.reported[name] = value
	}
	return wrapWriteErr(writeCommandComplete(h.w, portal.tag))
}

func encodeDataRow(row []sql.Value, cols []sql.ResultColumn, formats []int16) ([]DataRowField, error) {
	fields := make([]DataRowField, len(cols))
	for i := range cols {
		if i >= len(row) || row[i].IsNull() {
			fields[i] = DataRowField{Null: true}
			continue
		}
		var format int16
		if i < len(formats) {
			format = formats[i]
		}
		data, err := encodeValue(row[i], cols[i].Type, format)
		if err != nil {
			return nil, err
		}
		fields[i] = DataRowField{Data: data}
	}
	return fields, nil
}

func isTransactionExitStatement(stmt sql.Statement) bool {
	switch stmt.(type) {
	case *sql.CommitStmt, *sql.RollbackStmt, *sql.RollbackToStmt:
		return true
	}
	return false
}

func (h *queryHandler) executeStatement(ctx context.Context, stmt *pgStatement, params []sql.Value) (*sql.Result, error) {
	if stmt.prepared != nil {
		return stmt.prepared.Execute(ctx, params...)
	}
	if len(params) != 0 {
		return nil, errs.New("IC3010", "pernyataan tidak menerima parameter", nil)
	}
	return h.session.ExecuteSQL(ctx, stmt.source, sql.Postgres)
}

func rewritePSQLDescription(query string) (string, bool) {
	trimmed := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(query), ";"))
	normalized := strings.Join(strings.Fields(trimmed), " ")
	lower := strings.ToLower(normalized)
	if strings.Contains(lower, "from pg_catalog.pg_class c") && strings.Contains(lower, "c.relchecks") {
		// relchecks=1 membuat psql 15 menanyakan daftar CHECK; query itu
		// ditulis ulang ke katalog virtual dan tabel tanpa CHECK tetap
		// menghasilkan nol baris sehingga bagiannya tidak dicetak.
		return `SELECT 1 AS relchecks, 'r' AS relkind, true AS relhasindex, false AS relhasrules, true AS relhastriggers, false AS relrowsecurity, false AS relforcerowsecurity, false AS relhasoids, false AS relispartition, '' AS reloptions, 0 AS reltablespace, '' AS reltype, 'p' AS relpersistence, 'd' AS relreplident, 'heap' AS amname`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_attribute a") && strings.Contains(lower, "a.attnum > 0") {
		if name, ok := psqlRelationName(lower); ok {
			return `SELECT column_name AS attname, data_type AS format_type, column_default, (is_nullable = 'NO') AS attnotnull, NULL AS attcollation, '' AS attidentity, '' AS attgenerated, 'p' AS attstorage, '' AS attcompression, -1 AS attstattarget, '' AS col_description FROM information_schema.columns` + psqlDetail(name, "table_schema", "table_name") + ` ORDER BY ordinal_position`, true
		}
	}
	if strings.Contains(lower, "from pg_catalog.pg_database d") {
		return `SELECT 'postgres' AS "Name", 'icoria' AS "Owner", 'UTF8' AS "Encoding", 'C' AS "Collate", 'C' AS "Ctype", NULL AS "ICU Locale", 'libc' AS "Locale Provider", NULL AS "Access privileges"`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_roles r") {
		return `SELECT current_user AS rolname, true AS rolsuper, true AS rolinherit, true AS rolcreaterole, true AS rolcreatedb, true AS rolcanlogin, -1 AS rolconnlimit, NULL AS rolvaliduntil, NULL AS memberof, false AS rolreplication, false AS rolbypassrls`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_namespace n") && strings.Contains(lower, "n.nspname") {
		return `SELECT schema_name AS "Name", schema_owner AS "Owner" FROM information_schema.schemata ORDER BY 1`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_tablespace") {
		return `SELECT 'pg_default' AS "Name", current_user AS "Owner", NULL AS "Location"`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_extension e") && strings.Contains(lower, "e.extversion") && strings.Contains(lower, "e.extname") && strings.Contains(lower, "e.extnamespace") {
		return `SELECT NULL AS "Name", NULL AS "Version", NULL AS "Schema", NULL AS "Description" WHERE false`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_ts_config c") && strings.Contains(lower, "pg_catalog.pg_ts_config_is_visible(") {
		return `SELECT NULL AS "Schema", NULL AS "Name", NULL AS "Description" WHERE false`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_proc p") {
		return `SELECT NULL AS "Schema", NULL AS "Name", NULL AS "Result data type", NULL AS "Argument data types", NULL AS "Type" WHERE false`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_type t") {
		return `SELECT NULL AS "Schema", NULL AS "Name", NULL AS "Description" WHERE false`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_language l") {
		return `SELECT NULL AS "Name", NULL AS "Owner", false AS "Trusted", NULL AS "Description" WHERE false`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_operator o") {
		return `SELECT NULL AS "Schema", NULL AS "Name", NULL AS "Left arg type", NULL AS "Right arg type", NULL AS "Result type", NULL AS "Description" WHERE false`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_constraint") && strings.Contains(lower, "contype = 'c'") {
		if name, ok := psqlRelationName(lower); ok {
			return `SELECT conname, condef FROM pg_catalog.icoria_constraint_detail` + psqlDetail(name, "schemaname", "tablename") + ` AND contype = 'c' ORDER BY conname`, true
		}
		return `SELECT NULL AS conname, NULL AS condef WHERE false`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_constraint") && strings.Contains(lower, "contype = 'f'") {
		if strings.Contains(lower, "confrelid") && !strings.Contains(lower, "r.conrelid") {
			if name, ok := psqlRelationName(lower); ok {
				return `SELECT conname, tablename AS ontable, condef FROM pg_catalog.icoria_constraint_detail` + psqlDetail(name, "onschema", "ontable") + ` AND contype = 'f' ORDER BY conname`, true
			}
			return `SELECT NULL AS conname, NULL AS ontable, NULL AS condef WHERE false`, true
		}
		if name, ok := psqlRelationName(lower); ok {
			if strings.Contains(lower, "sametable") {
				return `SELECT true AS sametable, conname, condef, tablename AS ontable FROM pg_catalog.icoria_constraint_detail` + psqlDetail(name, "schemaname", "tablename") + ` AND contype = 'f' ORDER BY conname`, true
			}
			return `SELECT conname, tablename AS ontable, condef FROM pg_catalog.icoria_constraint_detail` + psqlDetail(name, "schemaname", "tablename") + ` AND contype = 'f' ORDER BY conname`, true
		}
		return `SELECT NULL AS conname, NULL AS ontable, NULL AS condef WHERE false`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_trigger t") {
		// IcoriaDB belum memiliki trigger; psql menanyakan trigger karena
		// relhastriggers aktif untuk mendukung tampilan FOREIGN KEY.
		return `SELECT NULL AS tgname, NULL AS tgdef, 'O' AS tgenabled, false AS tgisinternal, NULL AS parent WHERE false`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_policy pol") {
		return `SELECT NULL AS polname, false AS polpermissive, NULL AS roles, NULL AS qual, NULL AS with_check, 'ALL' AS cmd WHERE false`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_statistic_ext") {
		return `SELECT NULL AS oid, NULL AS stxrelid, NULL AS stxnamespace, NULL AS stxname, NULL AS columns, false AS ndist_enabled, false AS deps_enabled, false AS mcv_enabled, 0 AS stxstattarget WHERE false`, true
	}
	if strings.Contains(lower, "pg_catalog.pg_relation_is_publishable(") {
		return `SELECT NULL AS pubname, NULL AS publish_as, NULL AS columns WHERE false`, true
	}
	if strings.Contains(lower, "pg_catalog.pg_index i") && strings.Contains(lower, "i.indisprimary") {
		if name, ok := psqlRelationName(lower); ok {
			return `SELECT icoria_index_detail.relname, indisprimary, indisunique, indisclustered, indisvalid, indexdef, constraintdef, contype, condeferrable, condeferred, indisreplident, reltablespace FROM pg_catalog.icoria_index_detail` + psqlDetail(name, "schemaname", "tablename") + ` ORDER BY indisprimary DESC, icoria_index_detail.relname`, true
		}
		return `SELECT NULL AS relname, false AS indisprimary, false AS indisunique, false AS indisclustered, false AS indisvalid, NULL AS indexdef, NULL AS constraintdef, NULL AS contype, false AS condeferrable, false AS condeferred, false AS indisreplident, 0 AS reltablespace WHERE false`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_class c, pg_catalog.pg_inherits i") && strings.Contains(lower, "where c.oid = i.inhparent") {
		return `SELECT '' AS relname WHERE false`, true
	}
	if strings.Contains(lower, "from pg_catalog.pg_class c, pg_catalog.pg_inherits i") && strings.Contains(lower, "where c.oid = i.inhrelid") {
		return `SELECT '' AS relname, 'r' AS relkind, false AS inhdetachpending, NULL AS bound WHERE false`, true
	}
	if strings.Contains(lower, "c.oid::pg_catalog.regclass") && strings.Contains(lower, "from pg_catalog.pg_class") {
		return `SELECT NULL AS oid WHERE false`, true
	}
	if strings.Contains(lower, "::pg_catalog.regclass") && strings.Contains(lower, "from pg_catalog.pg_class") {
		return `SELECT table_name AS oid FROM information_schema.tables WHERE table_name = ''`, true
	}
	return query, false
}

func rewritePSQLQuery(query string) string {
	// Kueri introspeksi psql selalu SELECT tunggal. Jangan mengganti DML,
	// paket multi-pernyataan atau teks katalog di dalam literal pengguna.
	trimmed := strings.TrimSuffix(strings.TrimSpace(query), ";")
	if len(trimmed) < 7 || !strings.EqualFold(trimmed[:6], "SELECT") ||
		strings.Contains(trimmed, ";") || !strings.Contains(trimmed, "pg_catalog.") {
		return query
	}
	lexer := sql.NewLexer(trimmed, sql.Postgres)
	for {
		token := lexer.Next()
		if token.Type == sql.TokenEOF || token.Type == sql.TokenError {
			return query
		}
		if token.IsKeyword("FROM") {
			schema := lexer.Next()
			if schema.Type == sql.TokenIdent && schema.Lit == "pg_catalog" && lexer.Next().IsPunct(".") {
				break
			}
		}
	}
	query = rewritePSQLTableList(query)
	if rewritten, ok := rewritePSQLDescription(query); ok {
		return rewritten
	}
	return query
}

func (h *queryHandler) handleClose(payload []byte) error {
	m, err := DecodeClose(payload)
	if err != nil {
		return h.failExtended(err)
	}
	switch m.Target {
	case 'S':
		delete(h.statements, m.Name)
	case 'P':
		delete(h.portals, m.Name)
	default:
		return h.failExtended(protocolErr("target Close tidak valid"))
	}
	return wrapWriteErr(writeCloseComplete(h.w))
}
