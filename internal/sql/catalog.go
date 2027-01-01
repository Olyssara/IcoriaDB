package sql

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/txn"
)

// Store adalah penyimpanan key-value minimal yang dibutuhkan katalog.
// Implementasi utama untuk engine ada di KVStore (kvstore.go); antarmuka
// ini memungkinkan uji fault injection tanpa bergantung pada engine.
type Store interface {
	// Get mengembalikan nilai untuk key; found=false bila tidak ada.
	Get(key []byte) (value []byte, found bool, err error)
	// Apply menulis puts dan menghapus deletes secara atomik dalam satu
	// transaksi durabel. Semua atau tidak sama sekali.
	Apply(ctx context.Context, puts []KeyValue, deletes [][]byte) error
}

// KeyValue pasangan kunci-nilai untuk Store.Apply.
type KeyValue struct {
	Key   []byte
	Value []byte
}

// catalogKey kunci tunggal tempat seluruh state katalog disimpan.
// Prefix 0x00 dicadangkan untuk kunci sistem IcoriaDB.
var catalogKey = [...]byte{0x00, 'i', 'c', 'o', 'r', 'i', 'a', '/', 's', 'q', 'l', '/', 'c', 'a', 't', 'a', 'l', 'o', 'g'}

// CatalogKey mengembalikan salinan kunci katalog.
func CatalogKey() []byte { return append([]byte(nil), catalogKey[:]...) }

// Nama schema default bila nama tabel tidak memakai kualifikasi.
const DefaultSchema = "public"

// Column definisi kolom di katalog.
type Column struct {
	Name    string
	Type    TypeName
	NotNull bool
	Default string // ekspresi SQL terformat; kosong = tanpa default
}

// KeyConstraint constraint PRIMARY KEY atau UNIQUE.
type KeyConstraint struct {
	Name    string
	Columns []string
}

// CheckConstraint constraint CHECK; Expr adalah ekspresi SQL terformat.
type CheckConstraint struct {
	Name string
	Expr string
}

// ForeignKey constraint FOREIGN KEY/REFERENCES.
type ForeignKey struct {
	Name       string
	Columns    []string
	Ref        QualifiedName
	RefColumns []string
}

// Index definisi indeks (disiapkan untuk pemetaan indeks sekunder).
type Index struct {
	ID      uint64
	Name    string
	Columns []string
	Unique  bool
}

// Table definisi tabel di katalog.
type Table struct {
	ID          uint64
	Name        QualifiedName // selalu [schema, nama]
	Columns     []Column
	PrimaryKey  *KeyConstraint
	Uniques     []KeyConstraint
	Checks      []CheckConstraint
	ForeignKeys []ForeignKey
	Indexes     []Index
}

// Column mencari kolom berdasarkan nama.
func (t Table) Column(name string) (Column, bool) {
	for _, col := range t.Columns {
		if col.Name == name {
			return col, true
		}
	}
	return Column{}, false
}

// Schema mengembalikan nama schema tabel.
func (t Table) Schema() string {
	if len(t.Name) == 0 {
		return ""
	}
	return t.Name[0]
}

// ObjectName mengembalikan nama tabel tanpa schema.
func (t Table) ObjectName() string {
	if len(t.Name) < 2 {
		return ""
	}
	return t.Name[1]
}

type catalogState struct {
	version     uint64
	nextTableID uint64
	nextIndexID uint64
	tables      []Table
}

func newCatalogState() catalogState {
	return catalogState{nextTableID: 1, nextIndexID: 1}
}

func (st catalogState) clone() catalogState {
	out := catalogState{
		version:     st.version,
		nextTableID: st.nextTableID,
		nextIndexID: st.nextIndexID,
		tables:      make([]Table, 0, len(st.tables)),
	}
	for _, t := range st.tables {
		out.tables = append(out.tables, cloneTable(t))
	}
	return out
}

