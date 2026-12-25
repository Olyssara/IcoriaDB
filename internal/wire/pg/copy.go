package pg

import (
	"bytes"
	"encoding/binary"
	"io"
	"unicode/utf8"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/sql"
)

// Tipe pesan protokol COPY.
const (
	MsgCopyInResponse   MsgType = 'G'
	MsgCopyOutResponse  MsgType = 'H' // sama dengan MsgFlush arah frontend
	MsgCopyBothResponse MsgType = 'W'
	MsgCopyData         MsgType = 'd'
	MsgCopyDone         MsgType = 'c'
	MsgCopyFail         MsgType = 'f'
)

const (
	maxCopyFailLen    = 4096
	copyWireSignature = "PGCOPY\n\xff\r\n\x00"
)

// EncodeCopyData membentuk pesan CopyData lengkap.
func EncodeCopyData(data []byte) ([]byte, error) {
	if len(data) > maxWireMessageLength-4 {
		return nil, protocolErr("payload CopyData terlalu besar")
	}
	return encodeMessageBytes(MsgCopyData, data)
}

// EncodeCopyDone membentuk pesan CopyDone (payload kosong).
func EncodeCopyDone() []byte {
	out, _ := encodeMessageBytes(MsgCopyDone, nil)
	return out
}

// EncodeCopyFail membentuk pesan CopyFail lengkap.
func EncodeCopyFail(message string) ([]byte, error) {
	if len(message) > maxCopyFailLen || !utf8.ValidString(message) {
		return nil, protocolErr("pesan CopyFail tidak valid")
	}
	return encodeMessageBytes(MsgCopyFail, appendCString(nil, message))
}

// DecodeCopyData menyalin payload CopyData.
func DecodeCopyData(payload []byte) ([]byte, error) {
	return append([]byte(nil), payload...), nil
}

// DecodeCopyDone memvalidasi payload CopyDone harus kosong.
func DecodeCopyDone(payload []byte) error {
	if len(payload) != 0 {
		return protocolErr("CopyDone membawa payload")
	}
	return nil
}

// DecodeCopyFail men-decode payload CopyFail.
func DecodeCopyFail(payload []byte) (string, error) {
	msg, pos, err := readStringField(payload, 0, maxCopyFailLen, "pesan CopyFail")
	if err != nil {
		return "", err
	}
	if pos != len(payload) {
		return "", protocolErr("data berlebih pada CopyFail")
	}
	return msg, nil
}

func writeCopyResponse(w io.Writer, typ MsgType, format int16, colFormats []int16) error {
	if format != 0 && format != 1 {
		return protocolErr("format COPY tidak valid")
	}
	if len(colFormats) > maxFormatCodes {
		return protocolErr("terlalu banyak kolom COPY")
	}
	for _, f := range colFormats {
		if f != 0 && f != 1 {
			return protocolErr("format kolom COPY tidak valid")
		}
	}
	payload := make([]byte, 0, 1+2+2*len(colFormats))
	payload = append(payload, byte(format))
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], uint16(len(colFormats)))
	payload = append(payload, b[:]...)
	for _, f := range colFormats {
		binary.BigEndian.PutUint16(b[:], uint16(f))
		payload = append(payload, b[:]...)
	}
	return WriteMessage(w, typ, payload)
}

func writeCopyInResponse(w io.Writer, format int16, colFormats []int16) error {
	return writeCopyResponse(w, MsgCopyInResponse, format, colFormats)
}

func writeCopyOutResponse(w io.Writer, format int16, colFormats []int16) error {
	return writeCopyResponse(w, MsgCopyOutResponse, format, colFormats)
}

const maxCopyDataChunk = 1 << 20

func writeCopyData(w io.Writer, data []byte) error {
	for len(data) > maxCopyDataChunk {
		if err := WriteMessage(w, MsgCopyData, data[:maxCopyDataChunk]); err != nil {
			return err
		}
		data = data[maxCopyDataChunk:]
	}
	return WriteMessage(w, MsgCopyData, data)
}

func writeCopyDone(w io.Writer) error {
	return WriteMessage(w, MsgCopyDone, nil)
}

func encodeCopyOutChunks(opts sql.CopyOptions, res *sql.CopyOutResult) ([][]byte, error) {
	if res == nil {
		return nil, errs.New("IC2004", "hasil COPY TO nil", nil)
	}
	for _, row := range res.Rows {
		if len(row) != len(res.Columns) {
			return nil, errs.New("IC2004", "jumlah kolom baris COPY TO tidak cocok", nil)
		}
	}
	switch opts.Format {
	case "text":
		return encodeCopyTextChunks(opts, res)
	case "csv":
		return encodeCopyCSVChunks(opts, res)
	case "binary":
		return encodeCopyBinaryChunks(res)
	default:
		return nil, errs.New("IC3012", "format COPY tidak didukung: "+opts.Format, nil)
	}
}

