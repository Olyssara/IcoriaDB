package txn

import (
	"bytes"

	"github.com/Olyssara/IcoriaDB/internal/mvcc"
)

// ssiRange rentang baca setengah-terbuka [lower, upper) yang dicatat oleh
// Scan. Nil berarti tanpa batas.
type ssiRange struct {
	lower []byte
	upper []byte
}

func (r ssiRange) contains(key []byte) bool {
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

func cloneBound(b []byte) []byte {
	if b == nil {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

// ssiRecord adalah jejak transaksi Serializable yang sudah commit. Record
// hanya dibaca saat validasi commit; slice/map tidak diubah setelah disimpan.
type ssiRecord struct {
	id         uint64
	startTS    mvcc.Timestamp
	commitTS   mvcc.Timestamp
	readKeys   map[string]struct{}
	readRanges []ssiRange
	writes     map[string]struct{}
}

func (r *ssiRecord) readsKey(key string) bool {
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

// ssiReadsOverlapWrites melaporkan apakah read set reader (key titik atau
// rentang Scan) beririsan dengan kunci yang ditulis writer.
func ssiReadsOverlapWrites(reader, writer *ssiRecord) bool {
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

func ssiWritesOverlap(a, b *ssiRecord) bool {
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

// ssiHasEdge melaporkan apakah ada ketergantungan serialisasi dari from ke to:
// rw-antidependency (from membaca versi lama lalu to menulis), wr (to membaca
// tulisan from), atau ww (keduanya menulis kunci sama berurutan commit).
func ssiHasEdge(from, to *ssiRecord) bool {
	if from == nil || to == nil || from.id == to.id {
		return false
	}
	if from.commitTS > 0 && to.commitTS > 0 &&
		from.commitTS < to.commitTS && ssiWritesOverlap(from, to) {
		return true
	}
	if from.commitTS > 0 && from.commitTS <= to.startTS &&
		ssiReadsOverlapWrites(to, from) {
		return true
	}
	if to.commitTS > 0 && to.commitTS > from.startTS &&
		ssiReadsOverlapWrites(from, to) {
		return true
	}
	return false
}

// hasSSICycle memeriksa apakah graf ketergantungan serialisasi di antara
// records membentuk siklus. records harus memiliki id unik.
func hasSSICycle(records []*ssiRecord) bool {
	n := len(records)
	if n < 2 {
		return false
	}
	adj := make([][]int, n)
	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			if i != j && ssiHasEdge(records[i], records[j]) {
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

func (t *Txn) newSSIRecord(commitTS mvcc.Timestamp) *ssiRecord {
	writes := make(map[string]struct{}, len(t.order))
	for _, k := range t.order {
		writes[k] = struct{}{}
	}
	return &ssiRecord{
		id:         t.id,
		startTS:    t.startTS,
		commitTS:   commitTS,
		readKeys:   t.readKeys,
		readRanges: t.readRanges,
		writes:     writes,
	}
}

func (t *Txn) recordReadKey(key []byte) {
	if t.isolation != Serializable {
		return
	}
	if t.readKeys == nil {
		t.readKeys = make(map[string]struct{})
	}
	t.readKeys[string(key)] = struct{}{}
}

func (t *Txn) recordReadRange(lower, upper []byte) {
	if t.isolation != Serializable {
		return
	}
	t.readRanges = append(t.readRanges, ssiRange{
		lower: cloneBound(lower),
		upper: cloneBound(upper),
	})
}

// pruneSSILocked membuang record yang tidak lagi dapat menjadi bagian siklus
// dengan transaksi aktif atau transaksi baru. Record penulis dengan commit
// setelah snapshot transaksi aktif dapat dituju oleh rw-antidependency aktif;
// seluruh record yang dapat dicapai dari seed tersebut dipertahankan. Bila
// tidak ada transaksi aktif, semua record dibuang karena transaksi baru yang
// dimulai setelah commit hanya dapat memiliki tepi masuk dari record lama.
func (m *Manager) pruneSSILocked() {
	if len(m.ssiCommitted) == 0 {
		return
	}
	records := m.ssiCommitted
	keep := make([]bool, len(records))
	stack := make([]int, 0, len(records))
	for i, rec := range records {
		if len(rec.writes) == 0 || rec.commitTS == 0 {
			continue
		}
		for _, startTS := range m.ssiActive {
			if rec.commitTS > startTS {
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
			if keep[v] || u == v {
				continue
			}
			if ssiHasEdge(records[u], rec) {
				keep[v] = true
				stack = append(stack, v)
			}
		}
	}
	kept := make([]*ssiRecord, 0, len(records))
	for i, rec := range records {
		if keep[i] {
			kept = append(kept, rec)
		}
	}
	for i := len(kept); i < len(records); i++ {
		records[i] = nil
	}
	m.ssiCommitted = kept
}

// ssiAbortLocked menandai transaksi aborted dan melepaskannya dari registry
// SSI. Pemanggil wajib memegang m.ssiMu.
func (t *Txn) ssiAbortLocked(m *Manager) {
	t.state = stateAborted
	t.writes = nil
	t.order = nil
	t.writeBytes = 0
	t.readKeys = nil
	t.readRanges = nil
	t.savepoints = nil
	delete(m.ssiActive, t.id)
	m.pruneSSILocked()
}
