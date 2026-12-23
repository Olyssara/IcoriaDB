package sql

import (
	"context"
	"encoding/binary"
	"math"
	"sync"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// Ruang kunci SQL di KV:
//
//	0x00          kunci sistem (katalog, penghitung rowid)
//	0x01          baris tabel
//	0x02          entri indeks sekunder
//
// Prefix 0x00 dicadangkan untuk sistem; data pengguna selalu diawali 0x01
// atau 0x02 sehingga tidak dapat bertabrakan dengan katalog.
const (
	keyPrefixRow   byte = 0x01
	keyPrefixIndex byte = 0x02
)

// indexEntryFormatVersion byte versi payload entri indeks. Engine KV
// memperlakukan nilai kosong sebagai tombstone, sehingga entri indeks
// wajib memiliki payload minimal satu byte.
const indexEntryFormatVersion byte = 1

// LocatorKind asal locator baris pada kunci.
type LocatorKind uint8

const (
	// LocatorPrimaryKey locator berupa tuple primary key ter-encode.
	LocatorPrimaryKey LocatorKind = 0x01
	// LocatorRowID locator berupa hidden rowid 64-bit.
	LocatorRowID LocatorKind = 0x02
)

// RowLocator menunjuk satu baris di dalam tabel.
type RowLocator struct {
	Kind     LocatorKind
	RowID    uint64
	KeyTuple []byte // terisi untuk LocatorPrimaryKey
}

func validateLocator(loc RowLocator) error {
	switch loc.Kind {
	case LocatorPrimaryKey:
		if len(loc.KeyTuple) == 0 {
			return errs.New("IC3001", "locator primary key kosong", nil)
		}
		if loc.RowID != 0 {
			return errs.New("IC3001", "locator primary key tidak boleh memuat rowid", nil)
		}
	case LocatorRowID:
		if loc.RowID == 0 {
			return errs.New("IC3001", "rowid nol tidak valid", nil)
		}
		if len(loc.KeyTuple) != 0 {
			return errs.New("IC3001", "locator rowid tidak boleh memuat key tuple", nil)
		}
	default:
		return errs.New("IC3001", "jenis locator baris tidak dikenal", nil)
	}
	return nil
}

// EncodeTablePrefix mengembalikan prefix kunci seluruh baris satu tabel.
func EncodeTablePrefix(tableID uint64) ([]byte, error) {
	if tableID == 0 {
		return nil, errs.New("IC3001", "ID tabel nol", nil)
	}
	out := make([]byte, 1+8)
	out[0] = keyPrefixRow
	binary.BigEndian.PutUint64(out[1:], tableID)
	return out, nil
}

// EncodeIndexPrefix mengembalikan prefix kunci seluruh entri satu indeks.
func EncodeIndexPrefix(indexID uint64) ([]byte, error) {
	if indexID == 0 {
		return nil, errs.New("IC3001", "ID indeks nol", nil)
	}
	out := make([]byte, 1+8)
	out[0] = keyPrefixIndex
	binary.BigEndian.PutUint64(out[1:], indexID)
	return out, nil
}

// PrefixEnd mengembalikan batas atas setengah-terbuka untuk prefix:
// kunci dengan awalan prefix berada di [prefix, PrefixEnd(prefix)).
// Mengembalikan nil bila prefix seluruhnya 0xFF (tanpa batas atas).
func PrefixEnd(prefix []byte) []byte {
	out := append([]byte(nil), prefix...)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i] != 0xFF {
			out[i]++
			return out[:i+1]
		}
	}
	return nil
}

// RowKeyFor menyusun kunci KV untuk satu baris.
func RowKeyFor(tableID uint64, loc RowLocator) ([]byte, error) {
	prefix, err := EncodeTablePrefix(tableID)
	if err != nil {
		return nil, err
	}
	if err := validateLocator(loc); err != nil {
		return nil, err
	}
	key := make([]byte, 0, len(prefix)+1+len(loc.KeyTuple))
	key = append(key, prefix...)
	key = append(key, byte(loc.Kind))
	switch loc.Kind {
	case LocatorPrimaryKey:
		key = append(key, loc.KeyTuple...)
	case LocatorRowID:
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], loc.RowID)
		key = append(key, b[:]...)
	}
	return key, nil
}

