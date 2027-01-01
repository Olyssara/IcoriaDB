package sql

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/txn"
)

// keyPrefixLock dipakai kunci-kunci SQL di LockManager. Kunci ini hanya ada
// di memori dan tidak pernah ditulis ke KV; prefix 0x03 menjaganya terpisah
// dari kunci baris/indeks/sistem.
const keyPrefixLock byte = 0x03

// maxStatementRetries batas pengulangan pernyataan READ COMMITTED setelah
// menunggu kunci atau konflik validasi.
const maxStatementRetries = 1024

// errRetryStatement meminta writeStatement membuka snapshot baru sambil
// mempertahankan kunci yang sudah didapat pemilik pernyataan.
var errRetryStatement = errors.New("sql: ulangi pernyataan dengan snapshot baru")

type lockRequest struct {
	key  []byte
	mode txn.LockMode
}

func addLockRequest(reqs map[string]lockRequest, key []byte, mode txn.LockMode) {
	k := string(key)
	if cur, ok := reqs[k]; ok && (cur.mode == txn.LockExclusive || mode == txn.LockShared) {
		return
	}
	reqs[k] = lockRequest{key: key, mode: mode}
}

func tableLockKey(name QualifiedName) []byte {
	q, err := normalizeTableName(name)
	if err != nil {
		q = name
	}
	out := make([]byte, 0, 2+8+8+len(q[0])+len(q[1]))
	out = append(out, keyPrefixLock, 't')
	var n [4]byte
	for _, part := range q {
		binary.BigEndian.PutUint32(n[:], uint32(len(part)))
		out = append(out, n[:]...)
		out = append(out, part...)
	}
	return out
}

func catalogLockKey() []byte { return []byte{keyPrefixLock, 'c'} }

func rowLockKey(rowKey []byte) []byte {
	out := make([]byte, 0, 2+len(rowKey))
	out = append(out, keyPrefixLock, 'r')
	return append(out, rowKey...)
}

// guardLockKey menyusun kunci penjaga kanonik untuk satu tuple unique
// (tabel, kolom terurut, nilai). Urutan kolom dinormalkan agar penjaga
// induk dan rujukan foreign key cocok walaupun urutan kolom berbeda.
func guardLockKey(table Table, cols []string, valueFor func(name string) (Value, bool)) ([]byte, bool, error) {
	if table.ID == 0 {
		return nil, false, errs.New("IC3001", "ID tabel nol", nil)
	}
	if len(cols) == 0 {
		return nil, false, errs.New("IC1003", "kolom penjaga kosong", nil)
	}
	names := append([]string(nil), cols...)
	sort.Strings(names)
	colDefs := make([]Column, 0, len(names))
	vals := make([]Value, 0, len(names))
	for _, name := range names {
		col, ok := table.Column(name)
		if !ok {
			return nil, false, errs.New("IC1003", "kolom constraint "+name+" tidak ada di katalog", nil)
		}
		v, ok := valueFor(name)
		if !ok {
			return nil, false, errs.New("IC1003", "nilai kolom constraint "+name+" tidak tersedia", nil)
		}
		if v.IsNull() {
			return nil, true, nil
		}
		colDefs = append(colDefs, col)
		vals = append(vals, v)
	}
	tuple, err := EncodeKeyTuple(colDefs, vals)
	if err != nil {
		return nil, false, err
	}
	out := make([]byte, 0, 2+8+2+32*len(names)+len(tuple))
	out = append(out, keyPrefixLock, 'g')
	var id [8]byte
	binary.BigEndian.PutUint64(id[:], table.ID)
	out = append(out, id[:]...)
	var cnt [2]byte
	binary.BigEndian.PutUint16(cnt[:], uint16(len(names)))
	out = append(out, cnt[:]...)
	for _, name := range names {
		if len(name) > 0xffff {
			return nil, false, errs.New("IC3001", "nama kolom penjaga terlalu panjang", nil)
		}
		var l [2]byte
		binary.BigEndian.PutUint16(l[:], uint16(len(name)))
		out = append(out, l[:]...)
		out = append(out, name...)
	}
	out = append(out, tuple...)
	return out, false, nil
}

func rowGuardKey(table Table, cols []string, row []Value) ([]byte, bool, error) {
	return guardLockKey(table, cols, func(name string) (Value, bool) {
		for i, col := range table.Columns {
			if col.Name == name && i < len(row) {
				return row[i], true
			}
		}
		return Value{}, false
	})
}

