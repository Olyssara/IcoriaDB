package pg

import (
	"bytes"
	"encoding/binary"
	"io"
	"unicode/utf8"
)

// Tipe pesan query frontend dan backend.
const (
	MsgQuery                MsgType = 'Q'
	MsgParse                MsgType = 'P'
	MsgBind                 MsgType = 'B'
	MsgDescribe             MsgType = 'D'
	MsgExecute              MsgType = 'E'
	MsgSync                 MsgType = 'S'
	MsgFlush                MsgType = 'H'
	MsgClose                MsgType = 'C'
	MsgTerminate            MsgType = 'X'
	MsgRowDescription       MsgType = 'T'
	MsgDataRow              MsgType = 'D'
	MsgCommandComplete      MsgType = 'C'
	MsgEmptyQuery           MsgType = 'I'
	MsgNoData               MsgType = 'n'
	MsgPortalSuspended      MsgType = 's'
	MsgParseComplete        MsgType = '1'
	MsgBindComplete         MsgType = '2'
	MsgCloseComplete        MsgType = '3'
	MsgReadyForQuery        MsgType = 'Z'
	MsgParameterStatus      MsgType = 'S'
	MsgBackendKeyData       MsgType = 'K'
	MsgParameterDescription MsgType = 't'
	MsgNotice               MsgType = 'N'
)

// Batas decoder pesan query.
const (
	MaxQueryLength       = 1 << 20
	MaxStatementNameLen  = 128
	MaxPortalNameLen     = 128
	MaxBindParamValueLen = 1 << 24
	maxFormatCodes       = 32767
)

// ParseMessage payload Parse ('P').
type ParseMessage struct {
	Statement string
	Query     string
	ParamOIDs []uint32
}

// BindParam satu nilai parameter pada Bind ('B'); Null membedakan NULL dari
// byte kosong.
type BindParam struct {
	Null  bool
	Value []byte
}

// BindMessage payload Bind ('B').
type BindMessage struct {
	Portal        string
	Statement     string
	ParamFormats  []int16
	Params        []BindParam
	ResultFormats []int16
}

// DescribeMessage payload Describe ('D'). Target 'S' (statement) atau 'P'
// (portal).
type DescribeMessage struct {
	Target byte
	Name   string
}

// ExecuteMessage payload Execute ('E'). MaxRows 0 berarti tanpa batas.
type ExecuteMessage struct {
	Portal  string
	MaxRows uint32
}

// CloseMessage payload Close ('C'). Target 'S' atau 'P'.
type CloseMessage struct {
	Target byte
	Name   string
}

func readStringField(b []byte, pos int, maxLen int, what string) (string, int, error) {
	if pos < 0 || pos >= len(b) {
		return "", pos, protocolErr("field " + what + " tidak ada")
	}
	j := bytes.IndexByte(b[pos:], 0)
	if j < 0 {
		return "", pos, protocolErr("field " + what + " tidak diakhiri NUL")
	}
	raw := b[pos : pos+j]
	if maxLen > 0 && len(raw) > maxLen {
		return "", pos, protocolErr("field " + what + " terlalu panjang")
	}
	if !utf8.Valid(raw) {
		return "", pos, protocolErr("field " + what + " bukan UTF-8 valid")
	}
	return string(raw), pos + j + 1, nil
}

func readInt16Field(b []byte, pos int, what string) (int, int, error) {
	if pos+2 > len(b) {
		return 0, pos, protocolErr("field " + what + " terpotong")
	}
	v := int(int16(binary.BigEndian.Uint16(b[pos : pos+2])))
	if v < 0 {
		return 0, pos, protocolErr("field " + what + " negatif")
	}
	return v, pos + 2, nil
}

func readInt32(b []byte, pos int, what string) (int32, int, error) {
	if pos+4 > len(b) {
		return 0, pos, protocolErr("field " + what + " terpotong")
	}
	return int32(binary.BigEndian.Uint32(b[pos : pos+4])), pos + 4, nil
}

// DecodeQuery men-decode payload Simple Query ('Q').
func DecodeQuery(payload []byte) (string, error) {
	query, pos, err := readStringField(payload, 0, MaxQueryLength, "query")
	if err != nil {
		return "", err
	}
	if pos != len(payload) {
		return "", protocolErr("data berlebih setelah query")
	}
	return query, nil
}