// ParseRowKey memisahkan kunci baris menjadi ID tabel dan locator.
func ParseRowKey(key []byte) (uint64, RowLocator, error) {
	if len(key) < 1+8+1 || key[0] != keyPrefixRow {
		return 0, RowLocator{}, errs.New("IC1003", "kunci baris tidak valid", nil)
	}
	tableID := binary.BigEndian.Uint64(key[1:9])
	if tableID == 0 {
		return 0, RowLocator{}, errs.New("IC1003", "ID tabel kunci baris nol", nil)
	}
	kind := LocatorKind(key[9])
	rest := key[10:]
	switch kind {
	case LocatorPrimaryKey:
		if len(rest) == 0 {
			return 0, RowLocator{}, errs.New("IC1003", "locator primary key kosong", nil)
		}
		return tableID, RowLocator{Kind: LocatorPrimaryKey, KeyTuple: append([]byte(nil), rest...)}, nil
	case LocatorRowID:
		if len(rest) != 8 {
			return 0, RowLocator{}, errs.New("IC1003", "panjang locator rowid tidak valid", nil)
		}
		rowID := binary.BigEndian.Uint64(rest)
		if rowID == 0 {
			return 0, RowLocator{}, errs.New("IC1003", "rowid kunci baris nol", nil)
		}
		return tableID, RowLocator{Kind: LocatorRowID, RowID: rowID}, nil
	default:
		return 0, RowLocator{}, errs.New("IC1003", "jenis locator kunci baris tidak dikenal", nil)
	}
}

// MakeRowIDLocator membuat locator rowid tersembunyi.
func MakeRowIDLocator(rowID uint64) (RowLocator, error) {
	loc := RowLocator{Kind: LocatorRowID, RowID: rowID}
	if err := validateLocator(loc); err != nil {
		return RowLocator{}, err
	}
	return loc, nil
}

// MakePrimaryKeyLocator membentuk locator primary key dari nilai baris.
func MakePrimaryKeyLocator(table Table, row []Value) (RowLocator, error) {
	if table.PrimaryKey == nil || len(table.PrimaryKey.Columns) == 0 {
		return RowLocator{}, errs.New("IC3012", "tabel tidak memiliki primary key", nil)
	}
	if len(row) != len(table.Columns) {
		return RowLocator{}, errs.New("IC3010", "jumlah nilai tidak sama dengan kolom tabel", nil)
	}
	idx := make(map[string]int, len(table.Columns))
	for i, c := range table.Columns {
		idx[c.Name] = i
	}
	pkCols := make([]Column, 0, len(table.PrimaryKey.Columns))
	pkVals := make([]Value, 0, len(table.PrimaryKey.Columns))
	for _, name := range table.PrimaryKey.Columns {
		i, ok := idx[name]
		if !ok {
			return RowLocator{}, errs.New("IC3003", "kolom primary key "+name+" tidak ada", nil)
		}
		if row[i].Kind == ValueNull {
			return RowLocator{}, errs.New("IC3007", "kolom primary key "+name+" tidak boleh NULL", nil)
		}
		pkCols = append(pkCols, table.Columns[i])
		pkVals = append(pkVals, row[i])
	}
	tuple, err := EncodeKeyTuple(pkCols, pkVals)
	if err != nil {
		return RowLocator{}, err
	}
	loc := RowLocator{Kind: LocatorPrimaryKey, KeyTuple: tuple}
	if err := validateLocator(loc); err != nil {
		return RowLocator{}, err
	}
	return loc, nil
}

// RowLocatorForRow memilih locator primary key bila tabel ber-PK, atau
// hidden rowid bila tidak. rowID diabaikan untuk tabel ber-PK.
func RowLocatorForRow(table Table, row []Value, rowID uint64) (RowLocator, error) {
	if table.PrimaryKey != nil {
		return MakePrimaryKeyLocator(table, row)
	}
	return MakeRowIDLocator(rowID)
}

