package sql

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/codec"
	"github.com/Olyssara/IcoriaDB/internal/crc32c"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

func sampleCatalogState() catalogState {
	return catalogState{
		version:     7,
		nextTableID: 5,
		nextIndexID: 4,
		tables: []Table{
			{
				ID:   1,
				Name: QualifiedName{"app", "users"},
				Columns: []Column{
					{Name: "id", Type: TypeName{Name: "BIGINT"}, NotNull: true},
					{Name: "nama", Type: TypeName{Name: "VARCHAR", Args: []int{64}}, Default: "'x'"},
					{Name: "skor", Type: TypeName{Name: "NUMERIC", Args: []int{10, 2}}},
				},
				PrimaryKey: &KeyConstraint{Name: "pk_users", Columns: []string{"id"}},
				Uniques:    []KeyConstraint{{Name: "uq_nama", Columns: []string{"nama"}}},
				Checks:     []CheckConstraint{{Name: "ck_skor", Expr: "(skor >= 0)"}},
				ForeignKeys: []ForeignKey{{
					Name:       "fk_ref",
					Columns:    []string{"id"},
					Ref:        QualifiedName{"app", "users"},
					RefColumns: []string{"id"},
				}},
				Indexes: []Index{
					{ID: 2, Name: "idx_nama", Columns: []string{"nama"}, Unique: true},
				},
			},
			{
				ID:   4,
				Name: QualifiedName{"public", "log"},
				Columns: []Column{
					{Name: "pesan", Type: TypeName{Name: "TEXT"}},
				},
			},
		},
	}
}

func resealCatalog(payload []byte) []byte {
	var crc [4]byte
	binary.LittleEndian.PutUint32(crc[:], crc32c.Checksum(payload))
	return append(append([]byte(nil), payload...), crc[:]...)
}

func TestCatalogCodec_roundtripDanDeterministik(t *testing.T) {
	st := sampleCatalogState()
	raw1, err := encodeCatalog(st)
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := encodeCatalog(st)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw1, raw2) {
		t.Fatal("encode katalog tidak deterministik")
	}
	got, err := decodeCatalog(raw1)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, st) {
		t.Fatalf("roundtrip beda:\ngot  %+v\nwant %+v", got, st)
	}
}

func TestCatalogCodec_tolakKorupsiDanVersiBaru(t *testing.T) {
	raw, err := encodeCatalog(sampleCatalogState())
	if err != nil {
		t.Fatal(err)
	}
	payload := raw[:len(raw)-4]

	for _, n := range []int{0, 1, len(catalogMagic), len(raw) - 1, len(raw) - 5} {
		if _, err := decodeCatalog(raw[:n]); err == nil {
			t.Fatalf("potongan %d byte diterima", n)
		}
	}
	badCRC := append([]byte(nil), raw...)
	badCRC[len(badCRC)-1] ^= 0xFF
	if _, err := decodeCatalog(badCRC); !errs.Is(err, "IC1002") {
		t.Fatalf("CRC salah harus IC1002, dapat %v", err)
	}
	tampered := append([]byte(nil), raw...)
	tampered[12] ^= 0xFF
	if _, err := decodeCatalog(tampered); !errs.Is(err, "IC1002") {
		t.Fatalf("payload diubah harus IC1002, dapat %v", err)
	}
	resealed := append([]byte(nil), payload...)
	resealed[12] ^= 0xFF
	if _, err := decodeCatalog(resealCatalog(resealed)); err == nil {
		t.Fatal("payload resealed dengan struktur rusak seharusnya ditolak")
	}

	// Versi format masa depan harus ditolak dengan IC1006.
	future := []byte(catalogMagic)
	future = codec.AppendUvarint(future, 2)
	future = codec.AppendUvarint(future, 1)
	future = codec.AppendUvarint(future, 1)
	future = codec.AppendUvarint(future, 1)
	future = codec.AppendUvarint(future, 0)
	if _, err := decodeCatalog(resealCatalog(future)); !errs.Is(err, "IC1006") {
		t.Fatalf("versi 2 harus IC1006, dapat %v", err)
	}

	badMagic := append([]byte(nil), payload...)
	badMagic[0] = 'X'
	if _, err := decodeCatalog(resealCatalog(badMagic)); !errs.Is(err, "IC1003") {
		t.Fatalf("magic salah harus IC1003, dapat %v", err)
	}
	extra := append(append([]byte(nil), payload...), 0xFF)
	if _, err := decodeCatalog(resealCatalog(extra)); !errs.Is(err, "IC1003") {
		t.Fatalf("byte sisa harus IC1003, dapat %v", err)
	}

	// Jumlah tabel raksasa tanpa byte pendukung harus ditolak tanpa alokasi.
	huge := []byte(catalogMagic)
	huge = codec.AppendUvarint(huge, catalogFormatVersion)
	huge = codec.AppendUvarint(huge, 1)
	huge = codec.AppendUvarint(huge, 1)
	huge = codec.AppendUvarint(huge, 1)
	huge = codec.AppendUvarint(huge, 1<<40)
	if _, err := decodeCatalog(resealCatalog(huge)); !errs.Is(err, "IC1003") {
		t.Fatalf("jumlah tabel raksasa harus IC1003, dapat %v", err)
	}

	// ID/nama tabel duplikat ditolak.
	dup := sampleCatalogState()
	dup.tables[1].ID = dup.tables[0].ID
	rawDup, err := encodeCatalog(dup)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeCatalog(rawDup); !errs.Is(err, "IC1003") {
		t.Fatalf("ID duplikat harus IC1003, dapat %v", err)
	}
	dup = sampleCatalogState()
	dup.tables[1].Name = dup.tables[0].Name
	rawDup, err = encodeCatalog(dup)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeCatalog(rawDup); !errs.Is(err, "IC1003") {
		t.Fatalf("nama duplikat harus IC1003, dapat %v", err)
	}
}