// DecodeParse men-decode payload Parse ('P').
func DecodeParse(payload []byte) (ParseMessage, error) {
	var m ParseMessage
	stmt, pos, err := readStringField(payload, 0, MaxStatementNameLen, "nama statement")
	if err != nil {
		return m, err
	}
	query, pos, err := readStringField(payload, pos, MaxQueryLength, "query")
	if err != nil {
		return m, err
	}
	count, pos, err := readInt16Field(payload, pos, "jumlah tipe parameter")
	if err != nil {
		return m, err
	}
	if count > maxFormatCodes || count*4 > len(payload)-pos {
		return m, protocolErr("jumlah tipe parameter Parse tidak valid")
	}
	oids := make([]uint32, count)
	for i := 0; i < count; i++ {
		var l int32
		l, pos, err = readInt32(payload, pos, "tipe parameter")
		if err != nil {
			return m, err
		}
		oids[i] = uint32(l)
	}
	if pos != len(payload) {
		return m, protocolErr("data berlebih pada Parse")
	}
	m.Statement = stmt
	m.Query = query
	m.ParamOIDs = oids
	return m, nil
}

// DecodeBind men-decode payload Bind ('B').
func DecodeBind(payload []byte) (BindMessage, error) {
	var m BindMessage
	portal, pos, err := readStringField(payload, 0, MaxPortalNameLen, "nama portal")
	if err != nil {
		return m, err
	}
	stmt, pos, err := readStringField(payload, pos, MaxStatementNameLen, "nama statement")
	if err != nil {
		return m, err
	}
	nfmt, pos, err := readInt16Field(payload, pos, "jumlah format parameter")
	if err != nil {
		return m, err
	}
	if nfmt > maxFormatCodes || nfmt*2 > len(payload)-pos {
		return m, protocolErr("jumlah format parameter tidak valid")
	}
	paramFormats := make([]int16, nfmt)
	for i := 0; i < nfmt; i++ {
		if pos+2 > len(payload) {
			return m, protocolErr("format parameter terpotong")
		}
		code := int16(binary.BigEndian.Uint16(payload[pos : pos+2]))
		pos += 2
		if code != 0 && code != 1 {
			return m, protocolErr("kode format parameter tidak valid")
		}
		paramFormats[i] = code
	}
	nparams, pos, err := readInt16Field(payload, pos, "jumlah parameter Bind")
	if err != nil {
		return m, err
	}
	if nparams > maxFormatCodes {
		return m, protocolErr("jumlah parameter Bind tidak valid")
	}
	params := make([]BindParam, nparams)
	for i := 0; i < nparams; i++ {
		if pos+4 > len(payload) {
			return m, protocolErr("panjang parameter Bind terpotong")
		}
		length := int32(binary.BigEndian.Uint32(payload[pos : pos+4]))
		pos += 4
		if length == -1 {
			params[i] = BindParam{Null: true}
			continue
		}
		if length < 0 || int64(length) > MaxBindParamValueLen || int(length) > len(payload)-pos {
			return m, protocolErr("panjang parameter Bind tidak valid")
		}
		val := make([]byte, int(length))
		copy(val, payload[pos:pos+int(length)])
		pos += int(length)
		params[i] = BindParam{Value: val}
	}
	nresult, pos, err := readInt16Field(payload, pos, "jumlah format hasil")
	if err != nil {
		return m, err
	}
	if nresult > maxFormatCodes || nresult*2 > len(payload)-pos {
		return m, protocolErr("jumlah format hasil tidak valid")
	}
	resultFormats := make([]int16, nresult)
	for i := 0; i < nresult; i++ {
		if pos+2 > len(payload) {
			return m, protocolErr("format hasil terpotong")
		}
		code := int16(binary.BigEndian.Uint16(payload[pos : pos+2]))
		pos += 2
		if code != 0 && code != 1 {
			return m, protocolErr("kode format hasil tidak valid")
		}
		resultFormats[i] = code
	}
	if pos != len(payload) {
		return m, protocolErr("data berlebih pada Bind")
	}
	m.Portal = portal
	m.Statement = stmt
	m.ParamFormats = paramFormats
	m.Params = params
	m.ResultFormats = resultFormats
	return m, nil
}

// DecodeDescribe men-decode payload Describe ('D').
func DecodeDescribe(payload []byte) (DescribeMessage, error) {
	var m DescribeMessage
	if len(payload) < 1 {
		return m, protocolErr("Describe kosong")
	}
	m.Target = payload[0]
	if m.Target != 'S' && m.Target != 'P' {
		return m, protocolErr("target Describe tidak valid")
	}
	name, pos, err := readStringField(payload, 1, MaxStatementNameLen, "nama Describe")
	if err != nil {
		return m, err
	}
	if pos != len(payload) {
		return m, protocolErr("data berlebih pada Describe")
	}
	m.Name = name
	return m, nil
}