// IndexKey menyusun kunci entri indeks: prefix indeks, tuple nilai kolom
// indeks, lalu locator baris.
func IndexKey(indexID uint64, keyTuple []byte, loc RowLocator) ([]byte, error) {
	prefix, err := EncodeIndexPrefix(indexID)
	if err != nil {
		return nil, err
	}
	if len(keyTuple) == 0 {
		return nil, errs.New("IC3001", "key tuple indeks kosong", nil)
	}
	if err := validateLocator(loc); err != nil {
		return nil, err
	}
	key := make([]byte, 0, len(prefix)+len(keyTuple)+1+len(loc.KeyTuple)+8)
	key = append(key, prefix...)
	key = append(key, keyTuple...)
	key = append(key, byte(loc.Kind))
	switch loc.Kind {
	case LocatorPrimaryKey:
		key = append(key, loc.KeyTuple...)
	case LocatorRowID:
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], loc.RowID)
		key = append(key, b[:]...)
	}
	return key, nil
}

// IndexEntryKey menyusun kunci entri indeks dari baris lengkap.
func IndexEntryKey(table Table, index Index, row []Value, loc RowLocator) ([]byte, error) {
	if index.ID == 0 {
		return nil, errs.New("IC3001", "ID indeks nol", nil)
	}
	if len(index.Columns) == 0 {
		return nil, errs.New("IC3001", "indeks tanpa kolom", nil)
	}
	if len(row) != len(table.Columns) {
		return nil, errs.New("IC3010", "jumlah nilai tidak sama dengan kolom tabel", nil)
	}
	colIdx := make(map[string]int, len(table.Columns))
	for i, c := range table.Columns {
		colIdx[c.Name] = i
	}
	keyCols := make([]Column, 0, len(index.Columns))
	keyVals := make([]Value, 0, len(index.Columns))
	seen := make(map[string]struct{}, len(index.Columns))
	for _, name := range index.Columns {
		if _, dup := seen[name]; dup {
			return nil, errs.New("IC3001", "kolom indeks duplikat: "+name, nil)
		}
		seen[name] = struct{}{}
		i, ok := colIdx[name]
		if !ok {
			return nil, errs.New("IC3003", "kolom indeks "+name+" tidak ada", nil)
		}
		keyCols = append(keyCols, table.Columns[i])
		keyVals = append(keyVals, row[i])
	}
	tuple, err := EncodeKeyTuple(keyCols, keyVals)
	if err != nil {
		return nil, err
	}
	return IndexKey(index.ID, tuple, loc)
}

