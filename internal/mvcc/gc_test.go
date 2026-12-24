package mvcc

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
)

func TestStore_gcMempertahankanSnapshotDanMembuangVersiLama(t *testing.T) {
	s := NewStore()
	c1 := tsOf(t, 10, 0)
	c2 := tsOf(t, 11, 0)
	c3 := tsOf(t, 12, 0)
	c4 := tsOf(t, 13, 0)
	mustCommitStore := func(ts Timestamp, muts ...Mutation) {
		t.Helper()
		if err := s.Commit(ts, muts); err != nil {
			t.Fatal(err)
		}
	}
	mustCommitStore(c1,
		Put([]byte("a"), []byte("a1")),
		Put([]byte("b"), []byte("b1")),
	)
	mustCommitStore(c2,
		Put([]byte("a"), []byte("a2")),
		Delete([]byte("b")),
		Put([]byte("c"), []byte("c2")),
	)
	mustCommitStore(c3, Put([]byte("a"), []byte("a3")))
	mustCommitStore(c4,
		Delete([]byte("a")),
		Put([]byte("b"), []byte("b4")),
	)

	snap2, release2, err := s.SnapshotAtPinned(c2)
	if err != nil {
		t.Fatal(err)
	}
	if s.Watermark() != c2 {
		t.Fatalf("Watermark = %s, mau %s", s.Watermark(), c2)
	}
	stats, err := s.GC()
	if err != nil {
		t.Fatal(err)
	}
	if stats.Watermark != c2 || stats.VersionsRemoved != 3 || stats.KeysCompacted != 2 || stats.KeysRemoved != 0 {
		t.Fatalf("GC stats = %+v, mau watermark=%s removed=3 compacted=2", stats, c2)
	}
	if s.GCWatermark() != c2 {
		t.Fatalf("GCWatermark = %s, mau %s", s.GCWatermark(), c2)
	}

	if got, err := snap2.Get([]byte("a")); err != nil || string(got) != "a2" {
		t.Fatalf("snap2 a = %q, %v; mau a2", got, err)
	}
	if _, err := snap2.Get([]byte("b")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("snap2 b = %v, mau ErrNotFound", err)
	}
	if got, err := snap2.Get([]byte("c")); err != nil || string(got) != "c2" {
		t.Fatalf("snap2 c = %q, %v; mau c2", got, err)
	}
	if _, err := s.SnapshotAt(c1); !errors.Is(err, ErrSnapshotTooOld) {
		t.Fatalf("SnapshotAt(c1) = %v, mau ErrSnapshotTooOld", err)
	}
	if _, err := s.Pin(c1); !errors.Is(err, ErrSnapshotTooOld) {
		t.Fatalf("Pin(c1) = %v, mau ErrSnapshotTooOld", err)
	}
	if _, err := s.SnapshotAt(c2); err != nil {
		t.Fatalf("SnapshotAt(c2) = %v", err)
	}

	histA := s.History([]byte("a"))
	wantA := []Timestamp{c2, c3, c4}
	if len(histA) != len(wantA) {
		t.Fatalf("History(a) = %#v, mau timestamp %v", histA, wantA)
	}
	for i, ts := range wantA {
		if histA[i].Timestamp != ts {
			t.Fatalf("History(a)[%d] = %s, mau %s", i, histA[i].Timestamp, ts)
		}
	}
	histB := s.History([]byte("b"))
	if len(histB) != 1 || histB[0].Timestamp != c4 || string(histB[0].Value) != "b4" {
		t.Fatalf("History(b) = %#v, mau hanya b4 di %s", histB, c4)
	}

	if stats2, err := s.GCTo(c2); err != nil || stats2.VersionsRemoved != 0 || stats2.Watermark != c2 {
		t.Fatalf("GCTo(c2) ulang = %+v, %v", stats2, err)
	}
	if _, err := s.GCTo(c1); !errors.Is(err, ErrWatermarkRewind) {
		t.Fatalf("GCTo(c1) = %v, mau ErrWatermarkRewind", err)
	}
	if _, err := s.GCTo(tsOf(t, 99, 0)); !errors.Is(err, ErrWatermarkFuture) {
		t.Fatalf("GCTo(masa depan) = %v, mau ErrWatermarkFuture", err)
	}

	release2()
	release2() // release idempoten
	if s.Watermark() != c4 {
		t.Fatalf("Watermark setelah release = %s, mau %s", s.Watermark(), c4)
	}
	stats3, err := s.GC()
	if err != nil {
		t.Fatal(err)
	}
	if stats3.Watermark != c4 || stats3.VersionsRemoved != 3 || stats3.KeysRemoved != 1 {
		t.Fatalf("GC akhir = %+v, mau watermark=%s removed=3 removedKeys=1", stats3, c4)
	}
	if len(s.History([]byte("a"))) != 0 {
		t.Fatalf("History(a) setelah tombstone dipadatkan = %#v", s.History([]byte("a")))
	}
	if _, ok := s.LatestTimestamp([]byte("a")); ok {
		t.Fatal("LatestTimestamp(a) masih ada setelah tombstone dipadatkan")
	}
	cur := s.Snapshot()
	if _, err := cur.Get([]byte("a")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(a) = %v, mau ErrNotFound", err)
	}
	if got, err := cur.Get([]byte("b")); err != nil || string(got) != "b4" {
		t.Fatalf("Get(b) = %q, %v; mau b4", got, err)
	}
	if got, err := cur.Scan(nil, nil); err != nil || len(got) != 2 ||
		string(got[0].Key) != "b" || string(got[1].Key) != "c" {
		t.Fatalf("Scan = %#v, %v; mau b,c", got, err)
	}

	// Kunci yang tombstone-nya sudah dibuang dapat ditulis lagi.
	c5 := tsOf(t, 14, 0)
	mustCommitStore(c5, Put([]byte("a"), []byte("a5")))
	if got, err := s.Snapshot().Get([]byte("a")); err != nil || string(got) != "a5" {
		t.Fatalf("Get(a) baru = %q, %v; mau a5", got, err)
	}
}