// DecodeExecute men-decode payload Execute ('E').
func DecodeExecute(payload []byte) (ExecuteMessage, error) {
	var m ExecuteMessage
	portal, pos, err := readStringField(payload, 0, MaxPortalNameLen, "nama portal")
	if err != nil {
		return m, err
	}
	maxRows, pos, err := readInt32(payload, pos, "maxRows Execute")
	if err != nil {
		return m, err
	}
	if maxRows < 0 {
		return m, protocolErr("maxRows Execute negatif")
	}
	if pos != len(payload) {
		return m, protocolErr("data berlebih pada Execute")
	}
	m.Portal = portal
	m.MaxRows = uint32(maxRows)
	return m, nil
}

// DecodeClose men-decode payload Close ('C').
func DecodeClose(payload []byte) (CloseMessage, error) {
	var m CloseMessage
	if len(payload) < 1 {
		return m, protocolErr("Close kosong")
	}
	m.Target = payload[0]
	if m.Target != 'S' && m.Target != 'P' {
		return m, protocolErr("target Close tidak valid")
	}
	name, pos, err := readStringField(payload, 1, MaxStatementNameLen, "nama Close")
	if err != nil {
		return m, err
	}
	if pos != len(payload) {
		return m, protocolErr("data berlebih pada Close")
	}
	m.Name = name
	return m, nil
}

func encodeMessageBytes(typ MsgType, payload []byte) ([]byte, error) {
	if len(payload) > maxWireMessageLength-4 {
		return nil, protocolErr("payload pesan terlalu besar")
	}
	out := make([]byte, 5+len(payload))
	out[0] = byte(typ)
	binary.BigEndian.PutUint32(out[1:5], uint32(4+len(payload)))
	copy(out[5:], payload)
	return out, nil
}

func appendCString(buf []byte, s string) []byte {
	buf = append(buf, s...)
	return append(buf, 0)
}

// EncodeSimpleQuery membentuk pesan Simple Query lengkap.
func EncodeSimpleQuery(query string) ([]byte, error) {
	if len(query) > MaxQueryLength || !utf8.ValidString(query) {
		return nil, protocolErr("query tidak valid")
	}
	return encodeMessageBytes(MsgQuery, appendCString(nil, query))
}

// EncodeParse membentuk pesan Parse lengkap.
func EncodeParse(statement, query string, paramOIDs []uint32) ([]byte, error) {
	if len(statement) > MaxStatementNameLen || len(query) > MaxQueryLength ||
		!utf8.ValidString(statement) || !utf8.ValidString(query) {
		return nil, protocolErr("Parse tidak valid")
	}
	if len(paramOIDs) > maxFormatCodes {
		return nil, protocolErr("terlalu banyak tipe parameter Parse")
	}
	payload := make([]byte, 0, len(statement)+len(query)+2+4*len(paramOIDs)+2)
	payload = appendCString(payload, statement)
	payload = appendCString(payload, query)
	var b [4]byte
	binary.BigEndian.PutUint16(b[:2], uint16(len(paramOIDs)))
	payload = append(payload, b[:2]...)
	for _, oid := range paramOIDs {
		binary.BigEndian.PutUint32(b[:], oid)
		payload = append(payload, b[:]...)
	}
	return encodeMessageBytes(MsgParse, payload)
}

