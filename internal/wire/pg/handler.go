package pg

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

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
	if ctx == nil {
		return errs.New("IC2004", "context Serve nil", nil)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("pg: serve dibatalkan: %w", err)
	}
	h := &queryHandler{
		conn:       c,
		session:    session,
		w:          bufio.NewWriterSize(c.conn, 64*1024),
		statements: make(map[string]*pgStatement),
		portals:    make(map[string]*pgPortal),
	}
	return h.serve(ctx)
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
		if h.extendedError && msg.Type != MsgSync && msg.Type != MsgTerminate {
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
	return wrapWriteErr(WriteReadyForQuery(h.w, 'I'))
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

func (h *queryHandler) writeQueryError(err error) error {
	return wrapWriteErr(writeErrorResponse(h.w, err, "ERROR"))
}

func (h *queryHandler) failExtended(err error) error {
	if werr := h.writeQueryError(normalizeQueryError(err)); werr != nil {
		return werr
	}
	// ErrorResponse disimpan di buffer keluaran dan baru di-flush pada Sync
	// atau Flush. Pesan berikutnya diabaikan sampai Sync sesuai protokol
	// Extended Query, sehingga pipelining tidak memblokir klien yang masih
	// menulis sisa batch.
	h.extendedError = true
	return nil
}

func (h *queryHandler) finishSimpleError(err error) error {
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

func (h *queryHandler) handleSimple(ctx context.Context, payload []byte) error {
	query, err := DecodeQuery(payload)
	if err != nil {
		return h.finishSimpleError(err)
	}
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
	for _, stmt := range stmts {
		if copyStmt, ok := stmt.(*sql.CopyStmt); ok {
			stop, err := h.handleCopySimple(ctx, copyStmt)
			if err != nil {
				return err
			}
			if stop {
				return nil
			}
			continue
		}
		var previous string
		if cfg, ok := stmt.(*sql.ConfigStmt); ok {
			previous, _ = h.session.SessionSetting(cfg.Name)
		}
		res, err := h.session.Execute(ctx, stmt)
		if err != nil {
			return h.finishSimpleError(err)
		}
		if err := h.writeSimpleResult(stmt, res); err != nil {
			return h.finishSimpleError(err)
		}
		if value, changed := h.settingChanged(stmt, previous); changed {
			if werr := wrapWriteErr(WriteParameterStatus(h.w, stmt.(*sql.ConfigStmt).Name, value)); werr != nil {
				return werr
			}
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
	stmts, err := sql.Parse(m.Query, sql.Postgres)
	if err != nil {
		return nil, sql.NormalizeErrorWithSource(err, m.Query)
	}
	if len(stmts) == 0 {
		return &pgStatement{source: m.Query, empty: true}, nil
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
		return &pgStatement{source: m.Query, ast: ast, columns: columns}, nil
	case *sql.SelectStmt, *sql.InsertStmt, *sql.UpdateStmt, *sql.DeleteStmt:
	default:
		if len(m.ParamOIDs) != 0 {
			return nil, errs.New("IC3001", "pernyataan ini tidak menerima parameter", nil)
		}
		return &pgStatement{source: m.Query, ast: ast}, nil
	}
	ps, err := h.session.Prepare(m.Query, sql.Postgres)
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
	stmt := portal.stmt
	if stmt.empty {
		portal.complete = true
		return wrapWriteErr(writeEmptyQueryResponse(h.w))
	}
	var previousSetting string
	if cfg, ok := stmt.ast.(*sql.ConfigStmt); ok {
		previousSetting, _ = h.session.SessionSetting(cfg.Name)
	}
	if portal.complete {
		return wrapWriteErr(writeCommandComplete(h.w, portal.tag))
	}
	if !portal.executed {
		res, err := h.executeStatement(ctx, stmt, portal.params)
		if err != nil {
			return h.failExtended(err)
		}
		if res == nil {
			res = &sql.Result{}
		}
		portal.result = res
		portal.executed = true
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
	if value, changed := h.settingChanged(stmt.ast, previousSetting); changed {
		if err := wrapWriteErr(WriteParameterStatus(h.w, stmt.ast.(*sql.ConfigStmt).Name, value)); err != nil {
			return err
		}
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

func (h *queryHandler) executeStatement(ctx context.Context, stmt *pgStatement, params []sql.Value) (*sql.Result, error) {
	if stmt.prepared != nil {
		return stmt.prepared.Execute(ctx, params...)
	}
	if len(params) != 0 {
		return nil, errs.New("IC3010", "pernyataan tidak menerima parameter", nil)
	}
	return h.session.ExecuteSQL(ctx, stmt.source, sql.Postgres)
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