func TestStore_gcMempertahankanSnapshotHistorisTerpin(t *testing.T) {
	s := NewStore()
	c1 := tsOf(t, 20, 0)
	c2 := tsOf(t, 21, 0)
	c3 := tsOf(t, 22, 0)
	if err := s.Commit(c1, []Mutation{Put([]byte("k"), []byte("v1"))}); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(c2, []Mutation{Delete([]byte("k"))}); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(c3, []Mutation{Put([]byte("k"), []byte("v3"))}); err != nil {
		t.Fatal(err)
	}
	mid, err := s.SnapshotAt(tsOf(t, 20, 5))
	if err != nil {
		t.Fatal(err)
	}
	release, err := s.Pin(mid.Timestamp())
	if err != nil {
		t.Fatal(err)
	}
	if stats, err := s.GC(); err != nil || stats.Watermark != mid.Timestamp() {
		t.Fatalf("GC = %+v, %v; mau watermark %s", stats, err, mid.Timestamp())
	}
	if got, err := mid.Get([]byte("k")); err != nil || string(got) != "v1" {
		t.Fatalf("snapshot historis = %q, %v; mau v1", got, err)
	}
	if _, err := mid.Get([]byte("k")); err != nil {
		t.Fatalf("baca ulang snapshot historis = %v", err)
	}
	release()

	snap, release2, err := s.SnapshotAtPinned(c3)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Timestamp() != c3 {
		t.Fatalf("SnapshotAtPinned timestamp = %s, mau %s", snap.Timestamp(), c3)
	}
	c4 := tsOf(t, 23, 0)
	if err := s.Commit(c4, []Mutation{Put([]byte("k"), []byte("v4"))}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GCTo(c4); !errors.Is(err, ErrWatermarkPinned) {
		t.Fatalf("GCTo melampaui pin = %v, mau ErrWatermarkPinned", err)
	}
	if got, err := snap.Get([]byte("k")); err != nil || string(got) != "v3" {
		t.Fatalf("snapshot c3 setelah commit c4 = %q, %v; mau v3", got, err)
	}
	release2()

	stats, err := s.GC()
	if err != nil || stats.Watermark != c4 {
		t.Fatalf("GC akhir = %+v, %v; mau watermark %s", stats, err, c4)
	}
	if got, err := s.Snapshot().Get([]byte("k")); err != nil || string(got) != "v4" {
		t.Fatalf("nilai terkini = %q, %v; mau v4", got, err)
	}
}

func TestStore_gc_validasiPinDanWatermark(t *testing.T) {
	s := NewStore()
	if stats, err := s.GC(); err != nil || stats.Watermark != 0 || stats.VersionsRemoved != 0 {
		t.Fatalf("GC kosong = %+v, %v", stats, err)
	}
	if s.Watermark() != 0 || s.GCWatermark() != 0 {
		t.Fatalf("watermark store kosong = %s/%s", s.Watermark(), s.GCWatermark())
	}
	c1 := tsOf(t, 30, 0)
	if _, err := s.Pin(c1); !errors.Is(err, ErrSnapshotFuture) {
		t.Fatalf("Pin masa depan = %v, mau ErrSnapshotFuture", err)
	}
	if err := s.Commit(c1, []Mutation{Put([]byte("a"), []byte("1"))}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GCTo(tsOf(t, 31, 0)); !errors.Is(err, ErrWatermarkFuture) {
		t.Fatalf("GCTo masa depan = %v, mau ErrWatermarkFuture", err)
	}
	rel, err := s.Pin(c1)
	if err != nil {
		t.Fatal(err)
	}
	if s.Watermark() != c1 {
		t.Fatalf("Watermark = %s, mau %s", s.Watermark(), c1)
	}
	if stats, err := s.GC(); err != nil || stats.Watermark != c1 || stats.VersionsRemoved != 0 {
		t.Fatalf("GC pada pin = %+v, %v", stats, err)
	}
	rel()
	if s.Watermark() != c1 {
		t.Fatalf("Watermark tanpa pin = %s, mau %s", s.Watermark(), c1)
	}
}

func TestStore_gc_compactionFilterTable(t *testing.T) {
	ts := func(n uint64) Timestamp { return tsOf(t, n, 0) }
	val := func(n uint64) Version { return Version{Timestamp: ts(n), Value: []byte(fmt.Sprintf("v%d", n))} }
	del := func(n uint64) Version { return Version{Timestamp: ts(n), Deleted: true} }

	cases := []struct {
		name    string
		vs      []Version
		wm      Timestamp
		want    []Version
		removed int
	}{
		{
			name: "nilai tunggal di watermark tetap",
			vs:   []Version{val(1)}, wm: ts(1),
			want: []Version{val(1)},
		},
		{
			name: "nilai lama sebelum watermark dibuang",
			vs:   []Version{val(1), val(2)}, wm: ts(2),
			want: []Version{val(2)}, removed: 1,
		},
		{
			name: "tombstone tunggal dibuang",
			vs:   []Version{del(1)}, wm: ts(1),
			want: nil, removed: 1,
		},
		{
			name: "tombstone beruntun sebelum nilai dibuang",
			vs:   []Version{del(1), del(2), val(3)}, wm: ts(2),
			want: []Version{val(3)}, removed: 2,
		},
		{
			name: "tombstone yang menutupi nilai dipertahankan",
			vs:   []Version{val(1), del(2)}, wm: ts(1),
			want: []Version{val(1), del(2)},
		},
		{
			name: "tombstone basis menghapus padanan lama",
			vs:   []Version{val(1), del(2)}, wm: ts(2),
			want: nil, removed: 2,
		},
		{
			name: "tombstone basis lalu nilai baru",
			vs:   []Version{val(1), del(2), val(3)}, wm: ts(2),
			want: []Version{val(3)}, removed: 2,
		},
		{
			name: "nilai semua versi setelah watermark dipertahankan",
			vs:   []Version{val(1), del(2), val(3), del(4), val(5)}, wm: ts(1),
			want: []Version{val(1), del(2), val(3), del(4), val(5)},
		},
		{
			name: "transisi setelah watermark kosong tetap",
			vs:   []Version{del(1), del(2), val(3), del(4), val(5)}, wm: ts(2),
			want: []Version{val(3), del(4), val(5)}, removed: 2,
		},
		{
			name: "semua versi setelah watermark dan tombstone di depan",
			vs:   []Version{del(1), val(2), del(3)}, wm: ts(0),
			want: []Version{val(2), del(3)}, removed: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, removed := compactVersions(tc.vs, tc.wm)
			if removed != tc.removed {
				t.Fatalf("removed = %d, mau %d", removed, tc.removed)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("kept = %#v, mau %#v", got, tc.want)
			}
			for i := range got {
				if got[i].Timestamp != tc.want[i].Timestamp || got[i].Deleted != tc.want[i].Deleted ||
					!bytes.Equal(got[i].Value, tc.want[i].Value) {
					t.Fatalf("kept[%d] = %#v, mau %#v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestStore_gc_modelAcakDenganPin(t *testing.T) {
	sim := env.NewSim(9917)
	clock := NewClock(sim.Clock())
	store := NewStore()
	history := make(map[string][]Version)
	keys := []string{"a", "b", "c", "d", "e"}
	rnd := env.NewRand(9917)

	type pinnedSnap struct {
		snap    *Snapshot
		release func()
	}
	var pinned []pinnedSnap
	releaseAll := func() {
		for _, p := range pinned {
			p.release()
		}
		pinned = nil
	}
	defer releaseAll()

	for iter := 0; iter < 250; iter++ {
		sim.Advance(time.Duration(rnd.Intn(3)) * time.Millisecond)
		commitTS, err := clock.Now()
		if err != nil {
			t.Fatal(err)
		}
		n := 1 + rnd.Intn(4)
		mutations := make([]Mutation, 0, n)
		last := make(map[string]Version, n)
		for i := 0; i < n; i++ {
			key := keys[rnd.Intn(len(keys))]
			if rnd.Intn(3) == 0 {
				mutations = append(mutations, Delete([]byte(key)))
				last[key] = Version{Timestamp: commitTS, Deleted: true}
			} else {
				val := []byte(fmt.Sprintf("v-%d-%d", iter, i))
				mutations = append(mutations, Put([]byte(key), val))
				last[key] = Version{Timestamp: commitTS, Value: val}
			}
		}
		if err := store.Commit(commitTS, mutations); err != nil {
			t.Fatal(err)
		}
		for key, v := range last {
			history[key] = append(history[key], v)
		}

		switch rnd.Intn(4) {
		case 0:
			snap, release, err := store.SnapshotPinned()
			if err != nil {
				t.Fatalf("iter %d SnapshotPinned: %v", iter, err)
			}
			pinned = append(pinned, pinnedSnap{snap: snap, release: release})
		case 1:
			if len(pinned) > 0 {
				i := rnd.Intn(len(pinned))
				pinned[i].release()
				pinned = append(pinned[:i], pinned[i+1:]...)
			}
		case 2:
			if _, err := store.GC(); err != nil {
				t.Fatalf("iter %d GC: %v", iter, err)
			}
		}
		for _, p := range pinned {
			verifySnapshotModel(t, p.snap, history, keys)
		}
		// Snapshot baru selalu dapat membaca state terkini yang benar.
		cur := store.Snapshot()
		verifySnapshotModel(t, cur, history, keys)
	}

	releaseAll()
	stats, err := store.GC()
	if err != nil {
		t.Fatal(err)
	}
	if stats.Watermark != store.LastCommit() {
		t.Fatalf("watermark akhir = %s, mau %s", stats.Watermark, store.LastCommit())
	}
	verifySnapshotModel(t, store.Snapshot(), history, keys)
	// Semua snapshot historis di bawah watermark harus ditolak.
	if stats.Watermark > 0 {
		if _, err := store.SnapshotAt(Timestamp(1)); !errors.Is(err, ErrSnapshotTooOld) {
			t.Fatalf("SnapshotAt lama setelah GC = %v, mau ErrSnapshotTooOld", err)
		}
	}
}

func TestStore_gc_konkurenPinDenganCommit(t *testing.T) {
	sim := env.NewSim(771)
	clock := NewClock(sim.Clock())
	store := NewStore()
	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	// Penulis: selalu menimpa kunci yang sama agar versi lama menumpuk.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 400; i++ {
			ts, err := clock.Now()
			if err != nil {
				errCh <- err
				return
			}
			key := fmt.Sprintf("k%d", i%3)
			if err := store.Commit(ts, []Mutation{Put([]byte(key), []byte(fmt.Sprintf("%d", i)))}); err != nil {
				errCh <- err
				return
			}
		}
	}()

	// Pembaca: ambil snapshot terpin, baca ulang, lalu release.
	wg.Add(2)
	for g := 0; g < 2; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < 150; i++ {
				snap, release, err := store.SnapshotPinned()
				if err != nil {
					errCh <- err
					return
				}
				rows, err := snap.Scan(nil, nil)
				if err != nil {
					errCh <- err
					release()
					return
				}
				rows2, err := snap.Scan(nil, nil)
				if err != nil {
					errCh <- err
					release()
					return
				}
				if len(rows) != len(rows2) {
					errCh <- fmt.Errorf("snapshot %s berubah: %d -> %d", snap.Timestamp(), len(rows), len(rows2))
					release()
					return
				}
				for j := range rows {
					if !bytes.Equal(rows[j].Key, rows2[j].Key) || !bytes.Equal(rows[j].Value, rows2[j].Value) {
						errCh <- fmt.Errorf("snapshot %s berubah pada %d", snap.Timestamp(), j)
						release()
						return
					}
				}
				release()
			}
		}()
	}

	// GC terus mencoba maju selama penulis/pembaca berjalan.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			if _, err := store.GC(); err != nil {
				errCh <- err
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

// Pastikan urutan kunci hasil Scan tetap deterministik setelah GC.
func TestStore_gc_scanTerurut(t *testing.T) {
	s := NewStore()
	c1 := tsOf(t, 50, 0)
	c2 := tsOf(t, 51, 0)
	if err := s.Commit(c1, []Mutation{
		Put([]byte("b"), []byte("1")),
		Put([]byte("a"), []byte("1")),
		Put([]byte("c"), []byte("1")),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(c2, []Mutation{
		Put([]byte("b"), []byte("2")),
		Delete([]byte("a")),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GC(); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Snapshot().Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(rows))
	for _, kv := range rows {
		got = append(got, string(kv.Key))
	}
	want := []string{"b", "c"}
	if len(got) != len(want) {
		t.Fatalf("Scan = %v, mau %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Scan = %v, mau %v", got, want)
		}
	}
	keys := make([]string, 0, len(s.versions))
	for k := range s.versions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if !sort.StringsAreSorted(keys) {
		t.Fatalf("kunci store tidak terurut: %v", keys)
	}
}