func uniqueConstraintColumns(table Table) [][]string {
	cols := make([][]string, 0, 1+len(table.Uniques)+len(table.Indexes))
	if table.PrimaryKey != nil && len(table.PrimaryKey.Columns) > 0 {
		cols = append(cols, table.PrimaryKey.Columns)
	}
	for _, u := range table.Uniques {
		if len(u.Columns) > 0 {
			cols = append(cols, u.Columns)
		}
	}
	for _, idx := range table.Indexes {
		if idx.Unique && len(idx.Columns) > 0 {
			cols = append(cols, idx.Columns)
		}
	}
	return cols
}

// addRowUniqueGuards meminta penjaga exclusive untuk seluruh tuple PK,
// UNIQUE, dan indeks unik sebuah baris. Tuple dengan NULL dilewati.
func addRowUniqueGuards(reqs map[string]lockRequest, table Table, rows []tableRow) error {
	for _, cols := range uniqueConstraintColumns(table) {
		for _, row := range rows {
			key, hasNull, err := rowGuardKey(table, cols, row.vals)
			if err != nil {
				return err
			}
			if hasNull {
				continue
			}
			addLockRequest(reqs, key, txn.LockExclusive)
		}
	}
	return nil
}

// addRowForeignKeyGuards meminta penjaga shared pada tuple induk yang
// dirujuk baris anak. Induk delete/update memakai penjaga exclusive pada
// tuple yang sama sehingga keduanya berurutan.
func (s *Session) addRowForeignKeyGuards(reqs map[string]lockRequest, table Table, rows []tableRow) error {
	for _, fk := range table.ForeignKeys {
		parent, ok := s.catalog.LookupTable(fk.Ref)
		if !ok {
			return errs.New("IC1003", "tabel referensi foreign key "+tableKey(fk.Ref)+" tidak ada di katalog", nil)
		}
		childIdx := make(map[string]int, len(table.Columns))
		for i, col := range table.Columns {
			childIdx[col.Name] = i
		}
		if len(fk.Columns) != len(fk.RefColumns) {
			return errs.New("IC1003", "jumlah kolom foreign key tidak cocok", nil)
		}
		for _, row := range rows {
			key, hasNull, err := guardLockKey(parent, fk.RefColumns, func(refCol string) (Value, bool) {
				for i, colName := range fk.RefColumns {
					if colName != refCol {
						continue
					}
					ci, ok := childIdx[fk.Columns[i]]
					if !ok || ci >= len(row.vals) {
						return Value{}, false
					}
					return row.vals[ci], true
				}
				return Value{}, false
			})
			if err != nil {
				return err
			}
			if hasNull {
				continue
			}
			addLockRequest(reqs, key, txn.LockShared)
		}
	}
	return nil
}

func addRowExclusiveLocks(reqs map[string]lockRequest, table Table, rows []tableRow) error {
	for _, row := range rows {
		key, err := RowKeyFor(table.ID, row.loc)
		if err != nil {
			return err
		}
		addLockRequest(reqs, rowLockKey(key), txn.LockExclusive)
	}
	return nil
}

// writeLocks state kunci satu pernyataan tulis. Owner tetap sama selama
// pengulangan READ COMMITTED sehingga kunci yang sudah didapat tidak
// dilepas sebelum pernyataan selesai.
type writeLocks struct {
	catalog   *Catalog
	owner     uint64
	isolation txn.IsolationLevel
	readSeq   uint64
	recorded  map[string]txn.LockMode
}

func newWriteLocks(catalog *Catalog, owner uint64) *writeLocks {
	return &writeLocks{
		catalog:   catalog,
		owner:     owner,
		isolation: txn.ReadCommitted,
		recorded:  make(map[string]txn.LockMode),
	}
}

func lockWaitError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, txn.ErrDeadlock):
		return errs.New("IC2002", "deadlock terdeteksi saat menunggu kunci", err)
	case errors.Is(err, txn.ErrLockNotAvailable):
		return errs.New("IC2003", "baris terkunci", err)
	case errors.Is(err, txn.ErrLockSkipped):
		return err
	case errors.Is(err, txn.ErrTxnClosed), errors.Is(err, txn.ErrTxnExpired):
		return errs.New("IC2008", "transaksi tidak aktif", err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	default:
		return fmt.Errorf("sql: ambil kunci: %w", err)
	}
}