func cloneTable(t Table) Table {
	out := Table{
		ID:      t.ID,
		Name:    append(QualifiedName(nil), t.Name...),
		Columns: make([]Column, 0, len(t.Columns)),
	}
	for _, c := range t.Columns {
		out.Columns = append(out.Columns, Column{
			Name:    c.Name,
			Type:    copyTypeName(c.Type),
			NotNull: c.NotNull,
			Default: c.Default,
		})
	}
	if t.PrimaryKey != nil {
		out.PrimaryKey = &KeyConstraint{
			Name:    t.PrimaryKey.Name,
			Columns: append([]string(nil), t.PrimaryKey.Columns...),
		}
	}
	if n := len(t.Uniques); n > 0 {
		out.Uniques = make([]KeyConstraint, 0, n)
		for _, u := range t.Uniques {
			out.Uniques = append(out.Uniques, KeyConstraint{
				Name:    u.Name,
				Columns: append([]string(nil), u.Columns...),
			})
		}
	}
	if n := len(t.Checks); n > 0 {
		out.Checks = make([]CheckConstraint, 0, n)
		for _, c := range t.Checks {
			out.Checks = append(out.Checks, CheckConstraint{Name: c.Name, Expr: c.Expr})
		}
	}
	if n := len(t.ForeignKeys); n > 0 {
		out.ForeignKeys = make([]ForeignKey, 0, n)
		for _, fk := range t.ForeignKeys {
			out.ForeignKeys = append(out.ForeignKeys, ForeignKey{
				Name:       fk.Name,
				Columns:    append([]string(nil), fk.Columns...),
				Ref:        append(QualifiedName(nil), fk.Ref...),
				RefColumns: append([]string(nil), fk.RefColumns...),
			})
		}
	}
	if n := len(t.Indexes); n > 0 {
		out.Indexes = make([]Index, 0, n)
		for _, idx := range t.Indexes {
			out.Indexes = append(out.Indexes, Index{
				ID:      idx.ID,
				Name:    idx.Name,
				Columns: append([]string(nil), idx.Columns...),
				Unique:  idx.Unique,
			})
		}
	}
	return out
}

func copyTypeName(t TypeName) TypeName {
	return TypeName{Name: t.Name, Args: append([]int(nil), t.Args...)}
}

// Catalog katalog skema berversi. Aman dipanggil lintas goroutine.
type Catalog struct {
	// locks mengelola kunci tabel, baris, penjaga unik, dan katalog SQL.
	// Urutan kunci: LockManager, commits.mu, lalu mu; LockManager tidak
	// pernah ditunggu sambil memegang commits.mu atau mu.
	locks    *txn.LockManager
	commits  *committer
	rowIDs   *rowIDAllocator
	ownerSeq *atomic.Uint64
	mu       sync.Mutex
	store    Store
	state    catalogState
}

// newLockOwner memberi pemilik kunci unik untuk satu pernyataan atau DDL.
func (c *Catalog) newLockOwner() uint64 {
	if c.ownerSeq == nil {
		return 1
	}
	return c.ownerSeq.Add(1)
}

// OpenCatalog memuat katalog dari store (kosong bila belum pernah ditulis).
func OpenCatalog(store Store) (*Catalog, error) {
	if store == nil {
		return nil, errs.New("IC2004", "Store katalog nil", nil)
	}
	c := &Catalog{
		locks:    txn.NewLockManager(),
		commits:  newCommitter(),
		rowIDs:   newRowIDAllocator(store),
		ownerSeq: &atomic.Uint64{},
		store:    store,
		state:    newCatalogState(),
	}
	raw, found, err := store.Get(CatalogKey())
	if err != nil {
		return nil, NormalizeError(fmt.Errorf("sql: baca katalog: %w", err))
	}
	if !found {
		return c, nil
	}
	st, err := decodeCatalog(raw)
	if err != nil {
		return nil, NormalizeError(err)
	}
	c.state = st
	return c, nil
}

// openView membuka TxnStore pada store beserta katalog beku dari titik yang
// sama. DDL memegang mu sejak sebelum batch-nya ditulis sampai state baru
// terpasang, jadi skema dan data tidak mungkin berasal dari sisi DDL yang
// berbeda. State aman dibagi karena DDL mengganti, bukan mengubah, state.
// Katalog beku hanya untuk dibaca.
func (c *Catalog) openView(store Store) (*Catalog, *TxnStore, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	tx, err := openTxnStore(store)
	if err != nil {
		return nil, nil, err
	}
	return &Catalog{
		store:    tx,
		state:    c.state,
		locks:    c.locks,
		commits:  c.commits,
		rowIDs:   c.rowIDs,
		ownerSeq: c.ownerSeq,
	}, tx, nil
}

// Version nomor versi katalog; naik satu setiap transaksi DDL yang
// mengubah skema. 0 untuk katalog kosong.
func (c *Catalog) Version() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state.version
}

// Tables mengembalikan salinan seluruh tabel terurut (schema, nama).
func (c *Catalog) Tables() []Table {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Table, 0, len(c.state.tables))
	for _, t := range c.state.tables {
		out = append(out, cloneTable(t))
	}
	sortTables(out)
	return out
}