// EncodeBind membentuk pesan Bind lengkap.
func EncodeBind(portal, statement string, paramFormats []int16, params []BindParam, resultFormats []int16) ([]byte, error) {
	if len(portal) > MaxPortalNameLen || len(statement) > MaxStatementNameLen ||
		!utf8.ValidString(portal) || !utf8.ValidString(statement) {
		return nil, protocolErr("Bind tidak valid")
	}
	if len(paramFormats) > maxFormatCodes || len(params) > maxFormatCodes || len(resultFormats) > maxFormatCodes {
		return nil, protocolErr("Bind terlalu besar")
	}
	for _, c := range paramFormats {
		if c != 0 && c != 1 {
			return nil, protocolErr("format parameter tidak valid")
		}
	}
	for _, c := range resultFormats {
		if c != 0 && c != 1 {
			return nil, protocolErr("format hasil tidak valid")
		}
	}
	payload := make([]byte, 0, len(portal)+len(statement)+2*len(paramFormats)+2+2*len(resultFormats)+16)
	payload = appendCString(payload, portal)
	payload = appendCString(payload, statement)
	var b [4]byte
	binary.BigEndian.PutUint16(b[:2], uint16(len(paramFormats)))
	payload = append(payload, b[:2]...)
	for _, c := range paramFormats {
		binary.BigEndian.PutUint16(b[:2], uint16(c))
		payload = append(payload, b[:2]...)
	}
	binary.BigEndian.PutUint16(b[:2], uint16(len(params)))
	payload = append(payload, b[:2]...)
	for _, p := range params {
		if p.Null {
			binary.BigEndian.PutUint32(b[:], 0xffffffff)
			payload = append(payload, b[:]...)
			continue
		}
		if len(p.Value) > MaxBindParamValueLen {
			return nil, protocolErr("nilai parameter Bind terlalu besar")
		}
		binary.BigEndian.PutUint32(b[:], uint32(len(p.Value)))
		payload = append(payload, b[:]...)
		payload = append(payload, p.Value...)
	}
	binary.BigEndian.PutUint16(b[:2], uint16(len(resultFormats)))
	payload = append(payload, b[:2]...)
	for _, c := range resultFormats {
		binary.BigEndian.PutUint16(b[:2], uint16(c))
		payload = append(payload, b[:2]...)
	}
	return encodeMessageBytes(MsgBind, payload)
}

// EncodeDescribe membentuk pesan Describe lengkap.
func EncodeDescribe(target byte, name string) ([]byte, error) {
	if target != 'S' && target != 'P' {
		return nil, protocolErr("target Describe tidak valid")
	}
	if len(name) > MaxStatementNameLen || !utf8.ValidString(name) {
		return nil, protocolErr("nama Describe tidak valid")
	}
	payload := make([]byte, 0, 1+len(name)+1)
	payload = append(payload, target)
	payload = appendCString(payload, name)
	return encodeMessageBytes(MsgDescribe, payload)
}

// EncodeExecute membentuk pesan Execute lengkap.
func EncodeExecute(portal string, maxRows uint32) ([]byte, error) {
	if len(portal) > MaxPortalNameLen || !utf8.ValidString(portal) {
		return nil, protocolErr("nama portal tidak valid")
	}
	if maxRows > uint32(1<<31-1) {
		return nil, protocolErr("maxRows tidak valid")
	}
	payload := make([]byte, 0, len(portal)+1+4)
	payload = appendCString(payload, portal)
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], maxRows)
	payload = append(payload, b[:]...)
	return encodeMessageBytes(MsgExecute, payload)
}

// EncodeClose membentuk pesan Close lengkap.
func EncodeClose(target byte, name string) ([]byte, error) {
	if target != 'S' && target != 'P' {
		return nil, protocolErr("target Close tidak valid")
	}
	if len(name) > MaxStatementNameLen || !utf8.ValidString(name) {
		return nil, protocolErr("nama Close tidak valid")
	}
	payload := make([]byte, 0, 1+len(name)+1)
	payload = append(payload, target)
	payload = appendCString(payload, name)
	return encodeMessageBytes(MsgClose, payload)
}

// EncodeSync membentuk pesan Sync (payload kosong).
func EncodeSync() []byte {
	out, _ := encodeMessageBytes(MsgSync, nil)
	return out
}

// EncodeFlush membentuk pesan Flush (payload kosong).
func EncodeFlush() []byte {
	out, _ := encodeMessageBytes(MsgFlush, nil)
	return out
}

// EncodeTerminate membentuk pesan Terminate (payload kosong).
func EncodeTerminate() []byte {
	out, _ := encodeMessageBytes(MsgTerminate, nil)
	return out
}

// RowDescriptionField metadata satu kolom RowDescription.
type RowDescriptionField struct {
	Name         string
	TableOID     uint32
	AttrNum      int16
	TypeOID      uint32
	TypeSize     int16
	TypeModifier int32
	Format       int16
}

