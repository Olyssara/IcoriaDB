package sql

import (
	"bytes"
	"context"
	"reflect"
	"sort"
	"sync"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/kv"
)

func TestMapping_keyBarisDanPrefix(t *testing.T) {
	table := storageTestTable()
	row := sampleStorageRow()
	loc, err := MakePrimaryKeyLocator(table, row)
	if err != nil {
		t.Fatal(err)
	}
	if loc.Kind != LocatorPrimaryKey || len(loc.KeyTuple) == 0 || loc.RowID != 0 {
		t.Fatalf("locator PK = %+v", loc)
	}
	key, err := RowKeyFor(table.ID, loc)
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := EncodeTablePrefix(table.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(key, prefix) {
		t.Fatalf("kunci baris %x tidak berawalan %x", key, prefix)
	}
	gotID, gotLoc, err := ParseRowKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if gotID != table.ID || !reflect.DeepEqual(gotLoc, loc) {
		t.Fatalf("ParseRowKey = %d %+v, mau %d %+v", gotID, gotLoc, table.ID, loc)
	}
	for n := 0; n < len(key); n++ {
		if _, _, err := ParseRowKey(key[:n]); n < 10 && err == nil {
			t.Fatalf("kunci baris terpotong %d byte diterima", n)
		}
		if _, err := ParseRowKeyForTable(table, key[:n]); err == nil {
			t.Fatalf("kunci baris terpotong %d byte diterima parser tabel", n)
		}
	}

	rowIDLoc, err := MakeRowIDLocator(99)
	if err != nil {
		t.Fatal(err)
	}
	ridKey, err := RowKeyFor(table.ID, rowIDLoc)
	if err != nil {
		t.Fatal(err)
	}
	gotID, gotLoc, err = ParseRowKey(ridKey)
	if err != nil {
		t.Fatal(err)
	}
	if gotID != table.ID || gotLoc.Kind != LocatorRowID || gotLoc.RowID != 99 || len(gotLoc.KeyTuple) != 0 {
		t.Fatalf("ParseRowKey rowid = %d %+v", gotID, gotLoc)
	}

	// Locator dipilih sesuai ada/tidaknya PK.
	noPK := table
	noPK.PrimaryKey = nil
	if _, err := RowLocatorForRow(noPK, row, 0); !errs.Is(err, "IC3001") {
		t.Fatalf("rowid nol error = %v", err)
	}
	got, err := RowLocatorForRow(noPK, row, 5)
	if err != nil || got.Kind != LocatorRowID || got.RowID != 5 {
		t.Fatalf("locator tanpa PK = %+v, %v", got, err)
	}
	if _, err := ParseRowKeyForTable(table, ridKey); err == nil {
		t.Fatal("kunci rowid pada tabel ber-PK seharusnya ditolak")
	}
	if _, err := ParseRowKeyForTable(noPK, key); err == nil {
		t.Fatal("kunci PK pada tabel tanpa PK seharusnya ditolak")
	}
	if got, err := ParseRowKeyForTable(table, key); err != nil || !reflect.DeepEqual(got, loc) {
		t.Fatalf("ParseRowKeyForTable = %+v, %v", got, err)
	}

	badRow := append([]Value(nil), row...)
	badRow[0] = NullValue()
	if _, err := MakePrimaryKeyLocator(table, badRow); !errs.Is(err, "IC3007") {
		t.Fatalf("PK NULL error = %v, mau IC3007", err)
	}

	badKeys := [][]byte{
		nil,
		{0x00, 0, 0, 0, 0, 0, 0, 0, 1, 1, 1},
		{keyPrefixRow, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1},
		{keyPrefixRow, 0, 0, 0, 0, 0, 0, 0, 1, 9, 1},
		{keyPrefixRow, 0, 0, 0, 0, 0, 0, 0, 1, byte(LocatorPrimaryKey)},
		{keyPrefixRow, 0, 0, 0, 0, 0, 0, 0, 1, byte(LocatorRowID), 0, 0, 0, 0, 0, 0, 0, 0},
		append(append([]byte(nil), ridKey...), 0),
	}
	for i, bk := range badKeys {
		if _, _, err := ParseRowKey(bk); err == nil {
			t.Fatalf("kunci rusak #%d diterima: %x", i, bk)
		}
	}
	if _, err := EncodeTablePrefix(0); err == nil {
		t.Fatal("prefix tabel nol seharusnya ditolak")
	}
	if _, err := RowKeyFor(0, loc); err == nil {
		t.Fatal("ID tabel nol seharusnya ditolak")
	}
	if _, err := RowKeyFor(table.ID, RowLocator{Kind: LocatorRowID}); err == nil {
		t.Fatal("rowid nol seharusnya ditolak")
	}
}

func TestMapping_prefixEnd(t *testing.T) {
	cases := []struct {
		prefix []byte
		want   []byte
	}{
		{[]byte{0x01}, []byte{0x02}},
		{[]byte{0x01, 0x02}, []byte{0x01, 0x03}},
		{[]byte{0x01, 0xFF}, []byte{0x02}},
		{[]byte{0xFF, 0xFF}, nil},
		{nil, nil},
	}
	for _, tc := range cases {
		got := PrefixEnd(tc.prefix)
		if !bytes.Equal(got, tc.want) {
			t.Fatalf("PrefixEnd(%x) = %x, mau %x", tc.prefix, got, tc.want)
		}
		// Prefix tidak boleh berubah.
		_ = append(tc.prefix, 0)
	}
	p := []byte{0x01, 0x02}
	_ = PrefixEnd(p)
	if !bytes.Equal(p, []byte{0x01, 0x02}) {
		t.Fatalf("PrefixEnd memutasi input: %x", p)
	}
}

func TestMapping_indexKeyRoundtrip(t *testing.T) {
	table := storageTestTable()
	row := sampleStorageRow()
	loc, err := MakePrimaryKeyLocator(table, row)
	if err != nil {
		t.Fatal(err)
	}
	idx := Index{ID: 9, Name: "idx_nama_flag", Columns: []string{"nama", "flag"}}
	key, err := IndexEntryKey(table, idx, row, loc)
	if err != nil {
		t.Fatal(err)
	}
	prefix, _ := EncodeIndexPrefix(idx.ID)
	if !bytes.HasPrefix(key, prefix) {
		t.Fatalf("kunci indeks %x tidak berawalan %x", key, prefix)
	}
	vals, gotLoc, err := ParseIndexEntryKey(table, idx, key)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(vals, []Value{NewTextValue("halo"), NewBoolValue(true)}) {
		t.Fatalf("nilai indeks = %+v", vals)
	}
	if !reflect.DeepEqual(gotLoc, loc) {
		t.Fatalf("locator indeks = %+v, mau %+v", gotLoc, loc)
	}
	for n := 0; n < len(key); n++ {
		if _, _, err := ParseIndexEntryKey(table, idx, key[:n]); err == nil {
			t.Fatalf("kunci indeks terpotong %d byte diterima", n)
		}
	}

	// Tabel tanpa PK memakai locator rowid.
	noPK := Table{
		ID:      8,
		Name:    QualifiedName{"public", "tanpa_pk"},
		Columns: []Column{{Name: "n", Type: TypeName{Name: "INT"}}, {Name: "kelas", Type: TypeName{Name: "TEXT"}}},
	}
	row2 := []Value{NewIntValue(10), NewTextValue("a")}
	loc2, _ := MakeRowIDLocator(77)
	idx2 := Index{ID: 10, Name: "idx_n", Columns: []string{"n"}}
	key2, err := IndexEntryKey(noPK, idx2, row2, loc2)
	if err != nil {
		t.Fatal(err)
	}
	vals2, gotLoc2, err := ParseIndexEntryKey(noPK, idx2, key2)
	if err != nil {
		t.Fatal(err)
	}
	if len(vals2) != 1 || vals2[0].Int != 10 || gotLoc2.Kind != LocatorRowID || gotLoc2.RowID != 77 {
		t.Fatalf("parse indeks rowid = %+v %+v", vals2, gotLoc2)
	}

	// Indeks yang sama dengan PK berbeda harus terurut berdasarkan locator.
	idxOne := Index{ID: 11, Name: "idx_kelas", Columns: []string{"kelas"}}
	rowA := []Value{NewIntValue(1), NewTextValue("x")}
	locA, _ := MakeRowIDLocator(1)
	rowB := []Value{NewIntValue(2), NewTextValue("x")}
	locB, _ := MakeRowIDLocator(2)
	kA, err := IndexEntryKey(noPK, idxOne, rowA, locA)
	if err != nil {
		t.Fatal(err)
	}
	kB, err := IndexEntryKey(noPK, idxOne, rowB, locB)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Compare(kA, kB) >= 0 {
		t.Fatalf("entri indeks dengan nilai sama tidak terurut locator: %x >= %x", kA, kB)
	}

	// Validasi input.
	if _, err := IndexEntryKey(table, Index{Name: "tanpa_id", Columns: []string{"nama"}}, row, loc); err == nil {
		t.Fatal("indeks tanpa ID seharusnya ditolak")
	}
	if _, err := IndexEntryKey(table, Index{ID: 1}, row, loc); err == nil {
		t.Fatal("indeks tanpa kolom seharusnya ditolak")
	}
	if _, err := IndexEntryKey(table, Index{ID: 1, Columns: []string{"tidak_ada"}}, row, loc); !errs.Is(err, "IC3003") {
		t.Fatalf("kolom indeks hilang error = %v", err)
	}
	if _, err := IndexEntryKey(table, Index{ID: 1, Columns: []string{"nama", "nama"}}, row, loc); err == nil {
		t.Fatal("kolom indeks duplikat seharusnya ditolak")
	}
	if _, err := IndexKey(0, []byte{1}, loc); err == nil {
		t.Fatal("ID indeks nol seharusnya ditolak")
	}
	if _, err := IndexKey(1, nil, loc); err == nil {
		t.Fatal("key tuple kosong seharusnya ditolak")
	}
	if _, err := IndexKey(1, []byte{1}, RowLocator{Kind: LocatorRowID}); err == nil {
		t.Fatal("locator rowid nol seharusnya ditolak")
	}
	badPrefix := append([]byte(nil), key...)
	badPrefix[0] = keyPrefixRow
	if _, _, err := ParseIndexEntryKey(table, idx, badPrefix); err == nil {
		t.Fatal("prefix indeks salah seharusnya ditolak")
	}
	badID := append([]byte(nil), key...)
	badID[8] ^= 0xFF
	if _, _, err := ParseIndexEntryKey(table, idx, badID); err == nil {
		t.Fatal("ID indeks salah seharusnya ditolak")
	}
}

func TestKVMap_rowDanIndex(t *testing.T) {
	if _, err := NewKVMap(nil); !errs.Is(err, "IC2004") {
		t.Fatalf("NewKVMap(nil) error = %v", err)
	}
	store := newMemStore()
	m, err := NewKVMap(store)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	table := storageTestTable()
	row := sampleStorageRow()
	loc, err := MakePrimaryKeyLocator(table, row)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.PutRow(ctx, table, loc, row); err != nil {
		t.Fatal(err)
	}
	key, _ := RowKeyFor(table.ID, loc)
	if _, ok := store.snapshot()[string(key)]; !ok {
		t.Fatal("payload baris tidak tersimpan di kv")
	}
	got, found, err := m.GetRow(ctx, table, loc)
	if err != nil || !found {
		t.Fatalf("GetRow found=%v err=%v", found, err)
	}
	for i := range row {
		cmp, err := CompareValues(row[i], got[i])
		if err != nil || cmp != 0 {
			t.Fatalf("baris kolom %d beda: %+v vs %+v", i, row[i], got[i])
		}
	}

	idx := Index{ID: 9, Name: "idx_nama", Columns: []string{"nama"}}
	if err := m.PutIndexEntry(ctx, table, idx, row, loc); err != nil {
		t.Fatal(err)
	}
	ikey, _ := IndexEntryKey(table, idx, row, loc)
	snap := store.snapshot()
	if v, ok := snap[string(ikey)]; !ok || len(v) != 1 || v[0] != indexEntryFormatVersion {
		t.Fatalf("entri indeks = %v, %v", v, ok)
	}
	if err := m.DeleteIndexEntry(ctx, table, idx, row, loc); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.snapshot()[string(ikey)]; ok {
		t.Fatal("entri indeks masih ada setelah dihapus")
	}

	if err := m.DeleteRow(ctx, table, loc); err != nil {
		t.Fatal(err)
	}
	if _, found, err := m.GetRow(ctx, table, loc); err != nil || found {
		t.Fatalf("baris masih ada: found=%v err=%v", found, err)
	}

	// Baris korup di KV ditolak saat dibaca.
	badKey, _ := RowKeyFor(table.ID, loc)
	if err := store.Apply(ctx, []KeyValue{{Key: badKey, Value: []byte{rowFormatVersion}}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.GetRow(ctx, table, loc); !errs.Is(err, "IC1003") {
		t.Fatalf("baris korup error = %v, mau IC1003", err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := m.AllocateRowID(canceled, table.ID); err == nil {
		t.Fatal("AllocateRowID dengan context batal seharusnya gagal")
	}
	if _, _, err := m.GetRow(canceled, table, loc); err == nil {
		t.Fatal("GetRow dengan context batal seharusnya gagal")
	}
	if err := m.PutRow(canceled, table, loc, row); err == nil {
		t.Fatal("PutRow dengan context batal seharusnya gagal")
	}
	if err := m.DeleteRow(canceled, table, loc); err == nil {
		t.Fatal("DeleteRow dengan context batal seharusnya gagal")
	}
}

func TestKVMap_alokasiRowIDKonkurenDanPersisten(t *testing.T) {
	store := newMemStore()
	m, err := NewKVMap(store)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const workers = 8
	const each = 25
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		ids = make([]uint64, 0, workers*each)
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				id, err := m.AllocateRowID(ctx, 5)
				if err != nil {
					t.Errorf("AllocateRowID: %v", err)
					return
				}
				mu.Lock()
				ids = append(ids, id)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(ids) != workers*each {
		t.Fatalf("jumlah ID = %d", len(ids))
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for i, id := range ids {
		if id != uint64(i+1) {
			t.Fatalf("ID ke-%d = %d, mau %d", i, id, i+1)
		}
	}
	if id, err := m.AllocateRowID(ctx, 6); err != nil || id != 1 {
		t.Fatalf("rowid tabel lain = %d, %v; mau 1", id, err)
	}
	m2, err := NewKVMap(store)
	if err != nil {
		t.Fatal(err)
	}
	if id, err := m2.AllocateRowID(ctx, 5); err != nil || id != workers*each+1 {
		t.Fatalf("rowid setelah reopen = %d, %v", id, err)
	}
	if _, err := m.AllocateRowID(ctx, 0); err == nil {
		t.Fatal("ID tabel nol seharusnya ditolak")
	}

	corrupt := newMemStore()
	corrupt.data[string(RowIDKey(1))] = []byte{1, 2}
	mc, _ := NewKVMap(corrupt)
	if _, err := mc.AllocateRowID(ctx, 1); !errs.Is(err, "IC1003") {
		t.Fatalf("penghitung rowid korup error = %v", err)
	}
	maxStore := newMemStore()
	maxStore.data[string(RowIDKey(1))] = []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	mm, _ := NewKVMap(maxStore)
	if _, err := mm.AllocateRowID(ctx, 1); !errs.Is(err, "IC3011") {
		t.Fatalf("rowid habis error = %v", err)
	}
}

func TestKVMap_integrasiKVEmbedded(t *testing.T) {
	fs := vfs.NewMem()
	open := func() (*kv.DB, *KVMap) {
		db, err := kv.Open("data", &kv.Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true})
		if err != nil {
			t.Fatal(err)
		}
		m, err := NewKVMap(&KVStore{DB: db})
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		return db, m
	}
	db, m := open()
	ctx := context.Background()
	table := Table{
		ID:      3,
		Name:    QualifiedName{"public", "log"},
		Columns: []Column{{Name: "pesan", Type: TypeName{Name: "TEXT"}}, {Name: "n", Type: TypeName{Name: "NUMERIC"}}},
	}
	d, _ := ParseDecimal("12.5")
	row := []Value{NewTextValue("halo"), NewNumericValue(d)}
	id, err := m.AllocateRowID(ctx, table.ID)
	if err != nil {
		t.Fatal(err)
	}
	loc, _ := MakeRowIDLocator(id)
	if err := m.PutRow(ctx, table, loc, row); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, m = open()
	defer func() { _ = db.Close() }()
	got, found, err := m.GetRow(ctx, table, loc)
	if err != nil || !found {
		t.Fatalf("GetRow setelah reopen found=%v err=%v", found, err)
	}
	if len(got) != 2 || got[0].Text != "halo" || got[1].Num.String() != "12.5" {
		t.Fatalf("baris setelah reopen = %+v", got)
	}
	if id2, err := m.AllocateRowID(ctx, table.ID); err != nil || id2 != 2 {
		t.Fatalf("rowid setelah reopen = %d, %v", id2, err)
	}
}
