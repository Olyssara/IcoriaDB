package mysql

import (
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/sql"
)

func TestBind_integerNullDanTipeUlang(t *testing.T) {
	p := []byte{0, 1, 0, 0, 0, 4, 1, 1, 0, 2, 128, 6, 0, 255, 255, 255}
	args, types, ok := bind(p, 3, nil, nil)
	if !ok || args[0].Int != -1 || args[1].Int != 65535 || !args[2].IsNull() {
		t.Fatal("integer atau NULL salah")
	}
	for i := range p {
		if _, _, ok := bind(p[:i], 3, nil, nil); ok {
			t.Fatalf("paket terpotong %d diterima", i)
		}
	}
	clear(p[7:])
	p[6] = 0
	args, _, ok = bind(p[:10], 3, types, nil)
	if !ok || args[0].Int != 0 || args[1].Int != 0 {
		t.Fatal("tipe tidak tersimpan")
	}
}

func TestParameter_tipeDanBatas(t *testing.T) {
	for _, tc := range []struct {
		typ  byte
		data string
		kind sql.ValueKind
	}{
		{254, "\xfc\x01\x00x", sql.ValueText}, {252, "\xfd\x01\x00\x00x", sql.ValueBytes},
		{246, "\x031.5", sql.ValueNumeric}, {4, "\x00\x00\x80\x3f", sql.ValueNumeric},
		{5, "\x00\x00\x00\x00\x00\x00\xf0\x3f", sql.ValueNumeric},
	} {
		v, rest, ok := parameter([]byte(tc.data), tc.typ, 0, nil)
		if !ok || len(rest) != 0 || v.Kind != tc.kind {
			t.Fatalf("tipe %d", tc.typ)
		}
	}
	for _, typ := range []byte{8, 254} {
		if _, _, ok := parameter([]byte("\xfe\xff\xff\xff\xff\xff\xff\xff\xff"), typ, 128, nil); ok {
			t.Fatal("overflow diterima")
		}
	}
}

func FuzzMySQLExecute(f *testing.F) {
	f.Add([]byte{0, 1, 0, 0, 0, 0, 1, 254, 0, 1, 'x'})
	f.Add([]byte{0, 1, 0, 0, 0, 0, 1, 8, 0, 1, 2, 3, 4, 5, 6, 7, 8})
	f.Fuzz(func(t *testing.T, p []byte) {
		if a, types, ok := bind(p, 1, nil, nil); ok && (len(a) != 1 || len(types) != 2) {
			t.Fatal("jumlah parameter")
		}
	})
}
