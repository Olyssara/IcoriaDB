package txn

import (
	"bytes"
	"fmt"
	"sort"

	"github.com/Olyssara/IcoriaDB/internal/mvcc"
)

// HistoryEventKind jenis kejadian yang direkam dalam History transaksi.
type HistoryEventKind uint8

const (
	// EventBegin menandai mulainya transaksi.
	EventBegin HistoryEventKind = iota + 1
	// EventRead mencatat hasil Get pada satu kunci.
	EventRead
	// EventWrite mencatat buffer Set/Delete transaksi.
	EventWrite
	// EventScan mencatat hasil Scan pada rentang [Lower, Upper).
	EventScan
	// EventCommit menandai transaksi berhasil commit.
	EventCommit
	// EventAbort menandai transaksi rollback atau gagal commit (konflik/SSI).
	EventAbort
)

// String mengembalikan nama jenis kejadian history.
func (k HistoryEventKind) String() string {
	switch k {
	case EventBegin:
		return "begin"
	case EventRead:
		return "read"
	case EventWrite:
		return "write"
	case EventScan:
		return "scan"
	case EventCommit:
		return "commit"
	case EventAbort:
		return "abort"
	default:
		return "unknown"
	}
}

// HistoryEvent satu kejadian berurutan dalam history eksekusi transaksi.
// Value dipakai EventWrite (nilai tulis; Deleted true untuk tombstone) dan
// EventRead (nilai hasil baca bila Found true). Rows dipakai EventScan.
type HistoryEvent struct {
	Kind    HistoryEventKind
	Txn     uint64
	Key     []byte
	Value   []byte
	Found   bool
	Deleted bool
	Lower   []byte
	Upper   []byte
	Rows    []mvcc.KeyValue
}

// AnomalyKind kategori anomali/ketidakkonsistenan isolasi yang terdeteksi.
type AnomalyKind string

const (
	// AnomalyInvalidHistory menandai history yang tidak terstruktur benar,
	// mis. operasi sebelum Begin, transaksi ganda, atau transaksi aktif.
	AnomalyInvalidHistory AnomalyKind = "invalid-history"
	// AnomalyDirtyRead menandai pembacaan nilai tulisan transaksi lain yang
	// belum commit atau akhirnya abort.
	AnomalyDirtyRead AnomalyKind = "dirty-read"
	// AnomalyNonRepeatableRead menandai pembacaan kunci yang sama berubah
	// dalam satu transaksi snapshot.
	AnomalyNonRepeatableRead AnomalyKind = "non-repeatable-read"
	// AnomalyPhantomRead menandai hasil Scan yang sama berubah dalam satu
	// transaksi snapshot.
	AnomalyPhantomRead AnomalyKind = "phantom-read"
	// AnomalyReadSkew menandai pembacaan yang tidak sesuai snapshot/commit
	// yang seharusnya terlihat.
	AnomalyReadSkew AnomalyKind = "read-skew"
	// AnomalyWriteConflict menandai dua transaksi konkuren yang sama-sama
	// commit pada kunci yang sama (melanggar first-committer-wins).
	AnomalyWriteConflict AnomalyKind = "write-write-conflict"
	// AnomalySerializationCycle menandai siklus ketergantungan serialisasi
	// pada level SERIALIZABLE (termasuk write skew dan anomali read-only).
	AnomalySerializationCycle AnomalyKind = "serialization-cycle"
)

// Anomaly satu temuan pemeriksaan history isolasi.
type Anomaly struct {
	Kind   AnomalyKind
	Seq    int // indeks kejadian terkait (0-based; -1 bila tidak spesifik)
	Txn    uint64
	Other  uint64
	Key    string
	Detail string
}

// String merender anomali untuk pesan kegagalan pengujian.
func (a Anomaly) String() string {
	base := fmt.Sprintf("%s txn=%d seq=%d", a.Kind, a.Txn, a.Seq)
	if a.Other != 0 {
		base += fmt.Sprintf(" other=%d", a.Other)
	}
	if a.Key != "" {
		base += fmt.Sprintf(" key=%q", a.Key)
	}
	if a.Detail != "" {
		base += ": " + a.Detail
	}
	return base
}

type histOp struct {
	kind    HistoryEventKind
	seq     int
	key     string
	value   []byte
	found   bool
	deleted bool
	lower   []byte
	upper   []byte
	rows    []mvcc.KeyValue
}

