package mysql

import (
	"bytes"
	"io"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/sql"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/kv"
)

func testSession(t *testing.T) *sql.Session {
	t.Helper()
	db, err := kv.Open("data", &kv.Options{FS: vfs.NewMem(), InsecureNoEncryption: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := &sql.KVStore{DB: db}
	cat, err := sql.OpenCatalog(store)
	if err != nil {
		t.Fatal(err)
	}
	s, err := sql.NewSession(cat, store)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestServe_autocommit_danPemulihan(t *testing.T) {
	s := testSession(t)
	var input, output bytes.Buffer
	for _, p := range []string{
		"\x0e", "\x03CREATE TABLE `items` (id INT PRIMARY KEY)",
		"\x03INSERT INTO items VALUES (7)", "\x03INSERT INTO items VALUES (7)",
		"\x03DELETE FROM items; SELECT 1", "\x03BEGIN", "\x03SELECT id FROM items", "\x01",
	} {
		if err := send(&input, 0, []byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	if err := Serve(t.Context(), struct {
		io.Reader
		io.Writer
	}{&input, &output}, s); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"\x00", "\x00", "\x00\x01", "\xff\x26\x04#23000", "\xff\x28\x04#42000", "\xff\xd3\x04#42000", "\x01", "\x03def", "\xfe", "\x017", "\xfe"} {
		seq := byte(1)
		if i > 6 {
			seq += byte(i - 6)
		}
		p, err := readPacket(&output, seq)
		if err != nil || !bytes.HasPrefix(p, []byte(want)) {
			t.Fatalf("paket %d: %x %v", i, p, err)
		}
	}
	if output.Len() != 0 || s.InTransaction() {
		t.Fatal("sisa paket atau transaksi")
	}
}

func TestQuery_perintahTidakValid_ditolak(t *testing.T) {
	for src, want := range map[string]uint16{
		"SELECT (": 1064, "\xff": 1064, "DELETE FROM t RETURNING id": 1235,
		"UPDATE t SET id=1 RETURNING id": 1235, "SELECT * FROM t FOR UPDATE": 1235,
	} {
		_, err := query(t.Context(), nil, src)
		p := errorPacket(err)
		if err == nil || p[1] != byte(want) || p[2] != byte(want>>8) {
			t.Fatalf("%q: %x", src, p)
		}
	}
}

func TestRowPacket_nilaiDanBatas(t *testing.T) {
	p, err := rowPacket(nil, []sql.Value{sql.NullValue(), sql.NewTextValue(""), sql.NewBoolValue(true), sql.NewTextValue("é")})
	if err != nil || string(p) != "\xfb\x00\x011\x02é" {
		t.Fatalf("%x %v", p, err)
	}
	if _, err := rowPacket(nil, []sql.Value{{Kind: sql.ValueBytes, Raw: make([]byte, maxPacket)}}); err == nil {
		t.Fatal("baris terlalu besar")
	}
	for n, want := range map[uint64]string{250: "\xfa", 251: "\xfc\xfb\x00", 65536: "\xfd\x00\x00\x01", 1 << 24: "\xfe\x00\x00\x00\x01\x00\x00\x00\x00"} {
		if string(length(nil, n)) != want {
			t.Fatalf("panjang %d", n)
		}
	}
}
