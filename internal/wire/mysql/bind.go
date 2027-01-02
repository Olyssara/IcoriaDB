package mysql

import (
	"encoding/binary"
	"math"
	"strconv"
	"unicode/utf8"

	"github.com/Olyssara/IcoriaDB/internal/sql"
)

// lengthData memeriksa panjang sebelum konversi ke int, termasuk di 32 bit.
func lengthData(p []byte) ([]byte, []byte, bool) {
	if len(p) == 0 {
		return nil, nil, false
	}
	n := uint64(p[0])
	p = p[1:]
	switch n {
	case 251, 255:
		return nil, nil, false
	case 252, 253, 254:
		width := [...]int{2, 3, 8}[n-252]
		if len(p) < width {
			return nil, nil, false
		}
		n = 0
		for i := range width {
			n |= uint64(p[i]) << (8 * i)
		}
		p = p[width:]
	}
	if n > uint64(len(p)) {
		return nil, nil, false
	}
	return p[:n], p[n:], true
}

func parameter(p []byte, typ, flags byte, long []byte) (sql.Value, []byte, bool) {
	var invalid sql.Value
	if flags&0x7f != 0 {
		return invalid, nil, false
	}
	switch typ {
	case 0, 15, 245, 246, 249, 250, 251, 252, 253, 254:
		data := long
		if data == nil {
			var ok bool
			data, p, ok = lengthData(p)
			if !ok {
				return invalid, nil, false
			}
		}
		if typ >= 249 && typ <= 252 {
			return sql.NewBytesValue(data), p, true
		}
		if typ == 0 || typ == 246 {
			if len(data) > 128 {
				return invalid, nil, false
			}
			d, err := sql.ParseDecimal(string(data))
			if err != nil {
				return invalid, nil, false
			}
			return sql.NewNumericValue(d), p, true
		}
		if !utf8.Valid(data) {
			return invalid, nil, false
		}
		return sql.NewTextValue(string(data)), p, true
	}
	widths := [...]byte{1: 1, 2: 2, 3: 4, 4: 4, 5: 8, 8: 8, 9: 4, 13: 2}
	if int(typ) >= len(widths) {
		return invalid, nil, false
	}
	width := int(widths[typ])
	if long != nil || width == 0 || len(p) < width {
		return invalid, nil, false
	}
	var raw [8]byte
	copy(raw[:], p[:width])
	n := binary.LittleEndian.Uint64(raw[:])
	if typ == 4 || typ == 5 {
		x := math.Float64frombits(n)
		if typ == 4 {
			x = float64(math.Float32frombits(uint32(n)))
		}
		d, err := sql.ParseDecimal(strconv.FormatFloat(x, 'f', -1, width*8))
		if err != nil {
			return invalid, nil, false
		}
		return sql.NewNumericValue(d), p[width:], true
	}
	// Perluas tanda hanya untuk integer bertanda.
	if flags == 0 {
		shift := 64 - width*8
		return sql.NewIntValue(int64(n<<shift) >> shift), p[width:], true
	}
	if n > math.MaxInt64 {
		return invalid, nil, false
	}
	return sql.NewIntValue(int64(n)), p[width:], true
}

// bind menerima payload sesudah ID statement. Tipe tersimpan hanya diganti
// bila seluruh payload valid; nilai parameter selalu baru tiap eksekusi.
func bind(p []byte, n int, types []byte, long map[int][]byte) ([]sql.Value, []byte, bool) {
	if len(p) < 5 || p[0] != 0 || binary.LittleEndian.Uint32(p[1:]) != 1 {
		return nil, nil, false
	}
	p = p[5:]
	if n == 0 {
		return nil, nil, len(p) == 0
	}
	size := (n + 7) / 8
	if len(p) <= size || p[size] > 1 {
		return nil, nil, false
	}
	nulls, fresh := p[:size], p[size] == 1
	p = p[size+1:]
	if fresh {
		if len(p) < 2*n {
			return nil, nil, false
		}
		types, p = p[:2*n], p[2*n:]
	}
	if len(types) != 2*n {
		return nil, nil, false
	}
	args := make([]sql.Value, n)
	for i := range args {
		if nulls[i/8]&(1<<(i%8)) != 0 {
			args[i] = sql.NullValue()
			continue
		}
		var ok bool
		args[i], p, ok = parameter(p, types[2*i], types[2*i+1], long[i])
		if !ok {
			return nil, nil, false
		}
	}
	if len(p) != 0 {
		return nil, nil, false
	}
	if fresh {
		types = append([]byte(nil), types...)
	}
	return args, types, true
}
