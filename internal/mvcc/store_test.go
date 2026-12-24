package mvcc

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
)

func tsOf(t *testing.T, physical uint64, logical uint16) Timestamp {
	t.Helper()
	ts, err := MakeTimestamp(physical, logical)
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func TestStore_commitDanSnapshot_versiTerlihatSesuaiTimestamp(t *testing.T) {
	s := NewStore()
	if got := s.LastCommit(); got != 0 {
		t.Fatalf("LastCommit kosong = %s", got)
	}
	empty := s.Snapshot()
	if empty.Timestamp() != 0 {
		t.Fatalf("Timestamp snapshot kosong = %s", empty.Timestamp())
	}
	if _, err := empty.Get([]byte("a")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get kosong = %v, mau ErrNotFound", err)
	}
	if got, err := empty.Scan(nil, nil); err != nil || len(got) != 0 {
		t.Fatalf("Scan kosong = %v, %v", got, err)
	}

	c1 := tsOf(t, 100, 0)
	if err := s.Commit(c1, []Mutation{
		Put([]byte("a"), []byte("1")),
		Put([]byte("b"), []byte("2")),
		Put([]byte("c"), []byte("3")),
	}); err != nil {
		t.Fatal(err)
	}
	s1 := s.Snapshot()
	if s1.Timestamp() != c1 {
		t.Fatalf("s1.Timestamp = %s, mau %s", s1.Timestamp(), c1)
	}

	c2 := tsOf(t, 101, 0)
	if err := s.Commit(c2, []Mutation{
		Put([]byte("a"), []byte("10")),
		Delete([]byte("b")),
		Put([]byte("d"), []byte("4")),
	}); err != nil {
		t.Fatal(err)
	}
	s2 := s.Snapshot()

	checkGet := func(snapshot *Snapshot, key, want string) {
		t.Helper()
		got, err := snapshot.Get([]byte(key))
		if want == "" {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get(%q) = %q, %v; mau ErrNotFound", key, got, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("Get(%q) error: %v", key, err)
		}
		if string(got) != want {
			t.Fatalf("Get(%q) = %q, mau %q", key, got, want)
		}
	}
	checkGet(s1, "a", "1")
	checkGet(s1, "b", "2")
	checkGet(s1, "c", "3")
	checkGet(s1, "d", "")
	checkGet(s2, "a", "10")
	checkGet(s2, "b", "")
	checkGet(s2, "c", "3")
	checkGet(s2, "d", "4")

	// Snapshot historis di antara dua commit melihat state commit pertama.
	mid, err := s.SnapshotAt(tsOf(t, 100, 5))
	if err != nil {
		t.Fatal(err)
	}
	checkGet(mid, "a", "1")
	checkGet(mid, "b", "2")
	checkGet(mid, "d", "")

	c3 := tsOf(t, 102, 0)
	if err := s.Commit(c3, []Mutation{
		Delete([]byte("a")),
		Put([]byte("c"), []byte("30")),
	}); err != nil {
		t.Fatal(err)
	}
	s3 := s.Snapshot()
	checkGet(s1, "a", "1")
	checkGet(s1, "b", "2")
	checkGet(s2, "a", "10")
	checkGet(s2, "b", "")
	checkGet(s3, "a", "")
	checkGet(s3, "c", "30")
	checkGet(s3, "d", "4")

	if _, err := s.SnapshotAt(tsOf(t, 102, 1)); !errors.Is(err, ErrSnapshotFuture) {
		t.Fatalf("SnapshotAt masa depan = %v, mau ErrSnapshotFuture", err)
	}

	if got := s.LastCommit(); got != c3 {
		t.Fatalf("LastCommit = %s, mau %s", got, c3)
	}
	if got, ok := s.LatestTimestamp([]byte("a")); !ok || got != c3 {
		t.Fatalf("LatestTimestamp(a) = %s, %v", got, ok)
	}
	if got, ok := s.LatestTimestamp([]byte("tidak-ada")); ok || got != 0 {
		t.Fatalf("LatestTimestamp(tidak-ada) = %s, %v", got, ok)
	}
	hist := s.History([]byte("a"))
	wantHist := []Version{
		{Timestamp: c1, Value: []byte("1")},
		{Timestamp: c2, Value: []byte("10")},
		{Timestamp: c3, Deleted: true},
	}
	if !reflect.DeepEqual(hist, wantHist) {
		t.Fatalf("History(a) = %#v, mau %#v", hist, wantHist)
	}
}

func TestStore_commit_validasiDanAtomik(t *testing.T) {
	s := NewStore()
	c1 := tsOf(t, 10, 0)
	if err := s.Commit(0, []Mutation{Put([]byte("a"), []byte("1"))}); !errors.Is(err, ErrTimestampOrder) {
		t.Fatalf("commit ts nol = %v, mau ErrTimestampOrder", err)
	}
	if err := s.Commit(c1, nil); err != nil {
		t.Fatalf("batch kosong = %v", err)
	}
	if s.LastCommit() != 0 {
		t.Fatalf("batch kosong mengubah LastCommit = %s", s.LastCommit())
	}

	if err := s.Commit(c1, []Mutation{Put([]byte("a"), []byte("1"))}); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(c1, []Mutation{Put([]byte("a"), []byte("2"))}); !errors.Is(err, ErrTimestampOrder) {
		t.Fatalf("commit ts sama = %v, mau ErrTimestampOrder", err)
	}
	if err := s.Commit(tsOf(t, 9, 0), []Mutation{Put([]byte("a"), []byte("2"))}); !errors.Is(err, ErrTimestampOrder) {
		t.Fatalf("commit ts turun = %v, mau ErrTimestampOrder", err)
	}

	// Mutasi kedua tidak valid: mutasi pertama tidak boleh diterapkan.
	bad := tsOf(t, 11, 0)
	err := s.Commit(bad, []Mutation{
		Put([]byte("a"), []byte("2")),
		Put(nil, []byte("x")),
	})
	if !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("commit kunci kosong = %v, mau ErrEmptyKey", err)
	}
	if s.LastCommit() != c1 {
		t.Fatalf("LastCommit berubah setelah commit gagal: %s", s.LastCommit())
	}
	snap := s.Snapshot()
	if got, _ := snap.Get([]byte("a")); string(got) != "1" {
		t.Fatalf("a = %q setelah commit gagal, mau 1", got)
	}
	if _, err := snap.Get(nil); !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("Get kunci kosong = %v, mau ErrEmptyKey", err)
	}

	// Kunci duplikat dalam satu batch: mutasi terakhir menang.
	c2 := tsOf(t, 12, 0)
	if err := s.Commit(c2, []Mutation{
		Put([]byte("x"), []byte("1")),
		Delete([]byte("x")),
		Put([]byte("x"), []byte("3")),
		Put([]byte("y"), []byte("y1")),
		Put([]byte("y"), []byte("y2")),
	}); err != nil {
		t.Fatal(err)
	}
	snap = s.Snapshot()
	if got, err := snap.Get([]byte("x")); err != nil || string(got) != "3" {
		t.Fatalf("x = %q, %v; mau 3", got, err)
	}
	if got, err := snap.Get([]byte("y")); err != nil || string(got) != "y2" {
		t.Fatalf("y = %q, %v; mau y2", got, err)
	}
	if hist := s.History([]byte("x")); len(hist) != 1 || hist[0].Timestamp != c2 {
		t.Fatalf("History(x) = %#v, mau satu versi di %s", hist, c2)
	}
}

