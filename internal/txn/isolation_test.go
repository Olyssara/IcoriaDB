package txn

import (
	"errors"
	"fmt"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/mvcc"
)

func histBegin(id uint64) HistoryEvent {
	return HistoryEvent{Kind: EventBegin, Txn: id}
}
func histCommit(id uint64) HistoryEvent {
	return HistoryEvent{Kind: EventCommit, Txn: id}
}
func histAbort(id uint64) HistoryEvent {
	return HistoryEvent{Kind: EventAbort, Txn: id}
}
func histWrite(id uint64, key, value string) HistoryEvent {
	return HistoryEvent{Kind: EventWrite, Txn: id, Key: []byte(key), Value: []byte(value)}
}
func histDelete(id uint64, key string) HistoryEvent {
	return HistoryEvent{Kind: EventWrite, Txn: id, Key: []byte(key), Deleted: true}
}
func histRead(id uint64, key string, found bool, value string) HistoryEvent {
	var val []byte
	if found {
		val = []byte(value)
	}
	return HistoryEvent{Kind: EventRead, Txn: id, Key: []byte(key), Found: found, Value: val}
}
func histScan(id uint64, lower, upper *string, rows ...mvcc.KeyValue) HistoryEvent {
	ev := HistoryEvent{Kind: EventScan, Txn: id, Rows: rows}
	if lower != nil {
		ev.Lower = []byte(*lower)
	}
	if upper != nil {
		ev.Upper = []byte(*upper)
	}
	return ev
}
func kv(k, v string) mvcc.KeyValue {
	return mvcc.KeyValue{Key: []byte(k), Value: []byte(v)}
}

func anomalyKinds(anomalies []Anomaly) map[AnomalyKind]int {
	out := make(map[AnomalyKind]int)
	for _, a := range anomalies {
		out[a.Kind]++
	}
	return out
}

func requireAnomaly(t *testing.T, anomalies []Anomaly, kind AnomalyKind) {
	t.Helper()
	for _, a := range anomalies {
		if a.Kind == kind {
			return
		}
	}
	t.Fatalf("anomali %s tidak terdeteksi; dapat %v", kind, anomalies)
}

func requireNoAnomaly(t *testing.T, anomalies []Anomaly) {
	t.Helper()
	if len(anomalies) != 0 {
		t.Fatalf("history bersih menghasilkan anomali: %v", anomalies)
	}
}

func TestCheckHistory_mendeteksiAnomaliDasar(t *testing.T) {
	lo, hi := "a", "m"
	clean := []HistoryEvent{
		histBegin(1), histWrite(1, "a", "1"), histCommit(1),
		histBegin(2), histRead(2, "a", true, "1"), histCommit(2),
	}
	for _, level := range []IsolationLevel{ReadCommitted, RepeatableRead, Serializable} {
		requireNoAnomaly(t, CheckHistory(clean, level))
	}

	t.Run("dirty_read_tulisan_abort", func(t *testing.T) {
		hist := []HistoryEvent{
			histBegin(1), histWrite(1, "a", "1"),
			histBegin(2), histRead(2, "a", true, "1"),
			histAbort(1), histCommit(2),
		}
		requireAnomaly(t, CheckHistory(hist, RepeatableRead), AnomalyDirtyRead)
	})

	t.Run("dirty_read_tulisan_belum_commit", func(t *testing.T) {
		hist := []HistoryEvent{
			histBegin(1), histWrite(1, "a", "1"),
			histBegin(2), histRead(2, "a", true, "1"),
			histCommit(1), histCommit(2),
		}
		requireAnomaly(t, CheckHistory(hist, ReadCommitted), AnomalyDirtyRead)
	})

	t.Run("non_repeatable_read", func(t *testing.T) {
		hist := []HistoryEvent{
			histBegin(1), histRead(1, "a", false, ""),
			histBegin(2), histWrite(2, "a", "1"), histCommit(2),
			histRead(1, "a", true, "1"), histCommit(1),
		}
		requireAnomaly(t, CheckHistory(hist, RepeatableRead), AnomalyNonRepeatableRead)
		requireNoAnomaly(t, CheckHistory(hist, ReadCommitted))
	})

	t.Run("phantom_read", func(t *testing.T) {
		hist := []HistoryEvent{
			histBegin(1), histScan(1, &lo, &hi),
			histBegin(2), histWrite(2, "b", "1"), histCommit(2),
			histScan(1, &lo, &hi, kv("b", "1")), histCommit(1),
		}
		requireAnomaly(t, CheckHistory(hist, Serializable), AnomalyPhantomRead)
		requireNoAnomaly(t, CheckHistory(hist, ReadCommitted))
	})

	t.Run("read_skew", func(t *testing.T) {
		hist := []HistoryEvent{
			histBegin(1), histRead(1, "a", false, ""),
			histBegin(2), histWrite(2, "b", "1"), histCommit(2),
			histRead(1, "b", true, "1"), histCommit(1),
		}
		requireAnomaly(t, CheckHistory(hist, RepeatableRead), AnomalyReadSkew)
	})

	t.Run("write_write_conflict", func(t *testing.T) {
		hist := []HistoryEvent{
			histBegin(1), histBegin(2),
			histWrite(1, "x", "1"), histWrite(2, "x", "2"),
			histCommit(1), histCommit(2),
		}
		requireAnomaly(t, CheckHistory(hist, RepeatableRead), AnomalyWriteConflict)
	})

	t.Run("serialization_cycle_write_skew", func(t *testing.T) {
		hist := []HistoryEvent{
			histBegin(4), histWrite(4, "a", "0"), histWrite(4, "b", "0"), histCommit(4),
			histBegin(1), histRead(1, "a", true, "0"), histRead(1, "b", true, "0"), histWrite(1, "a", "1"),
			histBegin(2), histRead(2, "a", true, "0"), histRead(2, "b", true, "0"), histWrite(2, "b", "1"),
			histCommit(1), histCommit(2),
		}
		requireAnomaly(t, CheckHistory(hist, Serializable), AnomalySerializationCycle)
		requireNoAnomaly(t, CheckHistory(hist, RepeatableRead))
	})

	t.Run("read_committed_melihat_commit_terbaru", func(t *testing.T) {
		hist := []HistoryEvent{
			histBegin(1), histRead(1, "a", false, ""),
			histBegin(2), histWrite(2, "a", "1"), histCommit(2),
			histRead(1, "a", true, "1"), histCommit(1),
		}
		requireNoAnomaly(t, CheckHistory(hist, ReadCommitted))
	})

	t.Run("read_your_writes_dan_savepoint_tidak_direkam", func(t *testing.T) {
		hist := []HistoryEvent{
			histBegin(1), histWrite(1, "a", "1"), histRead(1, "a", true, "1"),
			histDelete(1, "a"), histRead(1, "a", false, ""),
			histCommit(1),
		}
		requireNoAnomaly(t, CheckHistory(hist, Serializable))
	})
}

