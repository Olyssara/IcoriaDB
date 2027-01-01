package sql

import (
	"context"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/txn"
)

// applyTxnCatalogOverlay memasang katalog staged transaksi ke tampilan
// pernyataan. Katalog shared tetap menjadi sumber state terakhir yang
// ter-commit; overlay ini membuat DDL yang belum commit terlihat oleh
// pernyataan berikutnya dalam transaksi yang sama.
func applyTxnCatalogOverlay(tx *sessionTxn, cat *Catalog) {
	if tx == nil || cat == nil || tx.ddlState == nil {
		return
	}
	cat.state = *tx.ddlState
}

// installTxnState memasang katalog hasil DDL transaksional setelah batch
// KV berhasil di-commit. Panggilan ini dilakukan sebelum kunci transaksi
// dilepas sehingga tidak ada DDL lain yang dapat mengubah katalog di antara
// commit dan pemasangan state.
func (c *Catalog) installTxnState(st catalogState, baseVersion uint64) error {
	if c == nil {
		return errs.New("IC2004", "Catalog nil", nil)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state.version != baseVersion {
		return errs.New("IC1003", "versi katalog berubah selama commit DDL transaksional", nil)
	}
	c.state = st
	return nil
}

// lockTxnDDL mengambil kunci katalog eksklusif lalu kunci tabel eksklusif
// yang relevan dengan DDL. Kunci memakai owner transaksi sehingga bertahan
// sampai COMMIT/ROLLBACK.
func (s *Session) lockTxnDDL(ctx context.Context, tx *sessionTxn, stmt Statement) error {
	if tx == nil || tx.wlocks == nil {
		return errs.New("IC2004", "kunci DDL transaksi tidak tersedia", nil)
	}
	if err := tx.wlocks.acquire(ctx, catalogLockKey(), txn.LockExclusive, false); err != nil {
		return err
	}
	s.catalog.mu.Lock()
	committedTables := append([]Table(nil), s.catalog.state.tables...)
	s.catalog.mu.Unlock()
	tables := committedTables
	if tx.ddlState != nil {
		tables = tx.ddlState.tables
	}
	names := ddlTargetNames([]Statement{stmt}, tables)
	for _, name := range sortedDDLTargetNames(names) {
		if err := tx.wlocks.acquire(ctx, tableLockKey(name), txn.LockExclusive, false); err != nil {
			return err
		}
	}
	return nil
}

// droppedStoragePrefixes mengembalikan prefix baris/index yang objeknya
// dihapus DDL. Hanya dipakai untuk membersihkan tulisan lokal transaksi;
// data lama yang sudah ter-commit mengikuti perilaku DROP yang ada.
func droppedStoragePrefixes(oldState, next catalogState) [][]byte {
	nextTables := make(map[uint64]Table, len(next.tables))
	for _, t := range next.tables {
		nextTables[t.ID] = t
	}
	var prefixes [][]byte
	for _, oldTable := range oldState.tables {
		newTable, tableExists := nextTables[oldTable.ID]
		if !tableExists {
			if prefix, err := EncodeTablePrefix(oldTable.ID); err == nil {
				prefixes = append(prefixes, prefix)
			}
			for _, idx := range oldTable.Indexes {
				if prefix, err := EncodeIndexPrefix(idx.ID); err == nil {
					prefixes = append(prefixes, prefix)
				}
			}
			continue
		}
		remainingIndexes := make(map[uint64]struct{}, len(newTable.Indexes))
		for _, idx := range newTable.Indexes {
			remainingIndexes[idx.ID] = struct{}{}
		}
		for _, idx := range oldTable.Indexes {
			if _, ok := remainingIndexes[idx.ID]; ok {
				continue
			}
			if prefix, err := EncodeIndexPrefix(idx.ID); err == nil {
				prefixes = append(prefixes, prefix)
			}
		}
	}
	return prefixes
}

// stageTxnDDL menjalankan DDL di dalam transaksi SQL tanpa menulis katalog
// shared. Perubahan katalog dan pemeliharaan indeks dimasukkan ke write set
// transaksi sehingga ikut commit/rollback bersama DML.
func (s *Session) stageTxnDDL(ctx context.Context, tx *sessionTxn, stmt Statement) (*Result, error) {
	if tx == nil {
		return nil, errs.New("IC2008", "transaksi tidak aktif", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if systemCatalogDDL(stmt) {
		return nil, errs.New("IC3001", "DDL pada schema sistem tidak diizinkan", nil)
	}
	if err := s.lockTxnDDL(ctx, tx, stmt); err != nil {
		return nil, err
	}

	cat, st, seq, held, err := s.openTxnStatementView(tx)
	if err != nil {
		return nil, err
	}
	if held {
		defer s.catalog.commits.end(seq)
	}

	s.catalog.mu.Lock()
	latest := s.catalog.state
	s.catalog.mu.Unlock()

	oldState := latest
	if tx.ddlState != nil {
		oldState = *tx.ddlState
	} else {
		tx.ddlBaseVer = latest.version
	}
	next := oldState.clone()
	changed, err := applyCatalogStatement(&next, stmt)
	if err != nil {
		return nil, err
	}
	if !changed {
		return &Result{}, nil
	}
	// Satu transaksi DDL menaikkan versi katalog satu kali, walaupun berisi
	// beberapa pernyataan DDL.
	next.version = tx.ddlBaseVer + 1

	// Pemeliharaan indeks memindai state terbaru yang sudah ter-commit
	// ditambah write set transaksi. Snapshot pernyataan bisa lebih lama
	// (terutama REPEATABLE READ); kunci tabel eksklusif membuat tabel target
	// stabil setelah dikunci.
	scanStore, err := openTxnStore(s.store)
	if err != nil {
		return nil, err
	}
	scanStore.writes = st.writes
	scanStore.reads = tx.ssi
	indexPuts, indexDeletes, err := collectIndexMaintenance(ctx, scanStore, oldState, next)
	scanStore.release()
	if err != nil {
		return nil, err
	}
	droppedPrefixes := droppedStoragePrefixes(oldState, next)
	st.discardPutsByPrefixes(droppedPrefixes)

	catalogData, err := encodeCatalog(next)
	if err != nil {
		return nil, errs.Wrap(err, "IC1003", "encode katalog transaksional")
	}
	puts := make([]KeyValue, 0, len(indexPuts)+1)
	puts = append(puts, KeyValue{Key: CatalogKey(), Value: catalogData})
	puts = append(puts, indexPuts...)
	if err := st.Apply(ctx, puts, indexDeletes); err != nil {
		return nil, err
	}

	if tx.ddlKeys == nil {
		tx.ddlKeys = make(map[string]struct{})
	}
	tx.ddlKeys[string(CatalogKey())] = struct{}{}
	for _, p := range indexPuts {
		tx.ddlKeys[string(p.Key)] = struct{}{}
	}
	for _, k := range indexDeletes {
		tx.ddlKeys[string(k)] = struct{}{}
	}
	tx.ddlState = &next
	if cat != nil {
		cat.state = next
	}
	return &Result{}, nil
}