func (w *writeLocks) acquire(ctx context.Context, key []byte, mode txn.LockMode, checkStale bool) error {
	return w.acquirePolicy(ctx, key, mode, txn.WaitBlock, checkStale)
}

// acquirePolicy seperti acquire dengan kebijakan tunggu tertentu (NOWAIT /
// SKIP LOCKED untuk SELECT FOR UPDATE/SHARE).
func (w *writeLocks) acquirePolicy(ctx context.Context, key []byte, mode txn.LockMode, policy txn.WaitPolicy, checkStale bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := w.catalog.locks.Acquire(ctx, w.owner, key, mode, policy); err != nil {
		return lockWaitError(err)
	}
	if !checkStale {
		return nil
	}
	k := string(key)
	if cur, ok := w.recorded[k]; !ok || cur != txn.LockExclusive {
		w.recorded[k] = mode
	}
	var latest uint64
	if mode == txn.LockShared {
		latest = w.catalog.commits.latestExclusive(k)
	} else {
		latest = w.catalog.commits.latest(k)
	}
	if latest <= w.readSeq {
		return nil
	}
	if w.isolation == txn.RepeatableRead || w.isolation == txn.Serializable {
		return errs.New("IC2001", "konflik dengan commit lain; ulangi transaksi", nil)
	}
	return errRetryStatement
}