func TestCheckHistory_scanKonsistenDenganSnapshotDanTulisanLokal(t *testing.T) {
	lo, hi := "a", "z"
	clean := []HistoryEvent{
		histBegin(1),
		histWrite(1, "b", "1"), histWrite(1, "d", "1"),
		histScan(1, &lo, &hi, kv("b", "1"), kv("d", "1")),
		histDelete(1, "b"), histWrite(1, "c", "2"),
		histScan(1, &lo, &hi, kv("c", "2"), kv("d", "1")),
		histCommit(1),
	}
	requireNoAnomaly(t, CheckHistory(clean, Serializable))

	// Scan tanpa tulisan lokal yang berubah setelah commit lain adalah phantom.
	anomaly := []HistoryEvent{
		histBegin(1), histScan(1, &lo, &hi, kv("b", "1")),
		histBegin(2), histWrite(2, "c", "2"), histCommit(2),
		histScan(1, &lo, &hi, kv("b", "1"), kv("c", "2")), histCommit(1),
	}
	requireAnomaly(t, CheckHistory(anomaly, Serializable), AnomalyPhantomRead)
}

func TestCheckHistory_historyTidakValid(t *testing.T) {
	if got := CheckHistory(nil, 0); len(got) != 1 || got[0].Kind != AnomalyInvalidHistory {
		t.Fatalf("level tidak dikenal = %v", got)
	}
	cases := []struct {
		name string
		hist []HistoryEvent
	}{
		{"read sebelum begin", []HistoryEvent{histRead(1, "a", false, "")}},
		{"begin ganda", []HistoryEvent{histBegin(1), histBegin(1), histCommit(1)}},
		{"operasi setelah commit", []HistoryEvent{histBegin(1), histCommit(1), histRead(1, "a", false, "")}},
		{"transaksi belum selesai", []HistoryEvent{histBegin(1)}},
		{"txn nol", []HistoryEvent{histBegin(0)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireAnomaly(t, CheckHistory(tc.hist, RepeatableRead), AnomalyInvalidHistory)
		})
	}
}

type activeHistTxn struct {
	id uint64
	tx *Txn
}

type historyRunner struct {
	t      *testing.T
	m      *Manager
	events []HistoryEvent
	nextID uint64
}

func (r *historyRunner) begin(level IsolationLevel) activeHistTxn {
	r.t.Helper()
	tx, err := r.m.BeginWithIsolation(level)
	if err != nil {
		r.t.Fatalf("BeginWithIsolation(%s): %v", level, err)
	}
	r.nextID++
	id := r.nextID
	r.events = append(r.events, histBegin(id))
	return activeHistTxn{id: id, tx: tx}
}

