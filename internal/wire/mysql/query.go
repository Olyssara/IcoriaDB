package mysql

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"unicode/utf8"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/sql"
)

// Serve menerima koneksi yang sudah diautentikasi. Nomor paket kembali
// ke nol pada setiap perintah, termasuk setelah kesalahan SQL.
func Serve(ctx context.Context, c io.ReadWriter, s *sql.Session) error {
	var stmts statements
	for ctx.Err() == nil {
		p, err := readPacket(c, 0)
		if err != nil {
			return err
		}
		switch p[0] {
		case 1: // COM_QUIT
			return nil
		case 14: // COM_PING
			err = send(c, 1, []byte{0, 0, 0, 2, 0, 0, 0})
		case 3: // COM_QUERY
			res, e := query(ctx, s, string(p[1:]))
			if e != nil {
				err = send(c, 1, errorPacket(e))
			} else {
				err = writeResult(c, res)
			}
		case 22, 23, 24, 25, 26:
			err = stmts.command(ctx, c, s, p)
		default:
			err = send(c, 1, []byte("\xff\x17\x04#08S01Unknown command"))
		}
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func query(ctx context.Context, s *sql.Session, src string) (*sql.Result, error) {
	stmt, err := parseQuery(src)
	if err != nil {
		return nil, err
	}
	return s.ExecuteDialect(ctx, stmt, sql.MySQL)
}

func parseQuery(src string) (sql.Statement, error) {
	if !utf8.ValidString(src) {
		return nil, errs.New("IC3001", "UTF-8 tidak valid", nil)
	}
	stmts, err := sql.Parse(src, sql.MySQL)
	if err != nil {
		return nil, sql.NormalizeErrorWithSource(err, src)
	}
	if len(stmts) != 1 {
		return nil, errs.New("IC3001", "butuh satu pernyataan", nil)
	}
	// Jangan membuka transaksi atau mengubah data dengan RETURNING sebelum
	// protokol mendukung siklus hidup dan hasil perintah tersebut.
	allowed := false
	switch st := stmts[0].(type) {
	case *sql.SelectStmt:
		allowed = st.Lock == nil
	case *sql.InsertStmt:
		allowed = len(st.Returning) == 0
	case *sql.UpdateStmt:
		allowed = len(st.Returning) == 0
	case *sql.DeleteStmt:
		allowed = len(st.Returning) == 0
	case *sql.CreateTableStmt, *sql.DropTableStmt, *sql.CreateIndexStmt, *sql.DropIndexStmt:
		allowed = true
	}
	if !allowed {
		return nil, errs.New("IC3012", "perintah MySQL", nil)
	}
	return stmts[0], nil
}

func errorPacket(err error) []byte {
	var e *errs.Error
	if !errors.As(err, &e) {
		return []byte("\xff\x51\x04#HY000Internal error")
	}
	state := "HY000"
	switch e.MySQLNo {
	case 1064, 1235:
		state = "42000"
	case 1146:
		state = "42S02"
	case 1050:
		state = "42S01"
	case 1054:
		state = "42S22"
	case 1062, 1048, 1452:
		state = "23000"
	case 1213:
		state = "40001"
	}
	p := binary.LittleEndian.AppendUint16([]byte{255}, e.MySQLNo)
	return append(p, "#"+state+e.Message...)
}

func length(p []byte, n uint64) []byte {
	switch {
	case n < 251:
		return append(p, byte(n))
	case n < 1<<16:
		return binary.LittleEndian.AppendUint16(append(p, 252), uint16(n))
	case n < 1<<24:
		return append(p, 253, byte(n), byte(n>>8), byte(n>>16))
	default:
		return binary.LittleEndian.AppendUint64(append(p, 254), n)
	}
}

func rowPacket(p []byte, row []sql.Value) ([]byte, error) {
	return encodeRow(p, row, false)
}

func encodeRow(p []byte, row []sql.Value, binaryRow bool) ([]byte, error) {
	if binaryRow {
		p = append(p, make([]byte, 1+(len(row)+9)/8)...)
	}
	for i, v := range row {
		if v.IsNull() {
			if binaryRow {
				p[1+(i+2)/8] |= 1 << ((i + 2) % 8)
			} else {
				p = append(p, 251)
			}
			continue
		}
		var data []byte
		switch v.Kind {
		case sql.ValueBytes:
			data = v.Raw
		case sql.ValueBool:
			data = []byte("0")
			if v.Bool {
				data[0] = '1'
			}
		default:
			text, err := sql.CastValue(v, sql.ColumnType{Kind: sql.DataText})
			if err != nil {
				return nil, err
			}
			if len(text.Text) > maxPacket {
				return nil, io.ErrShortBuffer
			}
			data = []byte(text.Text)
		}
		p = length(p, uint64(len(data)))
		if len(data) > maxPacket-len(p) {
			return nil, io.ErrShortBuffer
		}
		p = append(p, data...)
	}
	if len(p) > maxPacket {
		return nil, io.ErrShortBuffer
	}
	return p, nil
}

func writeResult(w io.Writer, r *sql.Result) error {
	return writeRows(w, r, false)
}

func column(name string) []byte {
	// ColumnDefinition41: katalog, skema, tabel, tabel asli, nama, nama asli.
	p := length([]byte{3, 'd', 'e', 'f', 0, 0, 0}, uint64(len(name)))
	p = append(p, name...)
	return append(p, 0, 12, 45, 0, 0, 0, 1, 0, 253, 0, 0, 0, 0, 0)
}

func writeRows(w io.Writer, r *sql.Result, binaryRow bool) error {
	if len(r.Columns) == 0 {
		p := length([]byte{0}, uint64(r.RowsAffected))
		return send(w, 1, append(p, 0, 2, 0, 0, 0))
	}
	if err := send(w, 1, length(nil, uint64(len(r.Columns)))); err != nil {
		return err
	}
	seq := byte(2)
	for _, name := range r.Columns {
		p := column(name)
		if len(p) > maxPacket {
			return send(w, seq, []byte("\xff\x81\x04#08S01Packet too large"))
		}
		if err := send(w, seq, p); err != nil {
			return err
		}
		seq++
	}
	eof := []byte{254, 0, 0, 2, 0}
	if err := send(w, seq, eof); err != nil {
		return err
	}
	seq++
	buf := make([]byte, 4, 256)
	for _, row := range r.Rows {
		p, err := encodeRow(buf[4:4], row, binaryRow)
		if errors.Is(err, io.ErrShortBuffer) {
			return send(w, seq, []byte("\xff\x81\x04#08S01Packet too large"))
		}
		if err != nil {
			return send(w, seq, errorPacket(err))
		}
		buf = append(buf[:4], p...)
		if err := writeFrame(w, seq, buf); err != nil {
			return err
		}
		seq++
	}
	return send(w, seq, eof)
}