// ParseIndexEntryKey men-decode kunci entri indeks menjadi nilai kolom
// indeks dan locator baris.
func ParseIndexEntryKey(table Table, index Index, key []byte) ([]Value, RowLocator, error) {
	if len(key) < 1+8 || key[0] != keyPrefixIndex {
		return nil, RowLocator{}, errs.New("IC1003", "kunci indeks tidak valid", nil)
	}
	if binary.BigEndian.Uint64(key[1:9]) != index.ID || index.ID == 0 {
		return nil, RowLocator{}, errs.New("IC1003", "ID indeks kunci tidak cocok", nil)
	}
	colIdx := make(map[string]int, len(table.Columns))
	for i, c := range table.Columns {
		colIdx[c.Name] = i
	}
	keyCols := make([]Column, 0, len(index.Columns))
	for _, name := range index.Columns {
		i, ok := colIdx[name]
		if !ok {
			return nil, RowLocator{}, errs.New("IC3003", "kolom indeks "+name+" tidak ada", nil)
		}
		keyCols = append(keyCols, table.Columns[i])
	}
	vals, rest, err := DecodeKeyTuple(keyCols, key[9:])
	if err != nil {
		return nil, RowLocator{}, err
	}
	if len(rest) < 1 {
		return nil, RowLocator{}, errs.New("IC1003", "locator entri indeks hilang", nil)
	}
	kind := LocatorKind(rest[0])
	rest = rest[1:]
	var loc RowLocator
	switch kind {
	case LocatorPrimaryKey:
		if table.PrimaryKey == nil || len(table.PrimaryKey.Columns) == 0 {
			return nil, RowLocator{}, errs.New("IC1003", "locator primary key pada tabel tanpa PK", nil)
		}
		if len(rest) == 0 {
			return nil, RowLocator{}, errs.New("IC1003", "locator primary key entri indeks kosong", nil)
		}
		pkCols, err := primaryKeyColumns(table)
		if err != nil {
			return nil, RowLocator{}, err
		}
		if _, sisa, err := DecodeKeyTuple(pkCols, rest); err != nil {
			return nil, RowLocator{}, err
		} else if len(sisa) != 0 {
			return nil, RowLocator{}, errs.New("IC1003", "byte sisa locator primary key entri indeks", nil)
		}
		loc = RowLocator{Kind: LocatorPrimaryKey, KeyTuple: append([]byte(nil), rest...)}
	case LocatorRowID:
		if table.PrimaryKey != nil {
			return nil, RowLocator{}, errs.New("IC1003", "locator rowid pada tabel ber-PK", nil)
		}
		if len(rest) != 8 {
			return nil, RowLocator{}, errs.New("IC1003", "panjang locator rowid entri indeks tidak valid", nil)
		}
		id := binary.BigEndian.Uint64(rest)
		if id == 0 {
			return nil, RowLocator{}, errs.New("IC1003", "rowid entri indeks nol", nil)
		}
		loc = RowLocator{Kind: LocatorRowID, RowID: id}
	default:
		return nil, RowLocator{}, errs.New("IC1003", "jenis locator entri indeks tidak dikenal", nil)
	}
	if err := validateLocator(loc); err != nil {
		return nil, RowLocator{}, errs.New("IC1003", "locator entri indeks tidak valid", err)
	}
	return vals, loc, nil
}

func primaryKeyColumns(table Table) ([]Column, error) {
	if table.PrimaryKey == nil || len(table.PrimaryKey.Columns) == 0 {
		return nil, errs.New("IC3012", "tabel tidak memiliki primary key", nil)
	}
	colIdx := make(map[string]int, len(table.Columns))
	for i, c := range table.Columns {
		colIdx[c.Name] = i
	}
	cols := make([]Column, 0, len(table.PrimaryKey.Columns))
	for _, name := range table.PrimaryKey.Columns {
		i, ok := colIdx[name]
		if !ok {
			return nil, errs.New("IC3003", "kolom primary key "+name+" tidak ada", nil)
		}
		cols = append(cols, table.Columns[i])
	}
	return cols, nil
}

// ParseRowKeyForTable memvalidasi kunci baris terhadap skema tabel,
// termasuk tuple primary key penuh atau rowid sesuai jenis tabel.
func ParseRowKeyForTable(table Table, key []byte) (RowLocator, error) {
	tableID, loc, err := ParseRowKey(key)
	if err != nil {
		return RowLocator{}, err
	}
	if tableID != table.ID {
		return RowLocator{}, errs.New("IC1003", "ID tabel kunci baris tidak cocok", nil)
	}
	if table.PrimaryKey != nil {
		if loc.Kind != LocatorPrimaryKey {
			return RowLocator{}, errs.New("IC1003", "tabel ber-PK memakai locator rowid", nil)
		}
		pkCols, err := primaryKeyColumns(table)
		if err != nil {
			return RowLocator{}, err
		}
		if _, rest, err := DecodeKeyTuple(pkCols, loc.KeyTuple); err != nil {
			return RowLocator{}, err
		} else if len(rest) != 0 {
			return RowLocator{}, errs.New("IC1003", "byte sisa tuple primary key", nil)
		}
	} else if loc.Kind != LocatorRowID {
		return RowLocator{}, errs.New("IC1003", "tabel tanpa PK memakai locator primary key", nil)
	}
	return loc, nil
}

// rowIDKeyPrefix kunci sistem penghitung hidden rowid per tabel.
var rowIDKeyPrefix = [...]byte{0x00, 'i', 'c', 'o', 'r', 'i', 'a', '/', 's', 'q', 'l', '/', 'r', 'o', 'w', 'i', 'd', '/'}

