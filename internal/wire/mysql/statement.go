package mysql

import (
	"context"
	"encoding/binary"
	"io"

	"github.com/Olyssara/IcoriaDB/internal/sql"
)

type statement struct {
	ps     *sql.PreparedStatement
	types  []byte
	long   map[int][]byte
	failed bool
}

// Setiap koneksi memiliki ruang ID dan anggaran data sendiri.
type statements struct {
	next  uint32
	byID  map[uint32]*statement
	bytes int
}

func (ss *statements) reset(st *statement) {
	for _, b := range st.long {
		ss.bytes -= len(b)
	}
	st.long = nil
	st.failed = false
}

func (ss *statements) prepare(w io.Writer, s *sql.Session, src string) error {
	if len(ss.byID) >= 64 || ss.next == ^uint32(0) {
		return send(w, 1, []byte("\xff\x5d\x05#42000Too many prepared statements"))
	}
	if _, err := parseQuery(src); err != nil {
		return send(w, 1, errorPacket(err))
	}
	ps, err := s.Prepare(src, sql.MySQL)
	if err != nil {
		return send(w, 1, errorPacket(err))
	}
	n := ps.ParameterCount()
	if n > 1024 {
		return send(w, 1, []byte("\xff\x6e\x05#HY000Too many parameters"))
	}
	cols, err := ps.Describe()
	if err != nil {
		return send(w, 1, errorPacket(sql.NormalizeError(err)))
	}
	if len(cols) > 65535 {
		return send(w, 1, []byte("\xff\x5d\x04#HY000Too many columns"))
	}
	if ss.byID == nil {
		ss.byID = make(map[uint32]*statement)
	}
	ss.next++
	ss.byID[ss.next] = &statement{ps: ps}
	p := binary.LittleEndian.AppendUint32([]byte{0}, ss.next)
	p = binary.LittleEndian.AppendUint16(p, uint16(len(cols)))
	p = binary.LittleEndian.AppendUint16(p, uint16(n))
	if err := send(w, 1, append(p, 0, 0, 0)); err != nil {
		return err
	}
	seq := byte(2)
	for group, count := range []int{n, len(cols)} {
		if count == 0 {
			continue
		}
		for i := range count {
			name := "?"
			if group == 1 {
				name = cols[i].Name
			}
			if err := send(w, seq, column(name)); err != nil {
				return err
			}
			seq++
		}
		if err := send(w, seq, []byte{254, 0, 0, 2, 0}); err != nil {
			return err
		}
		seq++
	}
	return nil
}

func (ss *statements) command(ctx context.Context, w io.Writer, s *sql.Session, p []byte) error {
	if p[0] == 22 {
		return ss.prepare(w, s, string(p[1:]))
	}
	if len(p) < 5 || (p[0] == 25 || p[0] == 26) && len(p) != 5 {
		if p[0] == 24 || p[0] == 25 {
			return io.ErrUnexpectedEOF
		}
		return send(w, 1, []byte("\xff\x87\x07#HY000Malformed packet"))
	}
	id := binary.LittleEndian.Uint32(p[1:])
	st := ss.byID[id]
	if st == nil {
		if p[0] == 24 || p[0] == 25 {
			return nil
		}
		return send(w, 1, []byte("\xff\xdb\x04#HY000Unknown statement"))
	}
	switch p[0] {
	case 24: // SEND_LONG_DATA tidak membalas; laporkan kegagalan saat EXECUTE.
		if len(p) < 7 || len(p)-7 > (1<<20)-ss.bytes || st.failed {
			st.failed = true
			return nil
		}
		idx := int(binary.LittleEndian.Uint16(p[5:]))
		if idx >= st.ps.ParameterCount() {
			st.failed = true
			return nil
		}
		if st.long == nil {
			st.long = make(map[int][]byte)
		}
		if st.long[idx] == nil {
			st.long[idx] = []byte{}
		}
		st.long[idx] = append(st.long[idx], p[7:]...)
		ss.bytes += len(p) - 7
		return nil
	case 25: // CLOSE juga tanpa balasan.
		ss.reset(st)
		delete(ss.byID, id)
		return nil
	case 26:
		ss.reset(st)
		return send(w, 1, []byte{0, 0, 0, 2, 0, 0, 0})
	}
	defer ss.reset(st)
	if st.failed {
		return send(w, 1, []byte("\xff\xba\x04#HY000Invalid long data"))
	}
	args, types, ok := bind(p[5:], st.ps.ParameterCount(), st.types, st.long)
	if !ok {
		return send(w, 1, []byte("\xff\xba\x04#HY000Invalid execute arguments"))
	}
	st.types = types
	res, err := st.ps.Execute(ctx, args...)
	if err != nil {
		return send(w, 1, errorPacket(sql.NormalizeError(err)))
	}
	return writeRows(w, res, true)
}
