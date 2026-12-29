package sql

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/kv"
)

// countingStore membungkus KVStore untuk menghitung scan penuh vs range
// scan indeks serta menyuntikkan kegagalan Apply.
type countingStore struct {
	*KVStore
	fullScans  int
	rangeScans int
	applies    int
	failApply  error
}

func (c *countingStore) ScanPrefix(ctx context.Context, prefix []byte, fn func(key, value []byte) (bool, error)) error {
	c.fullScans++
	return c.KVStore.ScanPrefix(ctx, prefix, fn)
}

func (c *countingStore) ScanRange(ctx context.Context, lower, upper []byte, fn func(key, value []byte) (bool, error)) error {
	c.rangeScans++
	return c.KVStore.ScanRange(ctx, lower, upper, fn)
}

// OpenView menjaga agar scan lewat snapshot tetap terhitung.
func (c *countingStore) OpenView() (ReadView, error) {
	view, err := c.KVStore.OpenView()
	return &countingView{ReadView: view, store: c}, err
}

type countingView struct {
	ReadView
	store *countingStore
}

func (v *countingView) ScanPrefix(ctx context.Context, prefix []byte, fn func(key, value []byte) (bool, error)) error {
	v.store.fullScans++
	return v.ReadView.ScanPrefix(ctx, prefix, fn)
}

func (v *countingView) ScanRange(ctx context.Context, lower, upper []byte, fn func(key, value []byte) (bool, error)) error {
	v.store.rangeScans++
	return v.ReadView.ScanRange(ctx, lower, upper, fn)
}

func (c *countingStore) Apply(ctx context.Context, puts []KeyValue, deletes [][]byte) error {
	_, err := c.ApplySeq(ctx, puts, deletes)
	return err
}

func (c *countingStore) ApplySeq(ctx context.Context, puts []KeyValue, deletes [][]byte) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if c.failApply != nil {
		return 0, c.failApply
	}
	c.applies++
	return c.KVStore.ApplySeq(ctx, puts, deletes)
}

func (c *countingStore) resetCounts() {
	c.fullScans = 0
	c.rangeScans = 0
}

const indexTestDDL = `
CREATE TABLE barang (
	id INT PRIMARY KEY,
	nama TEXT,
	kategori TEXT,
	harga INT,
	stok INT
);
CREATE TABLE tanpa_pk (nama TEXT, kategori TEXT);
CREATE TABLE dup (id INT PRIMARY KEY, a INT);
CREATE TABLE unik_nol (id INT PRIMARY KEY, kode TEXT);
CREATE TABLE produk_harga (id INT PRIMARY KEY, harga NUMERIC(10,2));
`