// RowIDKey mengembalikan kunci penghitung rowid untuk tabel.
func RowIDKey(tableID uint64) []byte {
	out := make([]byte, 0, len(rowIDKeyPrefix)+8)
	out = append(out, rowIDKeyPrefix[:]...)
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], tableID)
	return append(out, b[:]...)
}

// KVMap memetakan baris dan entri indeks SQL ke operasi KV, termasuk
// alokasi hidden rowid yang dipersistensikan di kunci sistem.
type KVMap struct {
	store Store
	mu    sync.Mutex
}

// NewKVMap membuat pemetaan di atas Store.
func NewKVMap(store Store) (*KVMap, error) {
	if store == nil {
		return nil, errs.New("IC2004", "Store pemetaan nil", nil)
	}
	return &KVMap{store: store}, nil
}

// AllocateRowID mengalokasikan rowid monoton untuk tabel tanpa primary
// key. Alokasi disimpan durabel sebelum dikembalikan; kegagalan setelah
// alokasi hanya meninggalkan celah, tidak pernah memakai ulang ID.
func (m *KVMap) AllocateRowID(ctx context.Context, tableID uint64) (uint64, error) {
	if tableID == 0 {
		return 0, errs.New("IC3001", "ID tabel nol", nil)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	key := RowIDKey(tableID)
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, found, err := m.store.Get(key)
	if err != nil {
		return 0, err
	}
	var last uint64
	if found {
		if len(raw) != 8 {
			return 0, errs.New("IC1003", "penghitung rowid korup", nil)
		}
		last = binary.BigEndian.Uint64(raw)
	}
	if last == math.MaxUint64 {
		return 0, errs.New("IC3011", "rowid tabel habis", nil)
	}
	next := last + 1
	val := make([]byte, 8)
	binary.BigEndian.PutUint64(val, next)
	if err := m.store.Apply(ctx, []KeyValue{{Key: key, Value: val}}, nil); err != nil {
		return 0, err
	}
	return next, nil
}

// PutRow menulis payload baris ter-encode ke kunci baris.
func (m *KVMap) PutRow(ctx context.Context, table Table, loc RowLocator, row []Value) error {
	key, err := RowKeyFor(table.ID, loc)
	if err != nil {
		return err
	}
	payload, err := EncodeRow(table.Columns, row)
	if err != nil {
		return err
	}
	return m.store.Apply(ctx, []KeyValue{{Key: key, Value: payload}}, nil)
}

// GetRow membaca dan men-decode baris pada locator.
func (m *KVMap) GetRow(ctx context.Context, table Table, loc RowLocator) ([]Value, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	key, err := RowKeyFor(table.ID, loc)
	if err != nil {
		return nil, false, err
	}
	raw, found, err := m.store.Get(key)
	if err != nil {
		return nil, false, err
	}
	if !found {
		return nil, false, nil
	}
	row, err := DecodeRow(table.Columns, raw)
	if err != nil {
		return nil, false, err
	}
	return row, true, nil
}

// DeleteRow menghapus kunci baris pada locator.
func (m *KVMap) DeleteRow(ctx context.Context, table Table, loc RowLocator) error {
	key, err := RowKeyFor(table.ID, loc)
	if err != nil {
		return err
	}
	return m.store.Apply(ctx, nil, [][]byte{key})
}

// PutIndexEntry menulis entri indeks sekunder untuk satu baris.
func (m *KVMap) PutIndexEntry(ctx context.Context, table Table, index Index, row []Value, loc RowLocator) error {
	key, err := IndexEntryKey(table, index, row, loc)
	if err != nil {
		return err
	}
	return m.store.Apply(ctx, []KeyValue{{Key: key, Value: []byte{indexEntryFormatVersion}}}, nil)
}

// DeleteIndexEntry menghapus entri indeks sekunder untuk satu baris.
func (m *KVMap) DeleteIndexEntry(ctx context.Context, table Table, index Index, row []Value, loc RowLocator) error {
	key, err := IndexEntryKey(table, index, row, loc)
	if err != nil {
		return err
	}
	return m.store.Apply(ctx, nil, [][]byte{key})
}
