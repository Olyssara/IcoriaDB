package sql

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/kv"
)

type memStore struct {
	mu        sync.Mutex
	data      map[string][]byte
	failApply error
	applies   int
	gets      int
}

func newMemStore() *memStore {
	return &memStore{data: make(map[string][]byte)}
}

func (m *memStore) Get(key []byte) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gets++
	v, ok := m.data[string(key)]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), v...), true, nil
}

func (m *memStore) Apply(ctx context.Context, puts []KeyValue, deletes [][]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failApply != nil {
		return m.failApply
	}
	for _, k := range deletes {
		delete(m.data, string(k))
	}
	for _, p := range puts {
		m.data[string(p.Key)] = append([]byte(nil), p.Value...)
	}
	m.applies++
	return nil
}

func (m *memStore) ScanPrefix(ctx context.Context, prefix []byte, fn func(key, value []byte) (bool, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	keys := make([]string, 0, len(m.data))
	for k := range m.data {
		if bytes.HasPrefix([]byte(k), prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	snap := make(map[string][]byte, len(keys))
	for _, k := range keys {
		snap[k] = append([]byte(nil), m.data[k]...)
	}
	m.mu.Unlock()
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		cont, err := fn([]byte(k), snap[k])
		if err != nil {
			return err
		}
		if !cont {
			break
		}
	}
	return nil
}

func (m *memStore) snapshot() map[string][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string][]byte, len(m.data))
	for k, v := range m.data {
		out[k] = append([]byte(nil), v...)
	}
	return out
}

func parseDDL(t *testing.T, src string, dialect Dialect) []Statement {
	t.Helper()
	stmts, err := Parse(src, dialect)
	if err != nil {
		t.Fatalf("Parse DDL gagal: %v", err)
	}
	return stmts
}

func applySQL(t *testing.T, c *Catalog, src string) uint64 {
	t.Helper()
	v, err := c.ApplyDDL(context.Background(), parseDDL(t, src, Postgres)...)
	if err != nil {
		t.Fatalf("ApplyDDL(%q) error: %v", src, err)
	}
	return v
}