func newIndexTestSession(t *testing.T) (*Session, *kv.DB, *countingStore) {
	t.Helper()
	fs := vfs.NewMem()
	db, err := kv.Open("data", &kv.Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	store := &countingStore{KVStore: &KVStore{DB: db}}
	c, err := OpenCatalog(store)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	s, err := NewSession(c, store)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	ddl, err := Parse(indexTestDDL, Postgres)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err := c.ApplyDDL(context.Background(), ddl...); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	return s, db, store
}

func collectPrefixKeys(t *testing.T, store Store, prefix []byte) [][]byte {
	t.Helper()
	scanner, ok := store.(PrefixScanner)
	if !ok {
		t.Fatal("store tidak mendukung ScanPrefix")
	}
	var keys [][]byte
	err := scanner.ScanPrefix(context.Background(), prefix, func(key, value []byte) (bool, error) {
		keys = append(keys, append([]byte(nil), key...))
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(keys, func(i, j int) bool { return bytes.Compare(keys[i], keys[j]) < 0 })
	return keys
}

func TestIndex_createBackfillDropDanUnique(t *testing.T) {
	s, db, store := newIndexTestSession(t)
	defer func() { _ = db.Close() }()

	mustExecSQL(t, s, `INSERT INTO barang (id, nama, kategori, harga, stok) VALUES
		(1, 'apel', 'buah', 100, 5), (2, 'anggur', 'buah', 250, 2),
		(3, 'wortel', 'sayur', 50, 10), (4, 'bayam', 'sayur', 150, 0)`)
	ctx := context.Background()

	// Backfill indeks pada tabel yang sudah berisi baris.
	mustExecSQL(t, s, `CREATE INDEX idx_kategori ON barang (kategori)`)
	tbl, ok := s.Catalog().LookupTable(QualifiedName{"barang"})
	if !ok || len(tbl.Indexes) != 1 {
		t.Fatalf("indeks setelah CREATE = %+v, %v", tbl.Indexes, ok)
	}
	idxKat := tbl.Indexes[0]
	if idxKat.Name != "idx_kategori" || idxKat.Unique || len(idxKat.Columns) != 1 || idxKat.Columns[0] != "kategori" || idxKat.ID == 0 {
		t.Fatalf("definisi indeks = %+v", idxKat)
	}
	prefix, err := EncodeIndexPrefix(idxKat.ID)
	if err != nil {
		t.Fatal(err)
	}
	keys := collectPrefixKeys(t, store, prefix)
	if len(keys) != 4 {
		t.Fatalf("entri backfill = %d, mau 4", len(keys))
	}
	for _, key := range keys {
		vals, loc, err := ParseIndexEntryKey(tbl, idxKat, key)
		if err != nil {
			t.Fatalf("entri indeks tidak valid: %v", err)
		}
		if len(vals) != 1 || vals[0].IsNull() || vals[0].Text == "" || loc.Kind != LocatorPrimaryKey {
			t.Fatalf("isi entri indeks = %+v loc=%+v", vals, loc)
		}
	}

	// IF NOT EXISTS tidak menaikkan versi; duplikat tanpa IF NOT EXISTS ditolak.
	v := s.Catalog().Version()
	mustExecSQL(t, s, `CREATE INDEX IF NOT EXISTS idx_kategori ON barang (kategori)`)
	if s.Catalog().Version() != v {
		t.Fatal("CREATE INDEX IF NOT EXISTS menaikkan versi")
	}
	assertSQLCode(t, s, `CREATE INDEX idx_kategori ON barang (kategori)`, "IC3004")
	assertSQLCode(t, s, `CREATE INDEX idx_missing ON tidak_ada (kategori)`, "IC3002")
	assertSQLCode(t, s, `CREATE INDEX idx_kolom ON barang (tidak_ada)`, "IC3003")
	assertSQLCode(t, s, `CREATE INDEX idx_ganda ON barang (kategori, kategori)`, "IC3001")
	assertSQLCode(t, s, `CREATE INDEX app.idx_schema ON barang (kategori)`, "IC3001")

	mustExecSQL(t, s, `CREATE UNIQUE INDEX uq_nama ON barang (nama)`)
	assertSQLCode(t, s, `INSERT INTO barang (id, nama, kategori) VALUES (5, 'apel', 'buah')`, "IC3005")

	// Indeks UNIQUE gagal bila data lama duplikat; katalog dan store bersih.
	mustExecSQL(t, s, `INSERT INTO dup (id, a) VALUES (1, 10), (2, 10)`)
	c := s.Catalog()
	c.mu.Lock()
	nextIdx := c.state.nextIndexID
	c.mu.Unlock()
	v = c.Version()
	_, err = s.ExecuteSQL(ctx, `CREATE UNIQUE INDEX uq_dup_a ON dup (a)`, Postgres)
	if !errs.Is(err, "IC3005") {
		t.Fatalf("CREATE UNIQUE INDEX duplikat harus IC3005, dapat %v", err)
	}
	if c.Version() != v {
		t.Fatal("CREATE UNIQUE INDEX gagal menaikkan versi")
	}
	dupTbl, _ := c.LookupTable(QualifiedName{"dup"})
	if len(dupTbl.Indexes) != 0 {
		t.Fatalf("indeks gagal tersisa di katalog: %+v", dupTbl.Indexes)
	}
	failedPrefix, _ := EncodeIndexPrefix(nextIdx)
	if keys := collectPrefixKeys(t, store, failedPrefix); len(keys) != 0 {
		t.Fatalf("backfill gagal meninggalkan %d entri", len(keys))
	}

	// UNIQUE dengan banyak NULL diizinkan.
	mustExecSQL(t, s, `INSERT INTO unik_nol (id, kode) VALUES (1, NULL), (2, NULL), (3, 'a')`)
	mustExecSQL(t, s, `CREATE UNIQUE INDEX uq_kode ON unik_nol (kode)`)
	assertSQLCode(t, s, `INSERT INTO unik_nol (id, kode) VALUES (4, 'a')`, "IC3005")
	mustExecSQL(t, s, `INSERT INTO unik_nol (id, kode) VALUES (5, NULL)`)

	// DROP INDEX membersihkan entri dan definisi katalog.
	mustExecSQL(t, s, `DROP INDEX idx_kategori`)
	if keys := collectPrefixKeys(t, store, prefix); len(keys) != 0 {
		t.Fatalf("entri indeks tersisa %d setelah DROP INDEX", len(keys))
	}
	tbl, _ = s.Catalog().LookupTable(QualifiedName{"barang"})
	if len(tbl.Indexes) != 1 || tbl.Indexes[0].Name != "uq_nama" {
		t.Fatalf("indeks setelah drop = %+v", tbl.Indexes)
	}
	v = s.Catalog().Version()
	mustExecSQL(t, s, `DROP INDEX IF EXISTS idx_kategori`)
	if s.Catalog().Version() != v {
		t.Fatal("DROP INDEX IF EXISTS menaikkan versi")
	}
	assertSQLCode(t, s, `DROP INDEX idx_kategori`, "IC3002")
	assertSQLCode(t, s, `DROP INDEX uq_nama ON tidak_ada`, "IC3002")
	// Sintaks MySQL DROP INDEX ... ON tabel.
	mustExecSQL(t, s, `DROP INDEX uq_nama ON barang`)
	tbl, _ = s.Catalog().LookupTable(QualifiedName{"barang"})
	if len(tbl.Indexes) != 0 {
		t.Fatalf("indeks setelah DROP ON = %+v", tbl.Indexes)
	}
	// DROP TABLE juga membersihkan entri indeks sekunder tabel tersebut.
	mustExecSQL(t, s, `CREATE TABLE tmp (id INT PRIMARY KEY, v INT)`)
	mustExecSQL(t, s, `INSERT INTO tmp (id, v) VALUES (1, 10)`)
	mustExecSQL(t, s, `CREATE INDEX idx_tmp_v ON tmp (v)`)
	tmpTbl, _ := s.Catalog().LookupTable(QualifiedName{"tmp"})
	tmpPrefix := mustIndexPrefix(t, tmpTbl, "idx_tmp_v")
	if keys := collectPrefixKeys(t, store, tmpPrefix); len(keys) != 1 {
		t.Fatalf("entri indeks tmp = %d, mau 1", len(keys))
	}
	mustExecSQL(t, s, `DROP TABLE tmp`)
	if keys := collectPrefixKeys(t, store, tmpPrefix); len(keys) != 0 {
		t.Fatalf("DROP TABLE meninggalkan %d entri indeks", len(keys))
	}

	assertQueryRows(t, s, `SELECT id FROM barang ORDER BY id`, []string{"id"},
		[][]string{{"1"}, {"2"}, {"3"}, {"4"}})
}

func TestIndex_DMLMemeliharaIndeksDDL(t *testing.T) {
	s, db, store := newIndexTestSession(t)
	defer func() { _ = db.Close() }()

	mustExecSQL(t, s, `INSERT INTO barang (id, nama, kategori, harga) VALUES (1, 'apel', 'buah', 100), (2, 'anggur', 'buah', 200)`)
	mustExecSQL(t, s, `CREATE INDEX idx_kat ON barang (kategori)`)
	mustExecSQL(t, s, `CREATE UNIQUE INDEX uq_nama ON barang (nama)`)
	tbl, _ := s.Catalog().LookupTable(QualifiedName{"barang"})
	if len(tbl.Indexes) != 2 {
		t.Fatalf("indeks = %+v", tbl.Indexes)
	}

	// INSERT menulis entri; duplikat UNIQUE ditolak sebelum menulis.
	mustExecSQL(t, s, `INSERT INTO barang (id, nama, kategori, harga) VALUES (3, 'pisang', 'buah', 150)`)
	assertSQLCode(t, s, `INSERT INTO barang (id, nama, kategori, harga) VALUES (4, 'apel', 'lain', 10)`, "IC3005")
	assertQueryRows(t, s, `SELECT id FROM barang WHERE nama = 'pisang'`, []string{"id"}, [][]string{{"3"}})

	// UPDATE mengganti nilai unik dan indeks; nilai lama hilang dari indeks.
	mustExecSQL(t, s, `UPDATE barang SET nama = 'anggur_merah', kategori = 'sayur' WHERE id = 2`)
	assertQueryRows(t, s, `SELECT id FROM barang WHERE nama = 'anggur'`, []string{"id"}, nil)
	assertQueryRows(t, s, `SELECT id FROM barang WHERE nama = 'anggur_merah'`, []string{"id"}, [][]string{{"2"}})
	assertQueryRows(t, s, `SELECT id FROM barang WHERE kategori = 'buah' ORDER BY id`, []string{"id"}, [][]string{{"1"}, {"3"}})
	assertSQLCode(t, s, `UPDATE barang SET nama = 'apel' WHERE id = 2`, "IC3005")

	// DELETE membersihkan entri indeks.
	mustExecSQL(t, s, `DELETE FROM barang WHERE id = 1`)
	assertQueryRows(t, s, `SELECT id FROM barang WHERE nama = 'apel'`, []string{"id"}, nil)
	assertQueryRows(t, s, `SELECT id FROM barang WHERE kategori = 'buah' ORDER BY id`, []string{"id"}, [][]string{{"3"}})
	if keys := collectPrefixKeys(t, store, mustIndexPrefix(t, tbl, "idx_kat")); len(keys) != 2 {
		t.Fatalf("entri idx_kat = %d, mau 2", len(keys))
	}
}

func mustIndexPrefix(t *testing.T, table Table, name string) []byte {
	t.Helper()
	for _, idx := range table.Indexes {
		if idx.Name == name {
			prefix, err := EncodeIndexPrefix(idx.ID)
			if err != nil {
				t.Fatal(err)
			}
			return prefix
		}
	}
	t.Fatalf("indeks %s tidak ada", name)
	return nil
}

func TestIndex_atomikGagalStoreDanBatch(t *testing.T) {
	s, db, store := newIndexTestSession(t)
	defer func() { _ = db.Close() }()
	ctx := context.Background()

	mustExecSQL(t, s, `INSERT INTO barang (id, nama, kategori) VALUES (1, 'a', 'x')`)
	mustExecSQL(t, s, `INSERT INTO dup (id, a) VALUES (1, 5), (2, 5)`)

	// Batch berisi CREATE INDEX valid lalu CREATE UNIQUE INDEX gagal:
	// indeks pertama tidak boleh terbentuk.
	c := s.Catalog()
	c.mu.Lock()
	nextIdx := c.state.nextIndexID
	c.mu.Unlock()
	v := c.Version()
	stmts, err := Parse(`CREATE INDEX idx_batch ON barang (kategori); CREATE UNIQUE INDEX uq_batch ON dup (a)`, Postgres)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ApplyDDL(ctx, stmts...); !errs.Is(err, "IC3005") {
		t.Fatalf("batch harus IC3005, dapat %v", err)
	}
	if c.Version() != v {
		t.Fatal("batch gagal menaikkan versi")
	}
	tbl, _ := c.LookupTable(QualifiedName{"barang"})
	if len(tbl.Indexes) != 0 {
		t.Fatalf("indeks batch gagal tersisa: %+v", tbl.Indexes)
	}
	prefix, _ := EncodeIndexPrefix(nextIdx)
	if keys := collectPrefixKeys(t, store, prefix); len(keys) != 0 {
		t.Fatalf("batch gagal meninggalkan %d entri", len(keys))
	}

	// Kegagalan Apply saat CREATE INDEX tidak mengubah katalog/entri.
	failErr := errors.New("gagal tulis")
	store.failApply = failErr
	if _, err := s.ExecuteSQL(ctx, `CREATE INDEX idx_gagal ON barang (kategori)`, Postgres); !errors.Is(err, failErr) {
		t.Fatalf("CREATE INDEX gagal store = %v, mau membungkus %v", err, failErr)
	}
	tbl, _ = c.LookupTable(QualifiedName{"barang"})
	if len(tbl.Indexes) != 0 || c.Version() != v {
		t.Fatal("CREATE INDEX gagal store mengubah katalog")
	}
	if keys := collectPrefixKeys(t, store, prefix); len(keys) != 0 {
		t.Fatalf("CREATE INDEX gagal store menulis %d entri", len(keys))
	}
	store.failApply = nil
	mustExecSQL(t, s, `CREATE INDEX idx_ok ON barang (kategori)`)
	tbl, _ = c.LookupTable(QualifiedName{"barang"})
	okIdx := tbl.Indexes[0]
	okPrefix, _ := EncodeIndexPrefix(okIdx.ID)
	if keys := collectPrefixKeys(t, store, okPrefix); len(keys) != 1 {
		t.Fatalf("entri idx_ok = %d, mau 1", len(keys))
	}

	// Kegagalan Apply saat DROP INDEX tidak menghapus katalog/entri.
	store.failApply = failErr
	if _, err := s.ExecuteSQL(ctx, `DROP INDEX idx_ok`, Postgres); !errors.Is(err, failErr) {
		t.Fatalf("DROP INDEX gagal store = %v, mau membungkus %v", err, failErr)
	}
	tbl, _ = c.LookupTable(QualifiedName{"barang"})
	if len(tbl.Indexes) != 1 || len(collectPrefixKeys(t, store, okPrefix)) != 1 {
		t.Fatal("DROP INDEX gagal store mengubah katalog/entri")
	}
	store.failApply = nil
	mustExecSQL(t, s, `DROP INDEX idx_ok`)
	if keys := collectPrefixKeys(t, store, okPrefix); len(keys) != 0 {
		t.Fatalf("DROP INDEX sukses meninggalkan %d entri", len(keys))
	}

	// Context batal ditolak tanpa mutasi.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.ExecuteSQL(cctx, `CREATE INDEX idx_batal ON barang (kategori)`, Postgres); !errors.Is(err, context.Canceled) {
		t.Fatalf("CREATE INDEX context batal = %v", err)
	}
	tbl, _ = c.LookupTable(QualifiedName{"barang"})
	if len(tbl.Indexes) != 0 {
		t.Fatal("context batal mengubah katalog")
	}
}

func TestIndex_plannerScanIndeksRangeDanResidual(t *testing.T) {
	s, db, store := newIndexTestSession(t)
	defer func() { _ = db.Close() }()

	mustExecSQL(t, s, `INSERT INTO barang (id, nama, kategori, harga, stok) VALUES
		(1, 'apel', 'buah', 100, 5),
		(2, 'anggur', 'buah', 250, 2),
		(3, 'wortel', 'sayur', 50, 10),
		(4, 'bayam', 'sayur', 150, 0),
		(5, 'pir', NULL, 200, 3),
		(6, 'melon', 'buah', 300, 1)`)
	mustExecSQL(t, s, `CREATE INDEX idx_kat ON barang (kategori)`)
	mustExecSQL(t, s, `CREATE INDEX idx_kat_harga ON barang (kategori, harga)`)
	mustExecSQL(t, s, `CREATE INDEX idx_harga ON barang (harga)`)

	check := func(src string, wantRows [][]string, wantRange, wantFull int) {
		t.Helper()
		store.resetCounts()
		assertQueryRows(t, s, src, []string{"id"}, wantRows)
		if store.rangeScans != wantRange || store.fullScans != wantFull {
			t.Fatalf("%q scan: range=%d full=%d, mau range=%d full=%d",
				src, store.rangeScans, store.fullScans, wantRange, wantFull)
		}
	}

	// Kesamaan dan rentang satu kolom.
	check(`SELECT id FROM barang WHERE kategori = 'buah' ORDER BY id`,
		[][]string{{"1"}, {"2"}, {"6"}}, 1, 0)
	check(`SELECT id FROM barang WHERE harga >= 100 AND harga < 300 ORDER BY id`,
		[][]string{{"1"}, {"2"}, {"4"}, {"5"}}, 1, 0)
	check(`SELECT id FROM barang WHERE 100 <= harga ORDER BY id`,
		[][]string{{"1"}, {"2"}, {"4"}, {"5"}, {"6"}}, 1, 0)
	check(`SELECT id FROM barang WHERE harga BETWEEN 50 AND 150 ORDER BY id`,
		[][]string{{"1"}, {"3"}, {"4"}}, 1, 0)
	// Tanpa ORDER BY, hasil scan indeks tetap mengikuti urutan clustered tabel.
	check(`SELECT id FROM barang WHERE kategori >= 'buah'`,
		[][]string{{"1"}, {"2"}, {"3"}, {"4"}, {"6"}}, 1, 0)
	check(`SELECT id FROM barang WHERE kategori = 'tidak_ada' ORDER BY id`, nil, 1, 0)

	// Indeks komposit: kesamaan awalan + rentang kolom kedua.
	check(`SELECT id FROM barang WHERE kategori = 'buah' AND harga > 100 AND harga <= 300 ORDER BY id`,
		[][]string{{"2"}, {"6"}}, 1, 0)
	check(`SELECT id FROM barang WHERE kategori >= 'buah' AND kategori < 'sayur' ORDER BY id`,
		[][]string{{"1"}, {"2"}, {"6"}}, 1, 0)

	// Residual tetap dievaluasi; NULL tidak ikut kesamaan biasa.
	check(`SELECT id FROM barang WHERE kategori = 'buah' AND nama LIKE 'a%' ORDER BY id`,
		[][]string{{"1"}, {"2"}}, 1, 0)
	check(`SELECT id FROM barang WHERE kategori IN ('buah') AND nama LIKE 'a%' ORDER BY id`,
		[][]string{{"1"}, {"2"}}, 1, 0)
	check(`SELECT id FROM barang WHERE kategori IN ('buah', 'sayur') ORDER BY id`,
		[][]string{{"1"}, {"2"}, {"3"}, {"4"}, {"6"}}, 1, 0)
	check(`SELECT id FROM barang WHERE kategori IN ('buah', NULL) AND harga >= 250 ORDER BY id`,
		[][]string{{"2"}, {"6"}}, 1, 0)
	check(`SELECT id FROM barang WHERE harga IN (50, 250) ORDER BY id`,
		[][]string{{"2"}, {"3"}}, 1, 0)
	check(`SELECT id FROM barang WHERE kategori = 'buah' AND stok > 2 ORDER BY id`,
		[][]string{{"1"}}, 1, 0)
	check(`SELECT id FROM barang WHERE kategori IS NULL`, [][]string{{"5"}}, 0, 1)
	check(`SELECT id FROM barang WHERE harga = 1 AND harga = 2`, nil, 0, 0)

	// Tidak ada indeks/OR/tanpa WHERE -> scan penuh.
	check(`SELECT id FROM barang ORDER BY id`,
		[][]string{{"1"}, {"2"}, {"3"}, {"4"}, {"5"}, {"6"}}, 0, 1)
	check(`SELECT id FROM barang WHERE nama = 'apel'`, [][]string{{"1"}}, 0, 1)
	check(`SELECT id FROM barang WHERE kategori = 'buah' OR harga = 50 ORDER BY id`,
		[][]string{{"1"}, {"2"}, {"3"}, {"6"}}, 0, 1)

	// Tipe tidak sebanding: planner tidak memakai indeks dan error WHERE tetap muncul.
	store.resetCounts()
	if _, err := s.ExecuteSQL(context.Background(), `SELECT id FROM barang WHERE harga = '100'`, Postgres); !errs.Is(err, "IC3010") {
		t.Fatalf("WHERE tipe beda harus IC3010, dapat %v", err)
	}
	if store.rangeScans != 0 || store.fullScans != 1 {
		t.Fatalf("tipe beda scan: range=%d full=%d", store.rangeScans, store.fullScans)
	}

	// NUMERIC: literal INT dan desimal dikonversi ke kunci numerik.
	mustExecSQL(t, s, `INSERT INTO produk_harga (id, harga) VALUES (1, 10.50), (2, 2.00), (3, NULL)`)
	mustExecSQL(t, s, `CREATE INDEX idx_produk_harga ON produk_harga (harga)`)
	store.resetCounts()
	assertQueryRows(t, s, `SELECT id FROM produk_harga WHERE harga >= 5 ORDER BY id`, []string{"id"}, [][]string{{"1"}})
	if store.rangeScans != 1 || store.fullScans != 0 {
		t.Fatalf("range NUMERIC: range=%d full=%d", store.rangeScans, store.fullScans)
	}
	store.resetCounts()
	assertQueryRows(t, s, `SELECT id FROM produk_harga WHERE harga = 2`, []string{"id"}, [][]string{{"2"}})
	if store.rangeScans != 1 || store.fullScans != 0 {
		t.Fatalf("equality NUMERIC: range=%d full=%d", store.rangeScans, store.fullScans)
	}
}

func TestIndex_tabelTanpaPKRowIDDanKorupsi(t *testing.T) {
	s, db, store := newIndexTestSession(t)
	defer func() { _ = db.Close() }()

	mustExecSQL(t, s, `INSERT INTO tanpa_pk (nama, kategori) VALUES ('x', 'a'), ('y', 'a'), ('z', 'b')`)
	mustExecSQL(t, s, `CREATE INDEX idx_tanpa ON tanpa_pk (kategori)`)
	mustExecSQL(t, s, `INSERT INTO tanpa_pk (nama, kategori) VALUES ('w', 'a')`)
	store.resetCounts()
	assertQueryRows(t, s, `SELECT nama FROM tanpa_pk WHERE kategori = 'a' ORDER BY nama`,
		[]string{"nama"}, [][]string{{"w"}, {"x"}, {"y"}})
	if store.rangeScans != 1 || store.fullScans != 0 {
		t.Fatalf("scan indeks rowid: range=%d full=%d", store.rangeScans, store.fullScans)
	}

	// UPDATE/DELETE pada tabel rowid memelihara entri indeks.
	mustExecSQL(t, s, `UPDATE tanpa_pk SET kategori = 'b' WHERE nama = 'x'`)
	mustExecSQL(t, s, `DELETE FROM tanpa_pk WHERE nama = 'y'`)
	store.resetCounts()
	assertQueryRows(t, s, `SELECT nama FROM tanpa_pk WHERE kategori = 'a' ORDER BY nama`,
		[]string{"nama"}, [][]string{{"w"}})
	if store.rangeScans != 1 || store.fullScans != 0 {
		t.Fatalf("scan indeks rowid setelah DML: range=%d full=%d", store.rangeScans, store.fullScans)
	}
	store.resetCounts()
	assertQueryRows(t, s, `SELECT nama FROM tanpa_pk WHERE kategori = 'b' ORDER BY nama`,
		[]string{"nama"}, [][]string{{"x"}, {"z"}})
	if store.rangeScans != 1 || store.fullScans != 0 {
		t.Fatalf("scan indeks rowid kategori b: range=%d full=%d", store.rangeScans, store.fullScans)
	}

	// Payload entri indeks korup terdeteksi saat scan indeks.
	tbl, _ := s.Catalog().LookupTable(QualifiedName{"tanpa_pk"})
	prefix := mustIndexPrefix(t, tbl, "idx_tanpa")
	keys := collectPrefixKeys(t, store, prefix)
	if len(keys) == 0 {
		t.Fatal("tidak ada entri indeks untuk diuji korupsi")
	}
	if err := db.Put(keys[0], []byte{0x02}); err != nil {
		t.Fatal(err)
	}
	_, err := s.ExecuteSQL(context.Background(), `SELECT nama FROM tanpa_pk WHERE kategori = 'a'`, Postgres)
	if !errs.Is(err, "IC1003") {
		t.Fatalf("payload indeks korup harus IC1003, dapat %v", err)
	}
	_ = db.Delete(keys[0])
}

func TestIndex_persistensiReopenDanKatalogKorup(t *testing.T) {
	fs := vfs.NewMem()
	open := func() (*kv.DB, *Session) {
		db, err := kv.Open("data", &kv.Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true})
		if err != nil {
			t.Fatal(err)
		}
		c, err := OpenCatalog(&KVStore{DB: db})
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		s, err := NewSession(c, &KVStore{DB: db})
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		return db, s
	}
	db, s := open()
	mustExecSQL(t, s, `CREATE TABLE t (id INT PRIMARY KEY, nama TEXT, umur INT)`)
	mustExecSQL(t, s, `INSERT INTO t (id, nama, umur) VALUES (1, 'a', 20), (2, 'b', 30)`)
	mustExecSQL(t, s, `CREATE INDEX idx_umur ON t (umur)`)
	mustExecSQL(t, s, `CREATE UNIQUE INDEX uq_nama ON t (nama)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, s = open()
	defer func() { _ = db.Close() }()
	tbl, ok := s.Catalog().LookupTable(QualifiedName{"t"})
	if !ok || len(tbl.Indexes) != 2 {
		t.Fatalf("indeks setelah reopen = %+v", tbl.Indexes)
	}
	assertQueryRows(t, s, `SELECT id FROM t WHERE umur >= 25 ORDER BY id`, []string{"id"}, [][]string{{"2"}})
	assertSQLCode(t, s, `INSERT INTO t (id, nama, umur) VALUES (3, 'a', 40)`, "IC3005")

	// Katalog dengan nama indeks duplikat lintas tabel ditolak decoder.
	raw, err := encodeCatalog(catalogState{
		version:     1,
		nextTableID: 3,
		nextIndexID: 3,
		tables: []Table{
			{
				ID:      1,
				Name:    QualifiedName{"public", "a"},
				Columns: []Column{{Name: "x", Type: TypeName{Name: "INT"}}},
				Indexes: []Index{{ID: 1, Name: "idx_sama", Columns: []string{"x"}}},
			},
			{
				ID:      2,
				Name:    QualifiedName{"public", "b"},
				Columns: []Column{{Name: "x", Type: TypeName{Name: "INT"}}},
				Indexes: []Index{{ID: 2, Name: "idx_sama", Columns: []string{"x"}}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeCatalog(raw); !errs.Is(err, "IC1003") {
		t.Fatalf("nama indeks duplikat lintas tabel harus IC1003, dapat %v", err)
	}
}