// recordKeys mengembalikan seluruh kunci baris/penjaga untuk dicatat pada
// tabel commit terbaru.
func (w *writeLocks) recordKeys() []string {
	if len(w.recorded) == 0 {
		return nil
	}
	out := make([]string, 0, len(w.recorded))
	for k := range w.recorded {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// conflictKeys hanya mengembalikan kunci exclusive yang divalidasi ulang
// saat commit; kunci shared tidak saling konflik.
func (w *writeLocks) conflictKeys() []string {
	var out []string
	for k, mode := range w.recorded {
		if mode == txn.LockExclusive {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// acquireLockRequests mengambil kunci baris/penjaga yang diminta dalam
// urutan kunci global agar deadlock antar-pernyataan berkurang.
func (s *Session) acquireLockRequests(ctx context.Context, reqs map[string]lockRequest) error {
	if len(reqs) == 0 {
		return nil
	}
	if s.wlocks == nil {
		return errs.New("IC2004", "kunci tulis pernyataan tidak tersedia", nil)
	}
	keys := make([]string, 0, len(reqs))
	for k := range reqs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		req := reqs[k]
		if err := s.wlocks.acquire(ctx, req.key, req.mode, true); err != nil {
			return err
		}
	}
	return nil
}

// lockStatementTables mengambil kunci tabel shared untuk target DML dan
// tabel yang dirujuk/dirujukkan foreign key sebelum snapshot dibuka.
func (s *Session) lockStatementTables(ctx context.Context, targets []QualifiedName, wl *writeLocks) error {
	if len(targets) == 0 {
		return nil
	}
	normalized := make([]QualifiedName, 0, len(targets))
	for _, t := range targets {
		n, err := normalizeTableName(t)
		if err != nil {
			// Biarkan jalur eksekusi melaporkan error nama tabel yang sama.
			continue
		}
		normalized = append(normalized, n)
	}
	if len(normalized) == 0 {
		return nil
	}
	locked := make(map[string]struct{})
	for {
		names := s.catalog.expandDMLTableNames(normalized)
		todo := make([]QualifiedName, 0, len(names))
		for _, name := range names {
			key := tableLockKey(name)
			if _, ok := locked[string(key)]; !ok {
				todo = append(todo, name)
			}
		}
		if len(todo) == 0 {
			return nil
		}
		sort.Slice(todo, func(i, j int) bool {
			return string(tableLockKey(todo[i])) < string(tableLockKey(todo[j]))
		})
		for _, name := range todo {
			key := tableLockKey(name)
			if err := wl.acquire(ctx, key, txn.LockShared, false); err != nil {
				return err
			}
			locked[string(key)] = struct{}{}
		}
	}
}

// expandDMLTableNames mengembalikan target beserta tabel induk FK dan tabel
// anak yang merujuknya berdasarkan katalog terbaru.
func (c *Catalog) expandDMLTableNames(targets []QualifiedName) []QualifiedName {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := make(map[string]QualifiedName)
	add := func(q QualifiedName) {
		n, err := normalizeTableName(q)
		if err != nil {
			return
		}
		seen[tableKey(n)] = n
	}
	for _, target := range targets {
		n, err := normalizeTableName(target)
		if err != nil {
			continue
		}
		add(n)
		idx := findTableIndex(c.state.tables, n)
		if idx < 0 {
			continue
		}
		table := c.state.tables[idx]
		for _, fk := range table.ForeignKeys {
			add(fk.Ref)
		}
		for _, other := range c.state.tables {
			if other.ID == table.ID {
				continue
			}
			for _, fk := range other.ForeignKeys {
				if tableKey(fk.Ref) == tableKey(table.Name) {
					add(other.Name)
					break
				}
			}
		}
	}
	out := make([]QualifiedName, 0, len(seen))
	for _, n := range seen {
		out = append(out, n)
	}
	return out
}

// lockDDL mengambil kunci katalog dan kunci tabel exclusive untuk seluruh
// tabel yang disentuh DDL, sebelum commitMu dan mutex katalog diambil.
func (c *Catalog) lockDDL(ctx context.Context, owner uint64, stmts []Statement) error {
	if err := c.locks.Acquire(ctx, owner, catalogLockKey(), txn.LockExclusive, txn.WaitBlock); err != nil {
		return lockWaitError(err)
	}
	c.mu.Lock()
	tables := append([]Table(nil), c.state.tables...)
	c.mu.Unlock()
	list := sortedDDLTargetNames(ddlTargetNames(stmts, tables))
	for _, name := range list {
		if err := c.locks.Acquire(ctx, owner, tableLockKey(name), txn.LockExclusive, txn.WaitBlock); err != nil {
			return lockWaitError(err)
		}
	}
	return nil
}

// ddlTargetNames mengumpulkan tabel target DDL beserta tabel induk/anak
// foreign key yang perlu dikunci. Tabel katalog efektif diberikan oleh
// pemanggil agar DDL dalam transaksi dapat memakai state staged.
func ddlTargetNames(stmts []Statement, tables []Table) map[string]QualifiedName {
	names := make(map[string]QualifiedName)
	add := func(q QualifiedName) {
		n, err := normalizeTableName(q)
		if err != nil {
			return
		}
		names[tableKey(n)] = n
	}
	for _, stmt := range stmts {
		switch s := stmt.(type) {
		case *CreateTableStmt:
			if s == nil {
				continue
			}
			add(s.Name)
			for _, col := range s.Columns {
				for _, con := range col.Constraints {
					if con.Kind == "REFERENCES" && con.Ref != nil {
						add(con.Ref.Table)
					}
				}
			}
			for _, con := range s.Constraints {
				if con.Kind == "FOREIGN KEY" && con.Ref != nil {
					add(con.Ref.Table)
				}
			}
		case *DropTableStmt:
			if s == nil {
				continue
			}
			dropping := make(map[string]struct{}, len(s.Names))
			for _, raw := range s.Names {
				n, err := normalizeTableName(raw)
				if err != nil {
					continue
				}
				add(n)
				dropping[tableKey(n)] = struct{}{}
			}
			for _, t := range tables {
				for _, fk := range t.ForeignKeys {
					if _, ok := dropping[tableKey(fk.Ref)]; ok {
						add(t.Name)
						break
					}
				}
			}
		case *CreateIndexStmt:
			if s != nil {
				add(s.Table)
			}
		case *DropIndexStmt:
			if s == nil {
				continue
			}
			if len(s.Table) > 0 {
				add(s.Table)
				continue
			}
			name, err := normalizeIndexName(s.Name)
			if err != nil {
				continue
			}
			if ti, _ := findIndexByName(tables, name[0], name[1]); ti >= 0 {
				add(tables[ti].Name)
			}
		}
	}
	return names
}

func sortedDDLTargetNames(names map[string]QualifiedName) []QualifiedName {
	list := make([]QualifiedName, 0, len(names))
	for _, n := range names {
		list = append(list, n)
	}
	sort.Slice(list, func(i, j int) bool {
		return string(tableLockKey(list[i])) < string(tableLockKey(list[j]))
	})
	return list
}