func TestCatalog_createDropBerversiDanPersisten(t *testing.T) {
	store := newMemStore()
	c, err := OpenCatalog(store)
	if err != nil {
		t.Fatal(err)
	}
	if c.Version() != 0 || len(c.Tables()) != 0 {
		t.Fatalf("katalog awal version=%d tables=%d", c.Version(), len(c.Tables()))
	}
	src := `
CREATE TABLE app.users (
	id BIGINT PRIMARY KEY,
	email TEXT UNIQUE,
	manager_id BIGINT REFERENCES app.users (id)
);
CREATE TABLE app.orders (
	id BIGINT NOT NULL,
	nama VARCHAR(100) DEFAULT 'x' CHECK (nama <> ''),
	harga NUMERIC(10, 2) DEFAULT 0,
	user_id BIGINT,
	flag BOOLEAN DEFAULT TRUE,
	PRIMARY KEY (id),
	CONSTRAINT uq_nama UNIQUE (nama, user_id),
	CONSTRAINT fk_user FOREIGN KEY (user_id) REFERENCES app.users (id),
	CONSTRAINT ck_harga CHECK (harga >= 0)
);`
	v := applySQL(t, c, src)
	if v != 1 {
		t.Fatalf("versi = %d, mau 1", v)
	}
	if store.applies != 1 {
		t.Fatalf("apply ke store = %d, mau 1 batch", store.applies)
	}
	if _, ok := store.data[string(CatalogKey())]; !ok {
		t.Fatal("kunci katalog tidak ditulis")
	}

	tables := c.Tables()
	if len(tables) != 2 || tables[0].ObjectName() != "orders" || tables[1].ObjectName() != "users" {
		t.Fatalf("tabel = %+v", tables)
	}
	users := tables[1]
	if users.ID != 1 || users.Schema() != "app" || len(users.Columns) != 3 {
		t.Fatalf("users = %+v", users)
	}
	if users.PrimaryKey == nil || !reflect.DeepEqual(users.PrimaryKey.Columns, []string{"id"}) {
		t.Fatalf("users PK = %+v", users.PrimaryKey)
	}
	if users.Columns[0].NotNull != true {
		t.Fatal("kolom PK harus NOT NULL")
	}
	if len(users.Uniques) != 1 || !reflect.DeepEqual(users.Uniques[0].Columns, []string{"email"}) {
		t.Fatalf("users uniques = %+v", users.Uniques)
	}
	if len(users.ForeignKeys) != 1 || !reflect.DeepEqual(users.ForeignKeys[0].Ref, QualifiedName{"app", "users"}) ||
		!reflect.DeepEqual(users.ForeignKeys[0].RefColumns, []string{"id"}) {
		t.Fatalf("users FK = %+v", users.ForeignKeys)
	}

	orders := tables[0]
	if orders.ID != 2 || len(orders.Columns) != 5 {
		t.Fatalf("orders = %+v", orders)
	}
	if orders.Columns[0].NotNull != true || orders.Columns[3].NotNull != false {
		t.Fatalf("flag not null orders = %+v", orders.Columns)
	}
	if orders.Columns[1].Default != "'x'" || orders.Columns[2].Default != "0" || orders.Columns[4].Default != "TRUE" {
		t.Fatalf("default orders = %+v", orders.Columns)
	}
	if orders.Columns[1].Type.Name != "VARCHAR" || !reflect.DeepEqual(orders.Columns[1].Type.Args, []int{100}) {
		t.Fatalf("tipe nama = %+v", orders.Columns[1].Type)
	}
	if len(orders.Checks) != 2 || orders.Checks[0].Name != "" || orders.Checks[0].Expr != "(nama <> '')" || orders.Checks[1].Name != "ck_harga" || orders.Checks[1].Expr != "(harga >= 0)" {
		t.Fatalf("checks orders = %+v", orders.Checks)
	}
	if len(orders.Uniques) != 1 || orders.Uniques[0].Name != "uq_nama" || !reflect.DeepEqual(orders.Uniques[0].Columns, []string{"nama", "user_id"}) {
		t.Fatalf("uniques orders = %+v", orders.Uniques)
	}
	if len(orders.ForeignKeys) != 1 || orders.ForeignKeys[0].Name != "fk_user" ||
		!reflect.DeepEqual(orders.ForeignKeys[0].Columns, []string{"user_id"}) ||
		!reflect.DeepEqual(orders.ForeignKeys[0].Ref, QualifiedName{"app", "users"}) ||
		!reflect.DeepEqual(orders.ForeignKeys[0].RefColumns, []string{"id"}) {
		t.Fatalf("FK orders = %+v", orders.ForeignKeys)
	}
	if got, ok := c.TableByID(2); !ok || got.ObjectName() != "orders" {
		t.Fatalf("TableByID(2) = %+v, %v", got, ok)
	}
	if got, ok := c.LookupTable(QualifiedName{"app", "users"}); !ok || got.ID != 1 {
		t.Fatalf("LookupTable(users) = %+v, %v", got, ok)
	}

	// Buka ulang memuat state identik.
	c2, err := OpenCatalog(store)
	if err != nil {
		t.Fatal(err)
	}
	if c2.Version() != 1 || !reflect.DeepEqual(c2.Tables(), c.Tables()) {
		t.Fatalf("reopen beda: version=%d tables=%+v", c2.Version(), c2.Tables())
	}

	// IF NOT EXISTS / DROP IF EXISTS no-op tidak menaikkan versi.
	if v := applySQL(t, c, "CREATE TABLE IF NOT EXISTS app.users (id INT)"); v != 1 {
		t.Fatalf("IF NOT EXISTS menaikkan versi ke %d", v)
	}
	if _, err := c.ApplyDDL(context.Background(), parseDDL(t, "CREATE TABLE app.users (id INT)", Postgres)...); !errs.Is(err, "IC3004") {
		t.Fatalf("CREATE duplikat harus IC3004, dapat %v", err)
	}
	if v := applySQL(t, c, "DROP TABLE IF EXISTS app.tidak_ada"); v != 1 {
		t.Fatalf("DROP IF EXISTS menaikkan versi ke %d", v)
	}
	if _, err := c.ApplyDDL(context.Background(), parseDDL(t, "DROP TABLE tidak_ada", Postgres)...); !errs.Is(err, "IC3002") {
		t.Fatalf("DROP tabel hilang harus IC3002, dapat %v", err)
	}
	// FK orders mencegah users dihapus.
	if _, err := c.ApplyDDL(context.Background(), parseDDL(t, "DROP TABLE app.users", Postgres)...); !errs.Is(err, "IC3006") {
		t.Fatalf("DROP direferensikan harus IC3006, dapat %v", err)
	}
	if c.Version() != 1 {
		t.Fatalf("versi berubah setelah DDL gagal: %d", c.Version())
	}
	// Dua tabel yang saling mereferensi boleh dihapus dalam satu transaksi.
	if v := applySQL(t, c, "DROP TABLE app.orders, app.users"); v != 2 {
		t.Fatalf("versi setelah drop = %d, mau 2", v)
	}
	if len(c.Tables()) != 0 {
		t.Fatalf("tabel tersisa: %+v", c.Tables())
	}
	// ID tabel tidak dipakai ulang.
	applySQL(t, c, "CREATE TABLE app.baru (id INT)")
	baru, ok := c.LookupTable(QualifiedName{"app", "baru"})
	if !ok || baru.ID != 3 {
		t.Fatalf("ID tabel baru = %d, %v; mau 3", baru.ID, ok)
	}
}