type histTxn struct {
	id        uint64
	beginSeq  int
	endSeq    int
	hasBegin  bool
	hasEnd    bool
	committed bool
	ops       []histOp
	final     map[string]histOp
}

type histVersion struct {
	commitSeq int
	txn       uint64
	value     []byte
	deleted   bool
}

// CheckHistory memeriksa history transaksi terhadap aturan isolasi yang
// diharapkan. History dibaca berurutan sebagai total order kejadian; EventBegin
// dan EventCommit/EventAbort membatasi real-time order. Anomali yang dikembalikan
// deterministik dan kosong bila history memenuhi aturan level tersebut.
//
// RepeatableRead dan Serializable memakai snapshot pada Begin (pembacaan harus
// cocok dengan commit sebelum Begin), sedangkan ReadCommitted memeriksa setiap
// pembacaan terhadap commit terbaru sebelum kejadian baca. First-committer-wins
// diperiksa untuk seluruh level. Siklus ketergantungan (wr/ww/rw) hanya
// dilaporkan pada Serializable karena write skew merupakan anomali yang sah
// pada snapshot isolation.
func CheckHistory(events []HistoryEvent, level IsolationLevel) []Anomaly {
	if level != ReadCommitted && level != RepeatableRead && level != Serializable {
		return []Anomaly{{
			Kind: AnomalyInvalidHistory, Seq: -1,
			Detail: fmt.Sprintf("level isolasi tidak dikenal: %d", level),
		}}
	}
	txns := make(map[uint64]*histTxn)
	var anomalies []Anomaly
	invalid := func(seq int, txn uint64, detail string) {
		anomalies = append(anomalies, Anomaly{
			Kind: AnomalyInvalidHistory, Seq: seq, Txn: txn, Detail: detail,
		})
	}

	for i, ev := range events {
		tx := txns[ev.Txn]
		if ev.Kind == EventBegin {
			if ev.Txn == 0 {
				invalid(i, ev.Txn, "ID transaksi nol")
				continue
			}
			if tx != nil {
				invalid(i, ev.Txn, "Begin ganda")
				continue
			}
			tx = &histTxn{
				id:       ev.Txn,
				beginSeq: i,
				endSeq:   -1,
				hasBegin: true,
				final:    make(map[string]histOp),
			}
			txns[ev.Txn] = tx
			continue
		}
		if tx == nil || !tx.hasBegin {
			invalid(i, ev.Txn, fmt.Sprintf("%s sebelum Begin", ev.Kind))
			continue
		}
		if tx.hasEnd {
			invalid(i, ev.Txn, fmt.Sprintf("%s setelah transaksi selesai", ev.Kind))
			continue
		}
		switch ev.Kind {
		case EventRead:
			if len(ev.Key) == 0 {
				invalid(i, ev.Txn, "Read kunci kosong")
				continue
			}
			tx.ops = append(tx.ops, histOp{
				kind: EventRead, seq: i, key: string(ev.Key),
				found: ev.Found, value: cloneBytes(ev.Value),
			})
		case EventWrite:
			if len(ev.Key) == 0 {
				invalid(i, ev.Txn, "Write kunci kosong")
				continue
			}
			if ev.Deleted {
				ev.Value = nil
			}
			op := histOp{
				kind: EventWrite, seq: i, key: string(ev.Key),
				deleted: ev.Deleted, value: cloneBytes(ev.Value),
			}
			tx.ops = append(tx.ops, op)
			tx.final[op.key] = op
		case EventScan:
			rows := make([]mvcc.KeyValue, len(ev.Rows))
			for j, row := range ev.Rows {
				rows[j] = mvcc.KeyValue{
					Key:   cloneBytes(row.Key),
					Value: cloneBytes(row.Value),
				}
			}
			tx.ops = append(tx.ops, histOp{
				kind: EventScan, seq: i,
				lower: cloneBound(ev.Lower), upper: cloneBound(ev.Upper),
				rows: rows,
			})
		case EventCommit:
			tx.hasEnd = true
			tx.committed = true
			tx.endSeq = i
		case EventAbort:
			tx.hasEnd = true
			tx.endSeq = i
		default:
			invalid(i, ev.Txn, fmt.Sprintf("jenis kejadian tidak dikenal: %d", ev.Kind))
		}
	}

	ids := make([]uint64, 0, len(txns))
	for id, tx := range txns {
		ids = append(ids, id)
		if tx.hasBegin && !tx.hasEnd {
			invalid(len(events), id, "transaksi belum selesai")
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	versions := buildVersions(txns, ids)
	keys := sortedVersionKeys(versions)

	for _, id := range ids {
		tx := txns[id]
		if !tx.hasBegin {
			continue
		}
		anomalies = append(anomalies, checkTxReads(tx, txns, versions, sortedVersionKeys(versions), level)...)
	}
	anomalies = append(anomalies, checkWriteConflicts(txns, ids, versions, keys)...)
	if level == Serializable {
		anomalies = append(anomalies, checkSerializationCycles(txns, ids, versions, keys)...)
	}
	return anomalies
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

func buildVersions(txns map[uint64]*histTxn, ids []uint64) map[string][]histVersion {
	versions := make(map[string][]histVersion)
	for _, id := range ids {
		tx := txns[id]
		if !tx.committed {
			continue
		}
		for key, op := range tx.final {
			versions[key] = append(versions[key], histVersion{
				commitSeq: tx.endSeq,
				txn:       tx.id,
				value:     op.value,
				deleted:   op.deleted,
			})
		}
	}
	for _, vs := range versions {
		sort.Slice(vs, func(i, j int) bool {
			if vs[i].commitSeq != vs[j].commitSeq {
				return vs[i].commitSeq < vs[j].commitSeq
			}
			return vs[i].txn < vs[j].txn
		})
	}
	return versions
}

func sortedVersionKeys(versions map[string][]histVersion) []string {
	keys := make([]string, 0, len(versions))
	for key := range versions {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// baseVersion mengembalikan versi committed terbaru pada key dengan
// commitSeq < cutoff.
func baseVersion(vs []histVersion, cutoff int) (histVersion, bool) {
	var out histVersion
	found := false
	for _, v := range vs {
		if v.commitSeq >= cutoff {
			break
		}
		out = v
		found = true
	}
	return out, found
}

func checkTxReads(tx *histTxn, all map[uint64]*histTxn, versions map[string][]histVersion, keys []string, level IsolationLevel) []Anomaly {
	var anomalies []Anomaly
	type readObs struct {
		localVer int
		found    bool
		value    []byte
	}
	type scanObs struct {
		localVer int
		rows     [][]byte
	}
	prevReads := make(map[string]readObs)
	prevScans := make(map[string]scanObs)
	local := make(map[string]histOp)
	localVer := 0
	localChange := 0

	for _, op := range tx.ops {
		switch op.kind {
		case EventWrite:
			localVer++
			local[op.key] = op
			localChange++
		case EventRead:
			cutoff := tx.beginSeq
			if level == ReadCommitted {
				cutoff = op.seq
			}
			expectedFound, expectedValue, sourceTxn := expectedKeyState(tx, op.key, cutoff, local, versions)
			hasLocal := sourceTxn == tx.id && hasLocalWriteBefore(tx, op.key, op.seq)
			actualFound := op.found
			same := actualFound == expectedFound &&
				(!actualFound || bytes.Equal(op.value, expectedValue))
			if !same {
				kind := AnomalyReadSkew
				detail := fmt.Sprintf("terbaca found=%t value=%q, seharusnya found=%t value=%q",
					actualFound, op.value, expectedFound, expectedValue)
				if !hasLocal && matchesUncommittedWrite(all, tx.id, op.key, actualFound, op.value, op.seq) {
					kind = AnomalyDirtyRead
					detail = "membaca tulisan transaksi lain yang belum commit/abort"
				} else if prev, ok := prevReads[op.key]; ok && prev.localVer == localVer &&
					(prev.found != actualFound || (actualFound && !bytes.Equal(prev.value, op.value))) &&
					level != ReadCommitted {
					kind = AnomalyNonRepeatableRead
					detail = fmt.Sprintf("nilai berubah dari found=%t value=%q menjadi found=%t value=%q",
						prev.found, prev.value, actualFound, op.value)
				}
				anomalies = append(anomalies, Anomaly{
					Kind: kind, Seq: op.seq, Txn: tx.id, Key: op.key, Detail: detail,
				})
			}
			prevReads[op.key] = readObs{localVer: localVer, found: actualFound, value: cloneBytes(op.value)}
		case EventScan:
			cutoff := tx.beginSeq
			if level == ReadCommitted {
				cutoff = op.seq
			}
			expected := expectedScan(cutoff, local, versions, keys, op.lower, op.upper)
			if !rowsEqual(expected, op.rows) {
				kind := AnomalyReadSkew
				detail := fmt.Sprintf("Scan menghasilkan %d baris, seharusnya %d baris", len(op.rows), len(expected))
				bounds := string(op.lower) + "\x00" + string(op.upper)
				if prev, ok := prevScans[bounds]; ok && prev.localVer == localChange &&
					!rowKeyValuesEqual(prev.rows, op.rows) && level != ReadCommitted {
					kind = AnomalyPhantomRead
					detail = "hasil Scan pada rentang sama berubah dalam satu transaksi"
				}
				anomalies = append(anomalies, Anomaly{
					Kind: kind, Seq: op.seq, Txn: tx.id, Detail: detail,
				})
			}
			bounds := string(op.lower) + "\x00" + string(op.upper)
			prevScans[bounds] = scanObs{localVer: localChange, rows: rowKeyValues(op.rows)}
		}
	}
	return anomalies
}

func hasLocalWriteBefore(tx *histTxn, key string, seq int) bool {
	for _, op := range tx.ops {
		if op.seq >= seq {
			break
		}
		if op.kind == EventWrite && op.key == key {
			return true
		}
	}
	return false
}

func expectedKeyState(tx *histTxn, key string, cutoff int, local map[string]histOp, versions map[string][]histVersion) (bool, []byte, uint64) {
	if op, ok := local[key]; ok {
		if op.deleted {
			return false, nil, tx.id
		}
		return true, op.value, tx.id
	}
	v, ok := baseVersion(versions[key], cutoff)
	if !ok || v.deleted {
		var source uint64
		if ok {
			source = v.txn
		}
		return false, nil, source
	}
	return true, v.value, v.txn
}

func matchesUncommittedWrite(all map[uint64]*histTxn, reader uint64, key string, found bool, value []byte, readSeq int) bool {
	for id, tx := range all {
		if id == reader {
			continue
		}
		visibleAtRead := tx.committed && tx.endSeq < readSeq
		if visibleAtRead {
			continue
		}
		for _, op := range tx.ops {
			if op.kind != EventWrite || op.key != key || op.seq >= readSeq {
				continue
			}
			if found {
				if !op.deleted && bytes.Equal(op.value, value) {
					return true
				}
				continue
			}
			if op.deleted {
				return true
			}
		}
	}
	return false
}

func expectedScan(cutoff int, local map[string]histOp, versions map[string][]histVersion, keys []string, lower, upper []byte) []mvcc.KeyValue {
	allKeys := make(map[string]struct{}, len(keys)+len(local))
	for _, k := range keys {
		allKeys[k] = struct{}{}
	}
	for k := range local {
		allKeys[k] = struct{}{}
	}
	sorted := make([]string, 0, len(allKeys))
	for k := range allKeys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	out := make([]mvcc.KeyValue, 0, len(sorted))
	for _, k := range sorted {
		kb := []byte(k)
		if lower != nil && bytes.Compare(kb, lower) < 0 {
			continue
		}
		if upper != nil && bytes.Compare(kb, upper) >= 0 {
			continue
		}
		if op, ok := local[k]; ok {
			if !op.deleted {
				out = append(out, mvcc.KeyValue{Key: kb, Value: op.value})
			}
			continue
		}
		v, ok := baseVersion(versions[k], cutoff)
		if !ok || v.deleted {
			continue
		}
		out = append(out, mvcc.KeyValue{Key: kb, Value: v.value})
	}
	return out
}

func rowsEqual(a, b []mvcc.KeyValue) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !bytes.Equal(a[i].Key, b[i].Key) || !bytes.Equal(a[i].Value, b[i].Value) {
			return false
		}
	}
	return true
}

func rowKeyValues(rows []mvcc.KeyValue) [][]byte {
	out := make([][]byte, len(rows))
	for i, row := range rows {
		out[i] = append(append([]byte(nil), row.Key...), 0)
		out[i] = append(out[i], row.Value...)
	}
	return out
}

func rowKeyValuesEqual(a [][]byte, rows []mvcc.KeyValue) bool {
	if len(a) != len(rows) {
		return false
	}
	for i, row := range rows {
		want := append(append([]byte(nil), row.Key...), 0)
		want = append(want, row.Value...)
		if !bytes.Equal(a[i], want) {
			return false
		}
	}
	return true
}

func checkWriteConflicts(txns map[uint64]*histTxn, ids []uint64, versions map[string][]histVersion, keys []string) []Anomaly {
	var anomalies []Anomaly
	for _, key := range keys {
		vs := versions[key]
		for i := 0; i < len(vs); i++ {
			earlier := vs[i]
			for j := i + 1; j < len(vs); j++ {
				later := vs[j]
				laterTx := txns[later.txn]
				if laterTx.beginSeq >= earlier.commitSeq {
					continue
				}
				anomalies = append(anomalies, Anomaly{
					Kind:   AnomalyWriteConflict,
					Seq:    later.commitSeq,
					Txn:    later.txn,
					Other:  earlier.txn,
					Key:    key,
					Detail: fmt.Sprintf("commit pada %d%*s", later.commitSeq, 0, ""),
				})
			}
		}
	}
	return anomalies
}

func checkSerializationCycles(txns map[uint64]*histTxn, ids []uint64, versions map[string][]histVersion, keys []string) []Anomaly {
	type edgeKey struct{ from, to uint64 }
	edges := make(map[edgeKey]struct{})
	addEdge := func(from, to uint64) {
		if from != 0 && to != 0 && from != to {
			edges[edgeKey{from, to}] = struct{}{}
		}
	}
	for _, key := range keys {
		vs := versions[key]
		for i := 0; i+1 < len(vs); i++ {
			addEdge(vs[i].txn, vs[i+1].txn)
		}
	}

	for _, id := range ids {
		tx := txns[id]
		if !tx.committed {
			continue
		}
		local := make(map[string]histOp)
		for _, op := range tx.ops {
			if op.kind == EventWrite {
				local[op.key] = op
				continue
			}
			if op.kind == EventRead {
				if _, hasLocal := local[op.key]; hasLocal {
					continue
				}
				v, ok := baseVersion(versions[op.key], tx.beginSeq)
				if ok {
					addEdge(v.txn, id)
				}
				for _, later := range versions[op.key] {
					if later.commitSeq > tx.beginSeq {
						addEdge(id, later.txn)
					}
				}
				continue
			}
			if op.kind == EventScan {
				for _, key := range keys {
					if !rangeContains(op.lower, op.upper, []byte(key)) {
						continue
					}
					kb := []byte(key)
					rowsMatch := false
					for _, row := range op.rows {
						if bytes.Equal(row.Key, kb) {
							rowsMatch = true
							break
						}
					}
					v, ok := baseVersion(versions[key], tx.beginSeq)
					if ok && !v.deleted && rowsMatch {
						addEdge(v.txn, id)
					}
					for _, later := range versions[key] {
						if later.commitSeq > tx.beginSeq {
							addEdge(id, later.txn)
						}
					}
				}
			}
		}
	}

	adj := make(map[uint64][]uint64)
	for e := range edges {
		adj[e.from] = append(adj[e.from], e.to)
	}
	for from := range adj {
		sort.Slice(adj[from], func(i, j int) bool { return adj[from][i] < adj[from][j] })
	}
	nodes := make([]uint64, 0, len(txns))
	for _, id := range ids {
		if txns[id].committed {
			nodes = append(nodes, id)
		}
	}
	const (
		unvisited uint8 = iota
		visiting
		done
	)
	color := make(map[uint64]uint8, len(nodes))
	var stack []uint64
	var cycle []uint64
	var visit func(uint64) bool
	visit = func(u uint64) bool {
		color[u] = visiting
		stack = append(stack, u)
		for _, v := range adj[u] {
			switch color[v] {
			case visiting:
				pos := 0
				for i, node := range stack {
					if node == v {
						pos = i
						break
					}
				}
				cycle = append([]uint64(nil), stack[pos:]...)
				cycle = append(cycle, v)
				return true
			case unvisited:
				if visit(v) {
					return true
				}
			}
		}
		color[u] = done
		stack = stack[:len(stack)-1]
		return false
	}
	for _, id := range nodes {
		if color[id] == unvisited && visit(id) {
			return []Anomaly{{
				Kind:   AnomalySerializationCycle,
				Seq:    -1,
				Txn:    cycle[0],
				Other:  cycle[len(cycle)-1],
				Detail: fmt.Sprintf("siklus ketergantungan serialisasi %v", cycle),
			}}
		}
	}
	return nil
}

func rangeContains(lower, upper, key []byte) bool {
	if lower != nil && upper != nil && bytes.Compare(lower, upper) >= 0 {
		return false
	}
	if lower != nil && bytes.Compare(key, lower) < 0 {
		return false
	}
	if upper != nil && bytes.Compare(key, upper) >= 0 {
		return false
	}
	return true
}