func TestStore_scan_rentangDanUrutan(t *testing.T) {
	s := NewStore()
	c1 := tsOf(t, 10, 0)
	if err := s.Commit(c1, []Mutation{
		Put([]byte("b"), []byte("2")),
		Put([]byte("a"), []byte("1")),
		Put([]byte("d"), []byte("4")),
		Put([]byte("c"), []byte("3")),
		Put([]byte("e"), []byte("5")),
	}); err != nil {
		t.Fatal(err)
	}
	oldSnap := s.Snapshot()
	c2 := tsOf(t, 11, 0)
	if err := s.Commit(c2, []Mutation{
		Delete([]byte("b")),
		Put([]byte("c"), []byte("33")),
		Put([]byte("f"), []byte("6")),
	}); err != nil {
		t.Fatal(err)
	}
	snap := s.Snapshot()

	cases := []struct {
		name  string
		s     *Snapshot
		lower string
		upper string
		want  []KeyValue
	}{
		{"semua", snap, "", "", []KeyValue{
			{Key: []byte("a"), Value: []byte("1")},
			{Key: []byte("c"), Value: []byte("33")},
			{Key: []byte("d"), Value: []byte("4")},
			{Key: []byte("e"), Value: []byte("5")},
			{Key: []byte("f"), Value: []byte("6")},
		}},
		{"batas bawah inklusif atas eksklusif", snap, "b", "e", []KeyValue{
			{Key: []byte("c"), Value: []byte("33")},
			{Key: []byte("d"), Value: []byte("4")},
		}},
		{"tanpa batas bawah", snap, "", "c", []KeyValue{
			{Key: []byte("a"), Value: []byte("1")},
		}},
		{"tanpa batas atas", snap, "e", "", []KeyValue{
			{Key: []byte("e"), Value: []byte("5")},
			{Key: []byte("f"), Value: []byte("6")},
		}},
		{"rentang kosong", snap, "c", "c", nil},
		{"rentang terbalik", snap, "e", "b", nil},
		{"snapshot lama", oldSnap, "", "", []KeyValue{
			{Key: []byte("a"), Value: []byte("1")},
			{Key: []byte("b"), Value: []byte("2")},
			{Key: []byte("c"), Value: []byte("3")},
			{Key: []byte("d"), Value: []byte("4")},
			{Key: []byte("e"), Value: []byte("5")},
		}},
	}
	var nilLower, nilUpper []byte
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lower, upper := nilLower, nilUpper
			if tc.lower != "" {
				lower = []byte(tc.lower)
			}
			if tc.upper != "" {
				upper = []byte(tc.upper)
			}
			got, err := tc.s.Scan(lower, upper)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("Scan = %#v, mau %#v", got, tc.want)
			}
			for i := range got {
				if !bytes.Equal(got[i].Key, tc.want[i].Key) || !bytes.Equal(got[i].Value, tc.want[i].Value) {
					t.Fatalf("Scan[%d] = %q=%q, mau %q=%q",
						i, got[i].Key, got[i].Value, tc.want[i].Key, tc.want[i].Value)
				}
			}
		})
	}
}