func TestCatalog_rejectsDDLInSystemSchema(t *testing.T) {
	c, _ := OpenCatalog(newMemStore())
	for _, source := range []string{
		`CREATE TABLE pg_catalog.fake (id INT)`,
		`CREATE INDEX fake_idx ON pg_catalog.pg_tables (tablename)`,
		`CREATE TABLE information_schema.fake (id INT)`,
	} {
		stmts, err := Parse(source, Postgres)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.ApplyDDL(context.Background(), stmts...); err == nil {
			t.Fatalf("DDL schema sistem diterima: %s", source)
		}
	}
}

func TestCatalog_rollbackAtomikDanStoreFailure(t *testing.T) {
	store := newMemStore()
	c, err := OpenCatalog(store)
	if err != nil {
		t.Fatal(err)
	}
	if v := applySQL(t, c, "CREATE TABLE t1 (id INT)"); v != 1 {
		t.Fatalf("versi = %d", v)
	}
	before := store.snapshot()
	appliesBefore := store.applies

	// Pernyataan kedua gagal: pernyataan pertama dalam batch tidak boleh tersimpan.
	stmts := parseDDL(t, "CREATE TABLE t2 (id INT); CREATE TABLE t3 (id INT, id TEXT)", Postgres)
	if _, err := c.ApplyDDL(context.Background(), stmts...); !errs.Is(err, "IC3001") {
		t.Fatalf("error = %v, mau IC3001", err)
	}
	if c.Version() != 1 || len(c.Tables()) != 1 || store.applies != appliesBefore {
		t.Fatalf("batch gagal meninggalkan perubahan: version=%d tables=%+v applies=%d", c.Version(), c.Tables(), store.applies)
	}
	if !reflect.DeepEqual(store.snapshot(), before) {
		t.Fatal("store berubah setelah batch gagal")
	}

	// Kegagalan store (mis. I/O) tidak mengubah state memori; retry berhasil.
	failErr := errors.New("disk error uji")
	store.failApply = failErr
	if _, err := c.ApplyDDL(context.Background(), parseDDL(t, "CREATE TABLE t2 (id INT)", Postgres)...); !errors.Is(err, failErr) {
		t.Fatalf("error store = %v, mau membungkus %v", err, failErr)
	}
	if c.Version() != 1 {
		t.Fatalf("versi naik setelah store gagal: %d", c.Version())
	}
	if _, ok := c.LookupTable(QualifiedName{"t2"}); ok {
		t.Fatal("tabel t2 ada di memori setelah store gagal")
	}
	store.failApply = nil
	if v := applySQL(t, c, "CREATE TABLE t2 (id INT)"); v != 2 {
		t.Fatalf("versi retry = %d, mau 2", v)
	}
	if !reflect.DeepEqual(store.snapshot()["\x00icoria/sql/catalog"], mustEncode(t, c)) {
		t.Fatal("state store tidak sinkron dengan katalog")
	}

	// Context batal ditolak tanpa mutasi.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.ApplyDDL(ctx, parseDDL(t, "CREATE TABLE t4 (id INT)", Postgres)...); !errors.Is(err, context.Canceled) {
		t.Fatalf("error context = %v", err)
	}
	if c.Version() != 2 {
		t.Fatalf("versi berubah setelah context batal: %d", c.Version())
	}
	if _, err := c.ApplyDDL(context.Background(), &SelectStmt{}); !errs.Is(err, "IC3012") {
		t.Fatalf("non-DDL harus IC3012, dapat %v", err)
	}
	var nilCreate *CreateTableStmt
	var nilDrop *DropTableStmt
	if _, err := c.ApplyDDL(context.Background(), nilCreate, nilDrop); !errs.Is(err, "IC3012") {
		t.Fatalf("DDL nil harus IC3012, dapat %v", err)
	}
	if v, err := c.ApplyDDL(context.Background()); err != nil || v != 2 {
		t.Fatalf("ApplyDDL kosong = %d, %v", v, err)
	}
}

