package sql

import (
	"bytes"
)

// sqlSSIRange rentang baca setengah-terbuka [lower, upper). Nil berarti
// tanpa batas.
type sqlSSIRange struct {
	lower []byte
	upper []byte
}

func (r sqlSSIRange) contains(key []byte) bool {
	if r.lower != nil && r.upper != nil && bytes.Compare(r.lower, r.upper) >= 0 {
		return false
	}
	if r.lower != nil && bytes.Compare(key, r.lower) < 0 {
		return false
	}
	if r.upper != nil && bytes.Compare(key, r.upper) >= 0 {
		return false
	}
	return true
}

func cloneSSIBound(b []byte) []byte {
	if b == nil {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

// ssiReadSet adalah jejak baca satu transaksi Serializable. Akses terjadi
// pada goroutine Session yang sama; pengawas timeout hanya membaca status
// transaksi dan tidak menyentuh read set.
type ssiReadSet struct {
	id         uint64
	startSeq   uint64
	readKeys   map[string]struct{}
	readRanges []sqlSSIRange
}

func (r *ssiReadSet) recordKey(key []byte) {
	if r == nil {
		return
	}
	if r.readKeys == nil {
		r.readKeys = make(map[string]struct{})
	}
	r.readKeys[string(key)] = struct{}{}
}

func (r *ssiReadSet) recordRange(lower, upper []byte) {
	if r == nil {
		return
	}
	r.readRanges = append(r.readRanges, sqlSSIRange{
		lower: cloneSSIBound(lower),
		upper: cloneSSIBound(upper),
	})
}

func (r *ssiReadSet) clone() *ssiReadSet {
	if r == nil {
		return nil
	}
	out := &ssiReadSet{id: r.id, startSeq: r.startSeq}
	if len(r.readKeys) > 0 {
		out.readKeys = make(map[string]struct{}, len(r.readKeys))
		for k := range r.readKeys {
			out.readKeys[k] = struct{}{}
		}
	}
	if len(r.readRanges) > 0 {
		out.readRanges = make([]sqlSSIRange, len(r.readRanges))
		for i, rg := range r.readRanges {
			out.readRanges[i] = sqlSSIRange{
				lower: cloneSSIBound(rg.lower),
				upper: cloneSSIBound(rg.upper),
			}
		}
	}
	return out
}

// sqlSSIRecord adalah jejak transaksi yang sudah commit untuk graf SSI.
// Record immutable setelah dimasukkan ke committer.
type sqlSSIRecord struct {
	id         uint64
	startSeq   uint64
	commitSeq  uint64
	readKeys   map[string]struct{}
	readRanges []sqlSSIRange
	writes     map[string]struct{}
}

func (r *sqlSSIRecord) readsKey(key string) bool {
	if r == nil {
		return false
	}
	if _, ok := r.readKeys[key]; ok {
		return true
	}
	if len(r.readRanges) == 0 {
		return false
	}
	kb := []byte(key)
	for _, rg := range r.readRanges {
		if rg.contains(kb) {
			return true
		}
	}
	return false
}

func sqlSSIReadsOverlapWrites(reader, writer *sqlSSIRecord) bool {
	if reader == nil || writer == nil || len(writer.writes) == 0 {
		return false
	}
	for k := range writer.writes {
		if reader.readsKey(k) {
			return true
		}
	}
	return false
}

func sqlSSIWritesOverlap(a, b *sqlSSIRecord) bool {
	if a == nil || b == nil || len(a.writes) == 0 || len(b.writes) == 0 {
		return false
	}
	if len(a.writes) > len(b.writes) {
		a, b = b, a
	}
	for k := range a.writes {
		if _, ok := b.writes[k]; ok {
			return true
		}
	}
	return false
}

// sqlSSIHasEdge memeriksa ketergantungan serialisasi from -> to. Algoritma
// ini diport dari internal/txn/ssi.go dengan timestamp diganti seq engine.
func sqlSSIHasEdge(from, to *sqlSSIRecord) bool {
	if from == nil || to == nil || from.id == to.id {
		return false
	}
	if from.commitSeq > 0 && to.commitSeq > 0 &&
		from.commitSeq < to.commitSeq && sqlSSIWritesOverlap(from, to) {
		return true
	}
	if from.commitSeq > 0 && from.commitSeq <= to.startSeq &&
		sqlSSIReadsOverlapWrites(to, from) {
		return true
	}
	if to.commitSeq > 0 && to.commitSeq > from.startSeq &&
		sqlSSIReadsOverlapWrites(from, to) {
		return true
	}
	return false
}

func sqlSSIHasCycle(records []*sqlSSIRecord) bool {
	n := len(records)
	if n < 2 {
		return false
	}
	adj := make([][]int, n)
	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			if i != j && sqlSSIHasEdge(records[i], records[j]) {
				adj[i] = append(adj[i], j)
			}
		}
	}
	const (
		unvisited uint8 = iota
		visiting
		done
	)
	color := make([]uint8, n)
	var visit func(int) bool
	visit = func(u int) bool {
		color[u] = visiting
		for _, v := range adj[u] {
			switch color[v] {
			case visiting:
				return true
			case unvisited:
				if visit(v) {
					return true
				}
			}
		}
		color[u] = done
		return false
	}
	for i := 0; i < n; i++ {
		if color[i] == unvisited && visit(i) {
			return true
		}
	}
	return false
}

func (c *committer) newSSIReadSet(startSeq uint64) *ssiReadSet {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ssiNext++
	return &ssiReadSet{id: c.ssiNext, startSeq: startSeq}
}

func newSQLSSIRecord(rs *ssiReadSet, commitSeq uint64, writes map[string]struct{}) *sqlSSIRecord {
	rec := &sqlSSIRecord{commitSeq: commitSeq, writes: writes}
	if rs != nil {
		rec.id = rs.id
		rec.startSeq = rs.startSeq
		rec.readKeys = rs.readKeys
		rec.readRanges = rs.readRanges
	}
	return rec
}

// pruneSSIRecordsLocked membuang record yang tidak dapat menjadi bagian
// siklus dengan transaksi aktif. Pemanggil memegang c.mu.
func (c *committer) pruneSSIRecordsLocked() {
	if len(c.ssiRecords) == 0 {
		return
	}
	records := c.ssiRecords
	keep := make([]bool, len(records))
	stack := make([]int, 0, len(records))
	for i, rec := range records {
		if rec == nil || len(rec.writes) == 0 || rec.commitSeq == 0 {
			continue
		}
		for startSeq := range c.active {
			if rec.commitSeq > startSeq {
				keep[i] = true
				stack = append(stack, i)
				break
			}
		}
	}
	for len(stack) > 0 {
		u := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for v, rec := range records {
			if keep[v] || u == v || rec == nil {
				continue
			}
			if sqlSSIHasEdge(records[u], rec) {
				keep[v] = true
				stack = append(stack, v)
			}
		}
	}
	kept := make([]*sqlSSIRecord, 0, len(records))
	for i, rec := range records {
		if keep[i] {
			kept = append(kept, rec)
		}
	}
	c.ssiRecords = kept
}