func (r *historyRunner) get(a activeHistTxn, key string) {
	r.t.Helper()
	val, err := a.tx.Get([]byte(key))
	found := true
	if errors.Is(err, mvcc.ErrNotFound) {
		found = false
	} else if err != nil {
		r.t.Fatalf("Get(%q): %v", key, err)
	}
	r.events = append(r.events, histRead(a.id, key, found, string(val)))
}

func (r *historyRunner) set(a activeHistTxn, key, val string) {
	r.t.Helper()
	if err := a.tx.Set([]byte(key), []byte(val)); err != nil {
		r.t.Fatalf("Set(%q): %v", key, err)
	}
	r.events = append(r.events, histWrite(a.id, key, val))
}

func (r *historyRunner) del(a activeHistTxn, key string) {
	r.t.Helper()
	if err := a.tx.Delete([]byte(key)); err != nil {
		r.t.Fatalf("Delete(%q): %v", key, err)
	}
	r.events = append(r.events, histDelete(a.id, key))
}

func (r *historyRunner) scan(a activeHistTxn, lower, upper []byte) {
	r.t.Helper()
	rows, err := a.tx.Scan(lower, upper)
	if err != nil {
		r.t.Fatalf("Scan: %v", err)
	}
	copied := make([]mvcc.KeyValue, len(rows))
	for i, row := range rows {
		copied[i] = mvcc.KeyValue{Key: append([]byte(nil), row.Key...), Value: append([]byte(nil), row.Value...)}
	}
	ev := HistoryEvent{Kind: EventScan, Txn: a.id, Rows: copied}
	if lower != nil {
		ev.Lower = append([]byte(nil), lower...)
	}
	if upper != nil {
		ev.Upper = append([]byte(nil), upper...)
	}
	r.events = append(r.events, ev)
}

func (r *historyRunner) finish(a activeHistTxn, commit bool) {
	r.t.Helper()
	if !commit {
		a.tx.Rollback()
		r.events = append(r.events, histAbort(a.id))
		return
	}
	err := a.tx.Commit()
	if err == nil {
		r.events = append(r.events, histCommit(a.id))
		return
	}
	if errors.Is(err, ErrWriteConflict) || errors.Is(err, ErrSerializationFailure) {
		r.events = append(r.events, histAbort(a.id))
		return
	}
	r.t.Fatalf("Commit: %v", err)
}

func TestTxn_randomHistorySesuaiLevelIsolasi(t *testing.T) {
	levels := []IsolationLevel{ReadCommitted, RepeatableRead, Serializable}
	seeds := []uint64{11, 22, 33}
	keys := []string{"a", "b", "c", "d", "e"}
	for _, level := range levels {
		for _, seed := range seeds {
			t.Run(fmt.Sprintf("%s_seed_%d", level, seed), func(t *testing.T) {
				sim := env.NewSim(seed)
				sim.Advance(1)
				m := NewManager(mvcc.NewClock(sim.Clock()))
				rnd := env.NewRand(seed)
				runner := &historyRunner{t: t, m: m}
				var active []activeHistTxn

				// Seed state ikut direkam sebagai transaksi biasa.
				seedTx := runner.begin(level)
				for _, k := range keys {
					runner.set(seedTx, k, "seed")
				}
				runner.finish(seedTx, true)

				for step := 0; step < 180; step++ {
					if len(active) == 0 || (len(active) < 4 && rnd.Intn(3) == 0) {
						active = append(active, runner.begin(level))
						continue
					}
					idx := rnd.Intn(len(active))
					tx := active[idx]
					switch op := rnd.Intn(10); {
					case op < 2:
						runner.get(tx, keys[rnd.Intn(len(keys))])
					case op < 3:
						var lower, upper []byte
						start := rnd.Intn(len(keys) + 1)
						end := rnd.Intn(len(keys) + 1)
						if start > 0 && rnd.Intn(2) == 0 {
							lower = []byte(keys[start-1])
						}
						if end > 0 && start < end {
							upper = []byte(keys[end-1])
						}
						runner.scan(tx, lower, upper)
					case op < 6:
						runner.set(tx, keys[rnd.Intn(len(keys))], fmt.Sprintf("v-%d-%d", step, rnd.Intn(1000)))
					case op < 7:
						runner.del(tx, keys[rnd.Intn(len(keys))])
					case op < 9:
						runner.finish(tx, true)
						active = append(active[:idx], active[idx+1:]...)
					default:
						runner.finish(tx, false)
						active = append(active[:idx], active[idx+1:]...)
					}
					if rnd.Intn(10) == 0 {
						if _, err := m.GC(); err != nil {
							t.Fatalf("GC: %v", err)
						}
					}
				}
				for _, tx := range active {
					runner.finish(tx, true)
				}
				anomalies := CheckHistory(runner.events, level)
				requireNoAnomaly(t, anomalies)
			})
		}
	}
}