func mustEncode(t *testing.T, c *Catalog) []byte {
	t.Helper()
	c.mu.Lock()
	st := c.state.clone()
	c.mu.Unlock()
	raw, err := encodeCatalog(st)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCatalog_validasiSkema(t *testing.T) {
	cases := []struct {
		name    string
		setup   string
		ddl     string
		code    string
		dialect Dialect
	}{
		{"kolom duplikat", "", "CREATE TABLE t (a INT, a TEXT)", "IC3001", Postgres},
		{"dua primary key", "", "CREATE TABLE t (a INT PRIMARY KEY, b INT PRIMARY KEY)", "IC3001", Postgres},
		{"primary key inline dan tabel", "", "CREATE TABLE t (a INT PRIMARY KEY, b INT, PRIMARY KEY (b))", "IC3001", Postgres},
		{"primary key kolom hilang", "", "CREATE TABLE t (a INT, PRIMARY KEY (b))", "IC3003", Postgres},
		{"unique kolom hilang", "", "CREATE TABLE t (a INT, UNIQUE (b))", "IC3003", Postgres},
		{"primary key kolom ganda", "", "CREATE TABLE t (a INT, PRIMARY KEY (a, a))", "IC3001", Postgres},
		{"primary key nullable", "", "CREATE TABLE t (a INT NULL PRIMARY KEY)", "IC3001", Postgres},
		{"null dan not null", "", "CREATE TABLE t (a INT NULL NOT NULL)", "IC3001", Postgres},
		{"default ganda", "", "CREATE TABLE t (a INT DEFAULT 1 DEFAULT 2)", "IC3001", Postgres},
		{"nama constraint duplikat", "", "CREATE TABLE t (a INT CONSTRAINT c UNIQUE, b INT CONSTRAINT c CHECK (b > 0))", "IC3001", Postgres},
		{"fk kolom lokal hilang", "", "CREATE TABLE u (id INT PRIMARY KEY); CREATE TABLE t (a INT, FOREIGN KEY (b) REFERENCES u (id))", "IC3003", Postgres},
		{"fk tabel referensi hilang", "", "CREATE TABLE t (a INT, FOREIGN KEY (a) REFERENCES tidak_ada (id))", "IC3002", Postgres},
		{"fk referensi non-unik", "", "CREATE TABLE u (id INT, x INT); CREATE TABLE t (a INT, FOREIGN KEY (a) REFERENCES u (x))", "IC3001", Postgres},
		{"fk kolom referensi hilang", "", "CREATE TABLE u (id INT PRIMARY KEY); CREATE TABLE t (a INT, FOREIGN KEY (a) REFERENCES u (tidak_ada))", "IC3003", Postgres},
		{"inline references tanpa pk", "", "CREATE TABLE u (id INT); CREATE TABLE t (a INT REFERENCES u)", "IC3001", Postgres},
		{"inline references non-unik", "", "CREATE TABLE u (id INT, x INT); CREATE TABLE t (a INT REFERENCES u (x))", "IC3001", Postgres},
		{"drop direferensikan", "CREATE TABLE u (id INT PRIMARY KEY); CREATE TABLE t (a INT REFERENCES u (id))", "DROP TABLE u", "IC3006", Postgres},
		{"tabel sudah ada", "CREATE TABLE t (a INT)", "CREATE TABLE t (a INT)", "IC3004", Postgres},
		{"tabel tidak ada", "", "DROP TABLE t", "IC3002", Postgres},
		{"tipe belum didukung", "", "CREATE TABLE t (a JSON)", "IC3012", Postgres},
		{"argumen tipe tidak valid", "", "CREATE TABLE t (a VARCHAR(0))", "IC3001", Postgres},
		{"dialek mysql", "", "CREATE TABLE `t` (`id` INT PRIMARY KEY)", "", MySQL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := OpenCatalog(newMemStore())
			if err != nil {
				t.Fatal(err)
			}
			if tc.setup != "" {
				applySQL(t, c, tc.setup)
			}
			beforeVersion := c.Version()
			beforeTables := c.Tables()
			stmts := parseDDL(t, tc.ddl, tc.dialect)
			if tc.code == "" {
				if _, err := c.ApplyDDL(context.Background(), stmts...); err != nil {
					t.Fatalf("ApplyDDL(%q) error: %v", tc.ddl, err)
				}
				return
			}
			if _, err := c.ApplyDDL(context.Background(), stmts...); !errs.Is(err, tc.code) {
				t.Fatalf("error = %v, mau kode %s", err, tc.code)
			}
			if c.Version() != beforeVersion || !reflect.DeepEqual(c.Tables(), beforeTables) {
				t.Fatal("DDL gagal mengubah katalog")
			}
		})
	}
}