func TestCatalogCodec_tolakInvarianSemantikRusak(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*catalogState)
	}{
		{"tipe kolom tidak didukung", func(st *catalogState) {
			st.tables[0].Columns[0].Type = TypeName{Name: "JSON"}
		}},
		{"nama kolom duplikat", func(st *catalogState) {
			st.tables[0].Columns[1].Name = st.tables[0].Columns[0].Name
		}},
		{"nama kolom kosong", func(st *catalogState) {
			st.tables[0].Columns[1].Name = ""
		}},
		{"pk kolom hilang", func(st *catalogState) {
			st.tables[0].PrimaryKey.Columns = []string{"tidak_ada"}
		}},
		{"pk kolom nullable", func(st *catalogState) {
			st.tables[0].Columns[0].NotNull = false
		}},
		{"unique kolom hilang", func(st *catalogState) {
			st.tables[0].Uniques[0].Columns = []string{"tidak_ada"}
		}},
		{"indeks kolom hilang", func(st *catalogState) {
			st.tables[0].Indexes[0].Columns = []string{"tidak_ada"}
		}},
		{"indeks id duplikat", func(st *catalogState) {
			st.tables[1].Indexes = []Index{{ID: 2, Name: "idx_dup", Columns: []string{"pesan"}}}
		}},
		{"indeks nama duplikat", func(st *catalogState) {
			st.tables[0].Indexes = append(st.tables[0].Indexes, Index{ID: 3, Name: "idx_nama", Columns: []string{"id"}})
		}},
		{"indeks id di luar rentang", func(st *catalogState) {
			st.tables[0].Indexes[0].ID = st.nextIndexID
		}},
		{"fk kolom lokal hilang", func(st *catalogState) {
			st.tables[0].ForeignKeys[0].Columns = []string{"tidak_ada"}
		}},
		{"fk jumlah kolom beda", func(st *catalogState) {
			st.tables[0].ForeignKeys[0].Columns = []string{"id", "nama"}
		}},
		{"fk tabel referensi hilang", func(st *catalogState) {
			st.tables[0].ForeignKeys[0].Ref = QualifiedName{"app", "tidak_ada"}
		}},
		{"fk kolom referensi hilang", func(st *catalogState) {
			st.tables[0].ForeignKeys[0].RefColumns = []string{"tidak_ada"}
		}},
		{"fk referensi tidak unik", func(st *catalogState) {
			st.tables[0].ForeignKeys[0].RefColumns = []string{"skor"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := sampleCatalogState()
			tc.mutate(&st)
			raw, err := encodeCatalog(st)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeCatalog(raw); !errs.Is(err, "IC1003") {
				t.Fatalf("decode error = %v, mau IC1003", err)
			}
		})
	}
}

func TestFormatExpr_dapatDiparseUlang(t *testing.T) {
	cases := []string{
		"a = 1 AND b IS NOT NULL",
		"NOT (x IN (1, 'it''s', $1))",
		"x BETWEEN -1 AND 10",
		"nama ILIKE 'a%'",
		"coalesce(a, CAST(b AS VARCHAR(10)))",
		"COUNT(*) > 0",
		`"nama kolom" = 'it''s'`,
		`"select" IN ("my func"("a.b"), 1)`,
		`CAST(x AS "my type")`,
	}
	for _, src := range cases {
		stmt := mustParseOne(t, "SELECT "+src, Postgres).(*SelectStmt)
		formatted := formatExpr(stmt.Items[0].Expr)
		if formatted == "" {
			t.Fatalf("formatExpr(%q) kosong", src)
		}
		re := mustParseOne(t, "SELECT "+formatted, Postgres).(*SelectStmt)
		if got := formatExpr(re.Items[0].Expr); got != formatted {
			t.Fatalf("format ulang tidak stabil: %q -> %q -> %q", src, formatted, got)
		}
	}
}

func FuzzCatalogDecode(f *testing.F) {
	raw, err := encodeCatalog(sampleCatalogState())
	if err != nil {
		f.Fatal(err)
	}
	f.Add(raw)
	f.Add([]byte{})
	f.Add([]byte(catalogMagic))
	empty, err := encodeCatalog(catalogState{version: 1, nextTableID: 1, nextIndexID: 1})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(empty)
	f.Fuzz(func(t *testing.T, data []byte) {
		st, err := decodeCatalog(data)
		if err != nil {
			return
		}
		enc, err := encodeCatalog(st)
		if err != nil {
			t.Fatalf("encode hasil decode gagal: %v", err)
		}
		st2, err := decodeCatalog(enc)
		if err != nil {
			t.Fatalf("decode ulang gagal: %v", err)
		}
		if !reflect.DeepEqual(st, st2) {
			t.Fatalf("state berubah setelah encode/decode ulang")
		}
	})
}