func TestStore_salinanDefensif(t *testing.T) {
	s := NewStore()
	key := []byte("kunci")
	value := []byte("nilai")
	if err := s.Commit(tsOf(t, 1, 0), []Mutation{Put(key, value)}); err != nil {
		t.Fatal(err)
	}
	key[0] = 'X'
	value[0] = 'Y'

	snap := s.Snapshot()
	got, err := snap.Get([]byte("kunci"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "nilai" {
		t.Fatalf("Get setelah input dimutasi = %q, mau nilai", got)
	}
	got[0] = 'Z'
	got2, _ := snap.Get([]byte("kunci"))
	if string(got2) != "nilai" {
		t.Fatalf("Get setelah hasil dimutasi = %q, mau nilai", got2)
	}

	rows, err := snap.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows[0].Key[0] = 'A'
	rows[0].Value[0] = 'B'
	rows2, _ := snap.Scan(nil, nil)
	if string(rows2[0].Key) != "kunci" || string(rows2[0].Value) != "nilai" {
		t.Fatalf("Scan setelah hasil dimutasi = %q=%q", rows2[0].Key, rows2[0].Value)
	}

	hist := s.History([]byte("kunci"))
	hist[0].Value[0] = 'C'
	hist2 := s.History([]byte("kunci"))
	if string(hist2[0].Value) != "nilai" {
		t.Fatalf("History setelah hasil dimutasi = %q", hist2[0].Value)
	}
}

func TestStore_modelAcakSnapshotKonsisten(t *testing.T) {
	sim := env.NewSim(4242)
	clock := NewClock(sim.Clock())
	store := NewStore()
	history := make(map[string][]Version)
	keys := []string{"a", "b", "c", "d", "e"}
	snapshots := []*Snapshot{store.Snapshot()}
	rnd := env.NewRand(4242)

	for iter := 0; iter < 150; iter++ {
		sim.Advance(time.Duration(rnd.Intn(3)) * time.Millisecond)
		commitTS, err := clock.Now()
		if err != nil {
			t.Fatal(err)
		}
		n := rnd.Intn(5)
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
		keysSorted := make([]string, 0, len(last))
		for key := range last {
			keysSorted = append(keysSorted, key)
		}
		sort.Strings(keysSorted)
		for _, key := range keysSorted {
			history[key] = append(history[key], last[key])
		}

		live := store.Snapshot()
		snapshots = append(snapshots, live)
		if len(snapshots) > 8 {
			snapshots = snapshots[len(snapshots)-8:]
		}
		for _, snap := range snapshots {
			verifySnapshotModel(t, snap, history, keys)
		}
	}
}

func verifySnapshotModel(t *testing.T, snap *Snapshot, history map[string][]Version, keys []string) {
	t.Helper()
	for _, key := range keys {
		wantValue, wantOK := visibleModel(history[key], snap.Timestamp())
		got, err := snap.Get([]byte(key))
		if !wantOK {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("snap %s Get(%s) = %q, %v; mau ErrNotFound", snap.Timestamp(), key, got, err)
			}
			continue
		}
		if err != nil || string(got) != string(wantValue) {
			t.Fatalf("snap %s Get(%s) = %q, %v; mau %q", snap.Timestamp(), key, got, err, wantValue)
		}
	}
	wantRows := make([]KeyValue, 0, len(keys))
	sortedKeys := append([]string(nil), keys...)
	sort.Strings(sortedKeys)
	for _, key := range sortedKeys {
		if val, ok := visibleModel(history[key], snap.Timestamp()); ok {
			wantRows = append(wantRows, KeyValue{Key: []byte(key), Value: val})
		}
	}
	gotRows, err := snap.Scan(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotRows) != len(wantRows) {
		t.Fatalf("snap %s Scan = %#v, mau %#v", snap.Timestamp(), gotRows, wantRows)
	}
	for i := range gotRows {
		if !bytes.Equal(gotRows[i].Key, wantRows[i].Key) || !bytes.Equal(gotRows[i].Value, wantRows[i].Value) {
			t.Fatalf("snap %s Scan[%d] = %q=%q, mau %q=%q", snap.Timestamp(), i,
				gotRows[i].Key, gotRows[i].Value, wantRows[i].Key, wantRows[i].Value)
		}
	}
}

func visibleModel(history []Version, ts Timestamp) ([]byte, bool) {
	idx := latestVisible(history, ts)
	if idx < 0 || history[idx].Deleted {
		return nil, false
	}
	return history[idx].Value, true
}

func TestStore_konkurenSnapshotImmutability(t *testing.T) {
	clock := NewClock(fixedClock{t: time.UnixMilli(1000).UTC()})
	store := NewStore()
	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				snap := store.Snapshot()
				rows, err := snap.Scan(nil, nil)
				if err != nil {
					errCh <- err
					return
				}
				// Baca ulang snapshot yang sama setelah penulis berjalan.
				for again := 0; again < 3; again++ {
					rows2, err := snap.Scan(nil, nil)
					if err != nil {
						errCh <- err
						return
					}
					if !reflect.DeepEqual(rows, rows2) {
						errCh <- fmt.Errorf("snapshot %s berubah: %v -> %v", snap.Timestamp(), rows, rows2)
						return
					}
				}
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 300; i++ {
			ts, err := clock.Now()
			if err != nil {
				errCh <- err
				return
			}
			key := fmt.Sprintf("k%d", i%17)
			var muts []Mutation
			if i%9 == 0 {
				muts = []Mutation{Delete([]byte(key))}
			} else {
				muts = []Mutation{Put([]byte(key), []byte(fmt.Sprintf("v%d", i)))}
			}
			if err := store.Commit(ts, muts); err != nil {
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