func TestCatalog_konkurenDDLBerurutan(t *testing.T) {
	c, err := OpenCatalog(newMemStore())
	if err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wg sync.WaitGroup
	versions := make(chan uint64, n)
	errsCh := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			stmts, err := Parse(fmt.Sprintf("CREATE TABLE t%d (id INT PRIMARY KEY)", i), Postgres)
			if err != nil {
				errsCh <- err
				return
			}
			v, err := c.ApplyDDL(context.Background(), stmts...)
			if err != nil {
				errsCh <- err
				return
			}
			versions <- v
		}(i)
	}
	wg.Wait()
	close(versions)
	close(errsCh)
	for err := range errsCh {
		t.Fatal(err)
	}
	seen := make(map[uint64]bool, n)
	for v := range versions {
		if seen[v] {
			t.Fatalf("versi %d duplikat", v)
		}
		seen[v] = true
	}
	if c.Version() != n || len(c.Tables()) != n {
		t.Fatalf("version=%d tables=%d, mau %d", c.Version(), len(c.Tables()), n)
	}
}

func TestKVStore_integrasiPersistensi(t *testing.T) {
	fs := vfs.NewMem()
	open := func() (*kv.DB, *Catalog) {
		db, err := kv.Open("data", &kv.Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true})
		if err != nil {
			t.Fatal(err)
		}
		c, err := OpenCatalog(&KVStore{DB: db})
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		return db, c
	}
	db, c := open()
	if v := applySQL(t, c, "CREATE TABLE pengguna (id BIGINT PRIMARY KEY, nama TEXT NOT NULL)"); v != 1 {
		t.Fatalf("versi = %d", v)
	}
	if err := db.Put([]byte("user:1"), []byte("ani")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, c = open()
	defer func() { _ = db.Close() }()
	if c.Version() != 1 {
		t.Fatalf("versi setelah reopen = %d", c.Version())
	}
	tbl, ok := c.LookupTable(QualifiedName{"pengguna"})
	if !ok || tbl.Name[0] != DefaultSchema || len(tbl.Columns) != 2 || tbl.Columns[1].NotNull != true {
		t.Fatalf("tabel setelah reopen = %+v, %v", tbl, ok)
	}
	v, err := db.Get([]byte("user:1"))
	if err != nil || string(v) != "ani" {
		t.Fatalf("kunci pengguna = %q, %v", v, err)
	}
	if v, err := db.Get(CatalogKey()); err != nil || len(v) == 0 {
		t.Fatalf("nilai katalog mentah = %d byte, %v", len(v), err)
	}
}

func TestCatalog_openKatalogNil(t *testing.T) {
	if _, err := OpenCatalog(nil); !errs.Is(err, "IC2004") {
		t.Fatalf("OpenCatalog(nil) error = %v, mau IC2004", err)
	}
}

func TestCatalog_imutabilitasSalinan(t *testing.T) {
	c, err := OpenCatalog(newMemStore())
	if err != nil {
		t.Fatal(err)
	}
	applySQL(t, c, "CREATE TABLE u (id INT PRIMARY KEY, nama TEXT UNIQUE, CHECK (id > 0)); CREATE TABLE t (x INT REFERENCES u (id))")
	want := c.Tables()
	got := c.Tables()
	got[0].ForeignKeys[0].Columns[0] = "rusak"
	got[0].ForeignKeys[0].RefColumns[0] = "rusak"
	got[1].Name[0] = "rusak"
	got[1].Columns[0].Name = "rusak"
	got[1].Columns[0].Type.Args = append(got[1].Columns[0].Type.Args, 99)
	got[1].PrimaryKey.Columns[0] = "rusak"
	got[1].Uniques[0].Columns[0] = "rusak"
	got[1].Checks[0].Expr = "rusak"
	got[1].Indexes = append(got[1].Indexes, Index{ID: 1, Name: "rusak", Columns: []string{"rusak"}})
	byID, ok := c.TableByID(want[1].ID)
	if !ok {
		t.Fatalf("TableByID(%d) tidak ditemukan", want[1].ID)
	}
	byID.Columns[0].Name = "rusak"
	byName, ok := c.LookupTable(QualifiedName{"u"})
	if !ok {
		t.Fatal("LookupTable(u) tidak ditemukan")
	}
	byName.Name[1] = "rusak"
	if diff := c.Tables(); !reflect.DeepEqual(diff, want) {
		t.Fatalf("katalog internal berubah lewat salinan:\ngot  %+v\nwant %+v", diff, want)
	}
}