func writeRowDescription(w io.Writer, fields []RowDescriptionField) error {
	if len(fields) > maxFormatCodes {
		return protocolErr("terlalu banyak kolom RowDescription")
	}
	payload := make([]byte, 0, 2+len(fields)*18)
	var b [4]byte
	binary.BigEndian.PutUint16(b[:2], uint16(len(fields)))
	payload = append(payload, b[:2]...)
	for _, f := range fields {
		name := bytes.ReplaceAll([]byte(f.Name), []byte{0}, nil)
		payload = append(payload, name...)
		payload = append(payload, 0)
		binary.BigEndian.PutUint32(b[:], f.TableOID)
		payload = append(payload, b[:]...)
		binary.BigEndian.PutUint16(b[:2], uint16(f.AttrNum))
		payload = append(payload, b[:2]...)
		binary.BigEndian.PutUint32(b[:], f.TypeOID)
		payload = append(payload, b[:]...)
		binary.BigEndian.PutUint16(b[:2], uint16(f.TypeSize))
		payload = append(payload, b[:2]...)
		binary.BigEndian.PutUint32(b[:], uint32(f.TypeModifier))
		payload = append(payload, b[:]...)
		binary.BigEndian.PutUint16(b[:2], uint16(f.Format))
		payload = append(payload, b[:2]...)
	}
	return WriteMessage(w, MsgRowDescription, payload)
}

// DataRowField satu kolom DataRow.
type DataRowField struct {
	Null bool
	Data []byte
}

func writeDataRow(w io.Writer, fields []DataRowField) error {
	if len(fields) > maxFormatCodes {
		return protocolErr("terlalu banyak kolom DataRow")
	}
	payload := make([]byte, 0, 2+len(fields)*4)
	var b [4]byte
	binary.BigEndian.PutUint16(b[:2], uint16(len(fields)))
	payload = append(payload, b[:2]...)
	for _, f := range fields {
		if f.Null {
			binary.BigEndian.PutUint32(b[:], 0xffffffff)
		} else {
			if len(f.Data) > MaxBindParamValueLen {
				return protocolErr("nilai DataRow terlalu besar")
			}
			binary.BigEndian.PutUint32(b[:], uint32(len(f.Data)))
		}
		payload = append(payload, b[:]...)
		if !f.Null {
			payload = append(payload, f.Data...)
		}
	}
	return WriteMessage(w, MsgDataRow, payload)
}

func writeCommandComplete(w io.Writer, tag string) error {
	if len(tag) > MaxQueryLength {
		return protocolErr("command tag terlalu panjang")
	}
	return WriteMessage(w, MsgCommandComplete, appendCString(nil, tag))
}

func writeEmptyQueryResponse(w io.Writer) error {
	return WriteMessage(w, MsgEmptyQuery, nil)
}

func writeNoData(w io.Writer) error {
	return WriteMessage(w, MsgNoData, nil)
}

func writePortalSuspended(w io.Writer) error {
	return WriteMessage(w, MsgPortalSuspended, nil)
}

func writeParseComplete(w io.Writer) error {
	return WriteMessage(w, MsgParseComplete, nil)
}

func writeBindComplete(w io.Writer) error {
	return WriteMessage(w, MsgBindComplete, nil)
}

func writeCloseComplete(w io.Writer) error {
	return WriteMessage(w, MsgCloseComplete, nil)
}

func writeParameterDescription(w io.Writer, oids []uint32) error {
	if len(oids) > maxFormatCodes {
		return protocolErr("terlalu banyak parameter")
	}
	payload := make([]byte, 2+4*len(oids))
	binary.BigEndian.PutUint16(payload[:2], uint16(len(oids)))
	for i, oid := range oids {
		binary.BigEndian.PutUint32(payload[2+4*i:], oid)
	}
	return WriteMessage(w, MsgParameterDescription, payload)
}

// WriteReadyForQuery menulis ReadyForQuery dengan status transaksi 'I', 'T',
// atau 'E'.
func WriteReadyForQuery(w io.Writer, status byte) error {
	if status != 'I' && status != 'T' && status != 'E' {
		status = 'I'
	}
	return WriteMessage(w, MsgReadyForQuery, []byte{status})
}

// WriteParameterStatus menulis ParameterStatus untuk pasangan nama/nilai.
func WriteParameterStatus(w io.Writer, name, value string) error {
	if !utf8.ValidString(name) || !utf8.ValidString(value) || len(name) == 0 || len(name) > MaxStatementNameLen {
		return protocolErr("parameter status tidak valid")
	}
	payload := appendCString(nil, name)
	payload = appendCString(payload, value)
	return WriteMessage(w, MsgParameterStatus, payload)
}

// WriteBackendKeyData menulis BackendKeyData.
func WriteBackendKeyData(w io.Writer, pid, secret uint32) error {
	var payload [8]byte
	binary.BigEndian.PutUint32(payload[:4], pid)
	binary.BigEndian.PutUint32(payload[4:], secret)
	return WriteMessage(w, MsgBackendKeyData, payload[:])
}