func addCopyChunk(chunks *[][]byte, total *int, chunk []byte) error {
	if *total > sql.MaxCopyDataSize-len(chunk) {
		return errs.New("IC6002", "data COPY TO melebihi batas 64 MiB", nil)
	}
	*total += len(chunk)
	*chunks = append(*chunks, chunk)
	return nil
}

func encodeCopyTextChunks(opts sql.CopyOptions, res *sql.CopyOutResult) ([][]byte, error) {
	delim := opts.Delimiter[0]
	var chunks [][]byte
	total := 0
	for _, row := range res.Rows {
		var buf []byte
		for j, col := range res.Columns {
			if j > 0 {
				buf = append(buf, delim)
			}
			v := row[j]
			if v.IsNull() {
				buf = append(buf, opts.Null...)
				continue
			}
			text, err := encodeValue(v, col.Type, 0)
			if err != nil {
				return nil, err
			}
			if string(text) == opts.Null {
				buf = append(buf, '\\')
			}
			buf = appendCopyTextField(buf, text, delim)
		}
		buf = append(buf, '\n')
		if err := addCopyChunk(&chunks, &total, buf); err != nil {
			return nil, err
		}
	}
	return chunks, nil
}

func appendCopyTextField(dst, src []byte, delim byte) []byte {
	for _, c := range src {
		switch c {
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		case '\v':
			dst = append(dst, '\\', 'v')
		case 0:
			dst = append(dst, '\\', '0', '0', '0')
		default:
			if c == delim {
				dst = append(dst, '\\', c)
			} else {
				dst = append(dst, c)
			}
		}
	}
	return dst
}

func encodeCopyCSVChunks(opts sql.CopyOptions, res *sql.CopyOutResult) ([][]byte, error) {
	delim := opts.Delimiter[0]
	var chunks [][]byte
	total := 0
	if opts.Header {
		var buf []byte
		for j, col := range res.Columns {
			if j > 0 {
				buf = append(buf, delim)
			}
			buf = appendCopyCSVField(buf, []byte(col.Name), opts)
		}
		buf = append(buf, '\n')
		if err := addCopyChunk(&chunks, &total, buf); err != nil {
			return nil, err
		}
	}
	for _, row := range res.Rows {
		var buf []byte
		for j, col := range res.Columns {
			if j > 0 {
				buf = append(buf, delim)
			}
			v := row[j]
			if v.IsNull() {
				buf = append(buf, opts.Null...)
				continue
			}
			text, err := encodeValue(v, col.Type, 0)
			if err != nil {
				return nil, err
			}
			buf = appendCopyCSVField(buf, text, opts)
		}
		buf = append(buf, '\n')
		if err := addCopyChunk(&chunks, &total, buf); err != nil {
			return nil, err
		}
	}
	return chunks, nil
}

func appendCopyCSVField(dst, field []byte, opts sql.CopyOptions) []byte {
	delim := opts.Delimiter[0]
	quote := opts.Quote[0]
	esc := opts.Escape[0]
	needQuote := len(field) == 0 && opts.Null == "" ||
		bytes.IndexByte(field, delim) >= 0 ||
		bytes.IndexByte(field, quote) >= 0 ||
		bytes.IndexByte(field, '\n') >= 0 ||
		bytes.IndexByte(field, '\r') >= 0 ||
		string(field) == opts.Null
	if !needQuote {
		return append(dst, field...)
	}
	dst = append(dst, quote)
	for _, c := range field {
		if c == quote || (esc != quote && c == esc) {
			dst = append(dst, esc, c)
			continue
		}
		dst = append(dst, c)
	}
	dst = append(dst, quote)
	return dst
}

func encodeCopyBinaryChunks(res *sql.CopyOutResult) ([][]byte, error) {
	var chunks [][]byte
	total := 0
	header := make([]byte, 19)
	copy(header, copyWireSignature)
	if err := addCopyChunk(&chunks, &total, header); err != nil {
		return nil, err
	}
	for _, col := range res.Columns {
		if col.Type.Kind == sql.DataTypeUnknown {
			return nil, errs.New("IC3012", "tipe kolom COPY binary tidak dapat ditentukan", nil)
		}
	}
	for _, row := range res.Rows {
		var buf []byte
		var b [4]byte
		binary.BigEndian.PutUint16(b[:2], uint16(len(res.Columns)))
		buf = append(buf, b[:2]...)
		for j, col := range res.Columns {
			v := row[j]
			if v.IsNull() {
				binary.BigEndian.PutUint32(b[:], 0xffffffff)
				buf = append(buf, b[:]...)
				continue
			}
			raw, err := encodeValue(v, col.Type, 1)
			if err != nil {
				return nil, err
			}
			binary.BigEndian.PutUint32(b[:], uint32(len(raw)))
			buf = append(buf, b[:]...)
			buf = append(buf, raw...)
		}
		if err := addCopyChunk(&chunks, &total, buf); err != nil {
			return nil, err
		}
	}
	trailer := []byte{0xff, 0xff}
	if err := addCopyChunk(&chunks, &total, trailer); err != nil {
		return nil, err
	}
	return chunks, nil
}