// LookupTable mencari tabel dengan nama satu atau dua bagian.
func (c *Catalog) LookupTable(name QualifiedName) (Table, bool) {
	normalized, err := normalizeTableName(name)
	if err != nil {
		return Table{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	idx := findTableIndex(c.state.tables, normalized)
	if idx < 0 {
		return Table{}, false
	}
	return cloneTable(c.state.tables[idx]), true
}

// TableByID mencari tabel berdasarkan ID stabil.
func (c *Catalog) TableByID(id uint64) (Table, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.state.tables {
		if t.ID == id {
			return cloneTable(t), true
		}
	}
	return Table{}, false
}

// ApplyDDL menerapkan satu atau lebih pernyataan DDL secara atomik:
// seluruh pernyataan berhasil dan tersimpan dalam satu batch, atau tidak
// ada perubahan sama sekali (state di memori maupun store).
func (c *Catalog) ApplyDDL(ctx context.Context, stmts ...Statement) (version uint64, err error) {
	defer func() { err = NormalizeError(err) }()
	if len(stmts) == 0 {
		return c.Version(), nil
	}
	if err := ctx.Err(); err != nil {
		return c.Version(), err
	}
	owner := c.newLockOwner()
	if err := c.lockDDL(ctx, owner, stmts); err != nil {
		c.locks.Release(owner)
		return c.Version(), err
	}
	defer c.locks.Release(owner)
	c.commits.mu.Lock()
	defer c.commits.mu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	next := c.state.clone()
	changed := false
	for _, stmt := range stmts {
		ch, err := applyCatalogStatement(&next, stmt)
		if err != nil {
			return c.state.version, err
		}
		if ch {
			changed = true
		}
	}
	if !changed {
		return c.state.version, nil
	}
	if err := ctx.Err(); err != nil {
		return c.state.version, err
	}
	next.version = c.state.version + 1
	sortTables(next.tables)
	puts, deletes, err := collectIndexMaintenance(ctx, c.store, c.state, next)
	if err != nil {
		return c.state.version, err
	}
	data, err := encodeCatalog(next)
	if err != nil {
		return c.state.version, fmt.Errorf("sql: encode katalog: %w", err)
	}
	puts = append([]KeyValue{{Key: CatalogKey(), Value: data}}, puts...)
	if err := c.commits.applyLocked(ctx, c.store, puts, deletes, 0); err != nil {
		return c.state.version, fmt.Errorf("sql: simpan katalog: %w", err)
	}
	c.state = next
	return next.version, nil
}

// applyCatalogStatement menerapkan satu pernyataan DDL ke state katalog
// tanpa menyentuh store. Dipakai bersama oleh DDL autocommit dan DDL
// transaksional agar validasi serta mutasi state tetap identik.
func applyCatalogStatement(next *catalogState, stmt Statement) (bool, error) {
	if systemCatalogDDL(stmt) {
		return false, errs.New("IC3001", "DDL pada schema sistem tidak diizinkan", nil)
	}
	switch s := stmt.(type) {
	case *CreateTableStmt:
		if s == nil {
			return false, errs.New("IC3012", "pernyataan CREATE TABLE nil", nil)
		}
		return applyCreateTable(next, s)
	case *DropTableStmt:
		if s == nil {
			return false, errs.New("IC3012", "pernyataan DROP TABLE nil", nil)
		}
		return applyDropTable(next, s)
	case *CreateIndexStmt:
		if s == nil {
			return false, errs.New("IC3012", "pernyataan CREATE INDEX nil", nil)
		}
		return applyCreateIndex(next, s)
	case *DropIndexStmt:
		if s == nil {
			return false, errs.New("IC3012", "pernyataan DROP INDEX nil", nil)
		}
		return applyDropIndex(next, s)
	default:
		return false, errs.New("IC3012", fmt.Sprintf("pernyataan %T belum didukung sebagai DDL", stmt), nil)
	}
}

func systemCatalogDDL(stmt Statement) bool {
	isSystem := func(name QualifiedName) bool {
		return len(name) == 2 && (strings.EqualFold(name[0], "pg_catalog") || strings.EqualFold(name[0], "information_schema"))
	}
	switch st := stmt.(type) {
	case *CreateTableStmt:
		return st != nil && isSystem(st.Name)
	case *DropTableStmt:
		if st != nil {
			for _, name := range st.Names {
				if isSystem(name) {
					return true
				}
			}
		}
	case *CreateIndexStmt:
		return st != nil && (isSystem(st.Name) || isSystem(st.Table))
	case *DropIndexStmt:
		return st != nil && (isSystem(st.Name) || isSystem(st.Table))
	}
	return false
}

func normalizeTableName(q QualifiedName) (QualifiedName, error) {
	switch len(q) {
	case 1:
		if q[0] == "" {
			return nil, errs.New("IC3001", "nama tabel kosong", nil)
		}
		return QualifiedName{DefaultSchema, q[0]}, nil
	case 2:
		if q[0] == "" || q[1] == "" {
			return nil, errs.New("IC3001", "nama tabel tidak lengkap", nil)
		}
		return QualifiedName{q[0], q[1]}, nil
	default:
		return nil, errs.New("IC3001", "nama tabel maksimal dua bagian (schema.tabel)", nil)
	}
}

func tableKey(q QualifiedName) string {
	return strings.Join(q, "\x00")
}

func findTableIndex(tables []Table, name QualifiedName) int {
	for i := range tables {
		if len(tables[i].Name) == len(name) && tables[i].Name[0] == name[0] && tables[i].Name[1] == name[1] {
			return i
		}
	}
	return -1
}

func sortTables(tables []Table) {
	sort.Slice(tables, func(i, j int) bool {
		if tables[i].Schema() != tables[j].Schema() {
			return tables[i].Schema() < tables[j].Schema()
		}
		return tables[i].ObjectName() < tables[j].ObjectName()
	})
}

func applyCreateTable(st *catalogState, stmt *CreateTableStmt) (bool, error) {
	name, err := normalizeTableName(stmt.Name)
	if err != nil {
		return false, err
	}
	if idx := findTableIndex(st.tables, name); idx >= 0 {
		if stmt.IfNotExists {
			return false, nil
		}
		return false, errs.New("IC3004", "tabel "+strings.Join(name, ".")+" sudah ada", nil)
	}
	if len(stmt.Columns) == 0 {
		return false, errs.New("IC3001", "CREATE TABLE memerlukan setidaknya satu kolom", nil)
	}
	colIndex := make(map[string]struct{}, len(stmt.Columns))
	explicitNull := make(map[string]bool)
	cols := make([]Column, 0, len(stmt.Columns))
	constraintCap := len(stmt.Columns) + len(stmt.Constraints)
	uniques := make([]KeyConstraint, 0, constraintCap)
	checks := make([]CheckConstraint, 0, constraintCap)
	fks := make([]ForeignKey, 0, constraintCap)
	var (
		pk       *KeyConstraint
		nameSeen = make(map[string]struct{})
	)
	addConstraintName := func(constraintName string) error {
		if constraintName == "" {
			return nil
		}
		if _, dup := nameSeen[constraintName]; dup {
			return errs.New("IC3001", "nama constraint duplikat: "+constraintName, nil)
		}
		nameSeen[constraintName] = struct{}{}
		return nil
	}
	for _, cd := range stmt.Columns {
		if cd.Name == "" {
			return false, errs.New("IC3001", "nama kolom kosong", nil)
		}
		if _, dup := colIndex[cd.Name]; dup {
			return false, errs.New("IC3001", "nama kolom duplikat: "+cd.Name, nil)
		}
		colIndex[cd.Name] = struct{}{}
		if cd.Type.Name == "" {
			return false, errs.New("IC3001", "tipe kolom kosong untuk "+cd.Name, nil)
		}
		if _, err := ParseTypeName(cd.Type); err != nil {
			return false, err
		}
		col := Column{Name: cd.Name, Type: copyTypeName(cd.Type)}
		notNullSeen := false
		nullSeen := false
		defaultSeen := false
		for _, c := range cd.Constraints {
			if err := addConstraintName(c.Name); err != nil {
				return false, err
			}
			switch c.Kind {
			case "PRIMARY KEY":
				if pk != nil {
					return false, errs.New("IC3001", "tabel "+strings.Join(name, ".")+" memiliki lebih dari satu PRIMARY KEY", nil)
				}
				pk = &KeyConstraint{Name: c.Name, Columns: []string{col.Name}}
			case "UNIQUE":
				uniques = append(uniques, KeyConstraint{Name: c.Name, Columns: []string{col.Name}})
			case "NOT NULL":
				if nullSeen {
					return false, errs.New("IC3001", "kolom "+col.Name+" bertentangan NULL dan NOT NULL", nil)
				}
				notNullSeen = true
				col.NotNull = true
			case "NULL":
				if notNullSeen {
					return false, errs.New("IC3001", "kolom "+col.Name+" bertentangan NULL dan NOT NULL", nil)
				}
				nullSeen = true
			case "DEFAULT":
				if defaultSeen {
					return false, errs.New("IC3001", "kolom "+col.Name+" memiliki lebih dari satu DEFAULT", nil)
				}
				defaultSeen = true
				expr := formatExpr(c.Expr)
				if expr == "" {
					return false, errs.New("IC3001", "ekspresi DEFAULT kosong untuk "+col.Name, nil)
				}
				col.Default = expr
			case "CHECK":
				expr := formatExpr(c.Expr)
				if expr == "" {
					return false, errs.New("IC3001", "ekspresi CHECK kosong untuk "+col.Name, nil)
				}
				checks = append(checks, CheckConstraint{Name: c.Name, Expr: expr})
			case "REFERENCES":
				fk, err := buildForeignKey(c.Name, []string{col.Name}, c.Ref)
				if err != nil {
					return false, err
				}
				fks = append(fks, fk)
			default:
				return false, errs.New("IC3012", "constraint kolom belum didukung: "+c.Kind, nil)
			}
		}
		if nullSeen {
			explicitNull[col.Name] = true
		}
		cols = append(cols, col)
	}
	for _, tc := range stmt.Constraints {
		if err := addConstraintName(tc.Name); err != nil {
			return false, err
		}
		switch tc.Kind {
		case "PRIMARY KEY":
			if pk != nil {
				return false, errs.New("IC3001", "tabel "+strings.Join(name, ".")+" memiliki lebih dari satu PRIMARY KEY", nil)
			}
			keyCols, err := validateKeyColumns(tc.Columns, colIndex)
			if err != nil {
				return false, err
			}
			pk = &KeyConstraint{Name: tc.Name, Columns: keyCols}
		case "UNIQUE":
			keyCols, err := validateKeyColumns(tc.Columns, colIndex)
			if err != nil {
				return false, err
			}
			uniques = append(uniques, KeyConstraint{Name: tc.Name, Columns: keyCols})
		case "CHECK":
			expr := formatExpr(tc.Expr)
			if expr == "" {
				return false, errs.New("IC3001", "ekspresi CHECK kosong", nil)
			}
			checks = append(checks, CheckConstraint{Name: tc.Name, Expr: expr})
		case "FOREIGN KEY":
			keyCols, err := validateKeyColumns(tc.Columns, colIndex)
			if err != nil {
				return false, err
			}
			fk, err := buildForeignKey(tc.Name, keyCols, tc.Ref)
			if err != nil {
				return false, err
			}
			fks = append(fks, fk)
		default:
			return false, errs.New("IC3012", "constraint tabel belum didukung: "+tc.Kind, nil)
		}
	}
	if pk != nil {
		for _, pkCol := range pk.Columns {
			if explicitNull[pkCol] {
				return false, errs.New("IC3001", "kolom PRIMARY KEY "+pkCol+" tidak boleh NULL", nil)
			}
			for i := range cols {
				if cols[i].Name == pkCol {
					cols[i].NotNull = true
				}
			}
		}
	}
	// Pertahankan representasi nil untuk daftar kosong agar roundtrip
	// encode/decode identik dengan state baru.
	if len(uniques) == 0 {
		uniques = nil
	}
	if len(checks) == 0 {
		checks = nil
	}
	if len(fks) == 0 {
		fks = nil
	}
	table := Table{
		Name:        name,
		Columns:     cols,
		PrimaryKey:  pk,
		Uniques:     uniques,
		Checks:      checks,
		ForeignKeys: fks,
	}
	if err := validateForeignKeys(st, &table); err != nil {
		return false, err
	}
	table.ID = st.nextTableID
	st.nextTableID++
	st.tables = append(st.tables, table)
	return true, nil
}

func validateKeyColumns(cols []string, colIndex map[string]struct{}) ([]string, error) {
	if len(cols) == 0 {
		return nil, errs.New("IC3001", "daftar kolom constraint kosong", nil)
	}
	seen := make(map[string]struct{}, len(cols))
	out := make([]string, 0, len(cols))
	for _, c := range cols {
		if _, ok := colIndex[c]; !ok {
			return nil, errs.New("IC3003", "kolom "+c+" tidak ada", nil)
		}
		if _, dup := seen[c]; dup {
			return nil, errs.New("IC3001", "kolom duplikat dalam constraint: "+c, nil)
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out, nil
}

func buildForeignKey(name string, cols []string, ref *ForeignKeyRef) (ForeignKey, error) {
	if ref == nil {
		return ForeignKey{}, errs.New("IC3001", "referensi FOREIGN KEY kosong", nil)
	}
	refName, err := normalizeTableName(ref.Table)
	if err != nil {
		return ForeignKey{}, err
	}
	return ForeignKey{
		Name:       name,
		Columns:    append([]string(nil), cols...),
		Ref:        refName,
		RefColumns: append([]string(nil), ref.Columns...),
	}, nil
}

func validateForeignKeys(st *catalogState, table *Table) error {
	for i := range table.ForeignKeys {
		fk := &table.ForeignKeys[i]
		if len(fk.RefColumns) > 0 {
			seen := make(map[string]struct{}, len(fk.RefColumns))
			for _, c := range fk.RefColumns {
				if _, dup := seen[c]; dup {
					return errs.New("IC3001", "kolom referensi duplikat: "+c, nil)
				}
				seen[c] = struct{}{}
			}
		}
		var target Table
		if tableKey(fk.Ref) == tableKey(table.Name) {
			target = *table
			target.ID = 0
		} else {
			idx := findTableIndex(st.tables, fk.Ref)
			if idx < 0 {
				return errs.New("IC3002", "tabel referensi "+strings.Join(fk.Ref, ".")+" tidak ada", nil)
			}
			target = st.tables[idx]
		}
		targetCols := make(map[string]struct{}, len(target.Columns))
		for _, c := range target.Columns {
			targetCols[c.Name] = struct{}{}
		}
		if len(fk.RefColumns) == 0 {
			if target.PrimaryKey == nil {
				return errs.New("IC3001", "REFERENCES ke "+strings.Join(fk.Ref, ".")+" tanpa kolom memerlukan PRIMARY KEY", nil)
			}
			fk.RefColumns = append([]string(nil), target.PrimaryKey.Columns...)
		}
		if len(fk.Columns) != len(fk.RefColumns) {
			return errs.New("IC3001", fmt.Sprintf("jumlah kolom foreign key %d tidak sama dengan kolom referensi %d", len(fk.Columns), len(fk.RefColumns)), nil)
		}
		for _, c := range fk.RefColumns {
			if _, ok := targetCols[c]; !ok {
				return errs.New("IC3003", "kolom referensi "+c+" tidak ada di "+strings.Join(fk.Ref, "."), nil)
			}
		}
		if !hasUniqueKey(target, fk.RefColumns) {
			return errs.New("IC3001", "kolom referensi FK harus unik atau PRIMARY KEY pada "+strings.Join(fk.Ref, "."), nil)
		}
	}
	return nil
}

func hasUniqueKey(t Table, cols []string) bool {
	match := func(keyCols []string) bool {
		if len(keyCols) != len(cols) {
			return false
		}
		set := make(map[string]struct{}, len(keyCols))
		for _, c := range keyCols {
			set[c] = struct{}{}
		}
		for _, c := range cols {
			if _, ok := set[c]; !ok {
				return false
			}
		}
		return true
	}
	if t.PrimaryKey != nil && match(t.PrimaryKey.Columns) {
		return true
	}
	for _, u := range t.Uniques {
		if match(u.Columns) {
			return true
		}
	}
	return false
}

func applyDropTable(st *catalogState, stmt *DropTableStmt) (bool, error) {
	if len(stmt.Names) == 0 {
		return false, errs.New("IC3001", "DROP TABLE memerlukan nama tabel", nil)
	}
	dropSet := make(map[string]struct{}, len(stmt.Names))
	dropNames := make([]QualifiedName, 0, len(stmt.Names))
	for _, raw := range stmt.Names {
		name, err := normalizeTableName(raw)
		if err != nil {
			return false, err
		}
		key := tableKey(name)
		if findTableIndex(st.tables, name) < 0 {
			if stmt.IfExists {
				continue
			}
			return false, errs.New("IC3002", "tabel "+strings.Join(name, ".")+" tidak ada", nil)
		}
		if _, dup := dropSet[key]; dup {
			continue
		}
		dropSet[key] = struct{}{}
		dropNames = append(dropNames, name)
	}
	if len(dropNames) == 0 {
		return false, nil
	}
	for _, t := range st.tables {
		if _, dropping := dropSet[tableKey(t.Name)]; dropping {
			continue
		}
		for _, fk := range t.ForeignKeys {
			if _, droppingRef := dropSet[tableKey(fk.Ref)]; droppingRef {
				return false, errs.New("IC3006", "tabel "+strings.Join(fk.Ref, ".")+" direferensikan oleh "+strings.Join(t.Name, "."), nil)
			}
		}
	}
	kept := make([]Table, 0, len(st.tables)-len(dropSet))
	for _, t := range st.tables {
		if _, dropping := dropSet[tableKey(t.Name)]; !dropping {
			kept = append(kept, t)
		}
	}
	st.tables = kept
	return true, nil
}

// indexObjectName menormalisasi nama indeks terhadap schema tabel.
// Nama satu bagian memakai schema tabel; nama dua bagian harus cocok.
func indexObjectName(table Table, name QualifiedName) (string, error) {
	switch len(name) {
	case 1:
		if name[0] == "" {
			return "", errs.New("IC3001", "nama indeks kosong", nil)
		}
		return name[0], nil
	case 2:
		if name[0] == "" || name[1] == "" {
			return "", errs.New("IC3001", "nama indeks tidak lengkap", nil)
		}
		if name[0] != table.Schema() {
			return "", errs.New("IC3001", "schema indeks "+name[0]+" tidak cocok dengan schema tabel "+table.Schema(), nil)
		}
		return name[1], nil
	default:
		return "", errs.New("IC3001", "nama indeks maksimal dua bagian (schema.indeks)", nil)
	}
}

func findIndexByName(tables []Table, schema, name string) (int, int) {
	for ti := range tables {
		if tables[ti].Schema() != schema {
			continue
		}
		for ii := range tables[ti].Indexes {
			if tables[ti].Indexes[ii].Name == name {
				return ti, ii
			}
		}
	}
	return -1, -1
}

func applyCreateIndex(st *catalogState, stmt *CreateIndexStmt) (bool, error) {
	tableName, err := normalizeTableName(stmt.Table)
	if err != nil {
		return false, err
	}
	ti := findTableIndex(st.tables, tableName)
	if ti < 0 {
		return false, errs.New("IC3002", "tabel "+strings.Join(tableName, ".")+" tidak ada", nil)
	}
	table := &st.tables[ti]
	idxName, err := indexObjectName(*table, stmt.Name)
	if err != nil {
		return false, err
	}
	existingTable, _ := findIndexByName(st.tables, table.Schema(), idxName)
	if existingTable >= 0 {
		if stmt.IfNotExists {
			return false, nil
		}
		return false, errs.New("IC3004", "indeks "+table.Schema()+"."+idxName+" sudah ada", nil)
	}
	colIndex := make(map[string]struct{}, len(table.Columns))
	for _, c := range table.Columns {
		colIndex[c.Name] = struct{}{}
	}
	cols, err := validateKeyColumns(stmt.Columns, colIndex)
	if err != nil {
		return false, err
	}
	table.Indexes = append(table.Indexes, Index{
		ID:      st.nextIndexID,
		Name:    idxName,
		Columns: cols,
		Unique:  stmt.Unique,
	})
	st.nextIndexID++
	return true, nil
}

func applyDropIndex(st *catalogState, stmt *DropIndexStmt) (bool, error) {
	if len(stmt.Table) > 0 {
		tableName, err := normalizeTableName(stmt.Table)
		if err != nil {
			return false, err
		}
		ti := findTableIndex(st.tables, tableName)
		if ti < 0 {
			if stmt.IfExists {
				return false, nil
			}
			return false, errs.New("IC3002", "tabel "+strings.Join(tableName, ".")+" tidak ada", nil)
		}
		table := &st.tables[ti]
		idxName, err := indexObjectName(*table, stmt.Name)
		if err != nil {
			return false, err
		}
		for ii := range table.Indexes {
			if table.Indexes[ii].Name == idxName {
				table.Indexes = append(table.Indexes[:ii], table.Indexes[ii+1:]...)
				return true, nil
			}
		}
		if stmt.IfExists {
			return false, nil
		}
		return false, errs.New("IC3002", "indeks "+table.Schema()+"."+idxName+" tidak ada", nil)
	}
	name, err := normalizeIndexName(stmt.Name)
	if err != nil {
		return false, err
	}
	ti, ii := findIndexByName(st.tables, name[0], name[1])
	if ti < 0 {
		if stmt.IfExists {
			return false, nil
		}
		return false, errs.New("IC3002", "indeks "+strings.Join(name, ".")+" tidak ada", nil)
	}
	table := &st.tables[ti]
	table.Indexes = append(table.Indexes[:ii], table.Indexes[ii+1:]...)
	return true, nil
}

func normalizeIndexName(q QualifiedName) (QualifiedName, error) {
	switch len(q) {
	case 1:
		if q[0] == "" {
			return nil, errs.New("IC3001", "nama indeks kosong", nil)
		}
		return QualifiedName{DefaultSchema, q[0]}, nil
	case 2:
		if q[0] == "" || q[1] == "" {
			return nil, errs.New("IC3001", "nama indeks tidak lengkap", nil)
		}
		return QualifiedName{q[0], q[1]}, nil
	default:
		return nil, errs.New("IC3001", "nama indeks maksimal dua bagian (schema.indeks)", nil)
	}
}

// collectIndexMaintenance membangun puts/deletes entri indeks untuk
// CREATE/DROP INDEX dalam batch DDL yang sama dengan record katalog:
// indeks baru di-backfill dari baris yang ada (dan divalidasi bila UNIQUE),
// sedangkan indeks yang dihapus membersihkan seluruh entrinya.
func collectIndexMaintenance(ctx context.Context, store Store, oldState, newState catalogState) ([]KeyValue, [][]byte, error) {
	oldTables := make(map[uint64]Table, len(oldState.tables))
	for _, t := range oldState.tables {
		oldTables[t.ID] = t
	}
	newTables := make(map[uint64]Table, len(newState.tables))
	for _, t := range newState.tables {
		newTables[t.ID] = t
	}
	var (
		puts    []KeyValue
		deletes [][]byte
	)
	deleteIndexEntries := func(idx Index) error {
		prefix, err := EncodeIndexPrefix(idx.ID)
		if err != nil {
			return err
		}
		scanner, ok := store.(PrefixScanner)
		if !ok {
			return errs.New("IC3012", "store tidak mendukung scan rentang untuk DROP INDEX", nil)
		}
		return scanner.ScanPrefix(ctx, prefix, func(key, value []byte) (bool, error) {
			deletes = append(deletes, append([]byte(nil), key...))
			return true, nil
		})
	}
	// Indeks yang dihapus (lewat DROP INDEX atau DROP TABLE) dibersihkan
	// seluruh entrinya dalam batch DDL yang sama dengan record katalog.
	for _, oldT := range oldState.tables {
		newT, still := newTables[oldT.ID]
		if !still {
			for _, oldIdx := range oldT.Indexes {
				if err := deleteIndexEntries(oldIdx); err != nil {
					return nil, nil, err
				}
			}
			continue
		}
		kept := make(map[uint64]struct{}, len(newT.Indexes))
		for _, idx := range newT.Indexes {
			kept[idx.ID] = struct{}{}
		}
		for _, oldIdx := range oldT.Indexes {
			if _, ok := kept[oldIdx.ID]; ok {
				continue
			}
			if err := deleteIndexEntries(oldIdx); err != nil {
				return nil, nil, err
			}
		}
	}
	// Indeks baru pada tabel yang sudah ada: backfill dari baris yang ada.
	for _, newT := range newState.tables {
		oldT, existed := oldTables[newT.ID]
		if !existed {
			continue
		}
		oldIdxIDs := make(map[uint64]struct{}, len(oldT.Indexes))
		for _, idx := range oldT.Indexes {
			oldIdxIDs[idx.ID] = struct{}{}
		}
		var rows []tableRow
		loaded := false
		for _, newIdx := range newT.Indexes {
			if _, ok := oldIdxIDs[newIdx.ID]; ok {
				continue
			}
			if !loaded {
				var err error
				rows, err = scanRowsFromStore(ctx, store, newT)
				if err != nil {
					return nil, nil, err
				}
				loaded = true
			}
			if newIdx.Unique {
				if err := validateUniqueIndexBackfill(newT, newIdx, rows); err != nil {
					return nil, nil, err
				}
			}
			for _, row := range rows {
				key, err := IndexEntryKey(newT, newIdx, row.vals, row.loc)
				if err != nil {
					return nil, nil, err
				}
				puts = append(puts, KeyValue{Key: key, Value: []byte{indexEntryFormatVersion}})
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return puts, deletes, nil
}

func validateUniqueIndexBackfill(table Table, idx Index, rows []tableRow) error {
	seen := make(map[string]struct{}, len(rows))
	for i, row := range rows {
		key, hasNull, err := encodeKeyAt(table, idx.Columns, row.vals)
		if err != nil {
			return err
		}
		if hasNull {
			continue
		}
		if _, dup := seen[string(key)]; dup {
			return errs.New("IC3005", fmt.Sprintf("duplikat unique indeks %s pada tabel %s baris %d", idx.Name, tableLabel(table), i), nil)
		}
		seen[string(key)] = struct{}{}
	}
	return nil
}
