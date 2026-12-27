package memtable

import (
	"fmt"
	"sort"
	"sync"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/env"
)

// model referensi: key → (trailer terbaik → value/tombstone) — versi
// terbatas pada maxTs (simulasi snapshot).
type model struct {
	versi map[string]map[uint64][]byte // nil value = tombstone
}

func (m *model) put(k string, tr uint64, v []byte) {
	if m.versi == nil {
		m.versi = map[string]map[uint64][]byte{}
	}
	if m.versi[k] == nil {
		m.versi[k] = map[uint64][]byte{}
	}
	m.versi[k][tr] = v
}

// best versi terbaru (trailer terkecil).
func (m *model) best(k string) ([]byte, bool) {
	vs, ok := m.versi[k]
	if !ok {
		return nil, false
	}
	var min uint64
	first := true
	for tr := range vs {
		if first || tr < min {
			min, first = tr, false
		}
	}
	return vs[min], true
}

func TestMemtable_addGet_tombstone(t *testing.T) {
	m := New(env.NewRand(7))
	if !m.Empty() {
		t.Fatal("memtable baru harus kosong")
	}
	if err := m.Add([]byte("a"), ^uint64(10), []byte("v10")); err != nil {
		t.Fatal(err)
	}
	if err := m.Add([]byte("a"), ^uint64(20), []byte("v20")); err != nil {
		t.Fatal(err)
	}
	if err := m.Add([]byte("a"), ^uint64(5), []byte("v5")); err != nil {
		t.Fatal(err)
	}
	v, ok := m.Get([]byte("a"))
	if !ok || string(v) != "v20" {
		t.Fatalf("get = %q ok=%v, mau v20", v, ok) // ^20 < ^10 < ^5
	}
	if err := m.Add([]byte("a"), ^uint64(30), nil); err != nil { // delete terbaru
		t.Fatal(err)
	}
	v, ok = m.Get([]byte("a"))
	if !ok || v != nil {
		t.Fatalf("get = %q ok=%v, mau tombstone", v, ok)
	}
	if _, ok := m.Get([]byte("tidak-ada")); ok {
		t.Fatal("key asing tidak boleh ada")
	}
}

func TestMemtable_modelBased_acak(t *testing.T) {
	for _, seed := range []uint64{1, 42, 99, 123456789} {
		m := New(env.NewRand(seed))
		mm := &model{}
		rnd := env.NewRand(seed * 31)
		for i := 0; i < 2000; i++ {
			k := fmt.Sprintf("k%d", rnd.Intn(300))
			tr := ^rnd.Uint64() & 0xFFFF
			switch rnd.Intn(3) {
			case 0: // put
				v := []byte(fmt.Sprintf("v%d", i))
				_ = m.Add([]byte(k), tr, v)
				mm.put(k, tr, v)
			case 1: // delete (tombstone)
				_ = m.Add([]byte(k), tr, nil)
				mm.put(k, tr, nil)
			default: // get + banding model
				want, wok := mm.best(k)
				got, gok := m.Get([]byte(k))
				if wok != gok || string(got) != string(want) {
					t.Fatalf("seed %d i=%d k=%s: got (%q,%v) want (%q,%v)",
						seed, i, k, got, gok, want, wok)
				}
			}
		}
		// drain akhir: semua key dibandingkan
		for k := range mm.versi {
			want, _ := mm.best(k)
			got, gok := m.Get([]byte(k))
			if !gok || string(got) != string(want) {
				t.Fatalf("seed %d drain k=%s: got %q want %q", seed, k, got, want)
			}
		}
	}
}

func TestMemtable_iterator_urutKunciInternal(t *testing.T) {
	m := New(env.NewRand(3))
	// dua key, beberapa versi: urutan = key asc, trailer asc
	type entri struct {
		k  string
		tr uint64
		v  string
	}
	ents := []entri{
		{"b", 5, "b5"}, {"b", 3, "b3"}, {"a", 9, "a9"},
		{"c", 1, "c1"}, {"a", 2, "a2"},
	}
	for _, e := range ents {
		v := []byte(e.v)
		if e.v == "" {
			v = nil
		}
		if err := m.Add([]byte(e.k), e.tr, v); err != nil {
			t.Fatal(err)
		}
	}
	want := []entri{{"a", 2, "a2"}, {"a", 9, "a9"}, {"b", 3, "b3"}, {"b", 5, "b5"}, {"c", 1, "c1"}}
	it := m.Iter()
	var got []entri
	for ; it.Valid(); it.Next() {
		got = append(got, entri{string(it.Key()), it.Trailer(), string(it.Value())})
	}
	if len(got) != len(want) {
		t.Fatalf("panjang %d != %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("posisi %d: got %+v want %+v", i, got[i], want[i])
		}
	}
}

func TestMemtable_iteratorSeekGE(t *testing.T) {
	m := New(env.NewRand(5))
	for _, k := range []string{"a", "b", "d"} {
		for _, tr := range []uint64{1, 3} {
			if err := m.Add([]byte(k), tr, []byte(k)); err != nil {
				t.Fatal(err)
			}
		}
	}
	cases := []struct {
		key  string
		want string
		ok   bool
	}{
		{"", "a", true},
		{"a", "a", true},
		{"aa", "b", true},
		{"b", "b", true},
		{"c", "d", true},
		{"d", "d", true},
		{"e", "", false},
	}
	for _, tc := range cases {
		it := m.IterFrom([]byte(tc.key))
		if got := it.Valid(); got != tc.ok {
			t.Fatalf("key %q: Valid=%v mau %v", tc.key, got, tc.ok)
		}
		if tc.ok && string(it.Key()) != tc.want {
			t.Fatalf("key %q: Key=%q mau %q", tc.key, it.Key(), tc.want)
		}
	}
	// Seek ulang setelah iterator habis harus memposisikan lagi.
	it := m.Iter()
	it.SeekGE([]byte("e"))
	if it.Valid() {
		t.Fatal("seek melewati akhir harus tidak valid")
	}
	if !it.SeekGE([]byte("b")) || string(it.Key()) != "b" {
		t.Fatalf("seek ulang = %v key=%q", it.Valid(), it.Key())
	}
	// Urutan internal: dua versi kunci yang sama tetap muncul berurutan.
	if it.Trailer() != 1 {
		t.Fatalf("trailer pertama=%d mau 1", it.Trailer())
	}
	it.Next()
	if !it.Valid() || string(it.Key()) != "b" || it.Trailer() != 3 {
		t.Fatalf("versi kedua salah: valid=%v key=%q tr=%d", it.Valid(), it.Key(), it.Trailer())
	}
}

func TestMemtable_konkurensi_bacaTulis_race(t *testing.T) {
	m := New(env.NewRand(11))
	var wg sync.WaitGroup
	// penulis tunggal (jalur commit)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			_ = m.Add([]byte(fmt.Sprintf("k%d", i%100)), ^uint64(i), []byte("v"))
		}
	}()
	// pembaca banyak
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				_, _ = m.Get([]byte(fmt.Sprintf("k%d", i%100)))
				it := m.Iter()
				for n := 0; it.Valid() && n < 10; it.Next() {
					n++
				}
			}
		}()
	}
	wg.Wait()
	// drain: 100 key × entri terakhir dari penulis
	for i := 0; i < 100; i++ {
		if _, ok := m.Get([]byte(fmt.Sprintf("k%d", i))); !ok {
			t.Fatalf("k%d hilang setelah tulis selesai", i)
		}
	}
}

func TestMemtable_nilaiBesar_lewatiChunk(t *testing.T) {
	m := New(env.NewRand(5))
	big := make([]byte, 200_000) // > 64 KB chunk
	for i := range big {
		big[i] = byte(i)
	}
	if err := m.Add([]byte("besar"), ^uint64(1), big); err != nil {
		t.Fatal(err)
	}
	// diapit dua kecil untuk memastikan arena tetap konsisten
	if err := m.Add([]byte("aa"), ^uint64(2), []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := m.Add([]byte("zz"), ^uint64(2), []byte("y")); err != nil {
		t.Fatal(err)
	}
	v, ok := m.Get([]byte("besar"))
	if !ok || len(v) != len(big) {
		t.Fatalf("besar: len=%d ok=%v", len(v), ok)
	}
	for i := 0; i < len(big); i += 997 {
		if v[i] != big[i] {
			t.Fatalf("byte %d berubah: %d != %d", i, v[i], big[i])
		}
	}
	if v, _ := m.Get([]byte("aa")); string(v) != "x" {
		t.Fatalf("aa = %q", v)
	}
	if v, _ := m.Get([]byte("zz")); string(v) != "y" {
		t.Fatalf("zz = %q", v)
	}
	// iterator harus tetap urut dengan value besar di tengah
	it := m.Iter()
	var keys []string
	for ; it.Valid(); it.Next() {
		keys = append(keys, string(it.Key()))
	}
	if !sort.StringsAreSorted(keys) {
		t.Fatalf("urutan iterator rusak: %v", keys)
	}
}

func TestMemtable_keyKosong_ditolak(t *testing.T) {
	m := New(nil)
	if err := m.Add(nil, 1, []byte("v")); err == nil {
		t.Fatal("key kosong harus error")
	}
}

func BenchmarkMemtable_add(b *testing.B) {
	m := New(env.NewRand(1))
	key := make([]byte, 16)
	val := make([]byte, 100)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key[0] = byte(i)
		_ = m.Add(key, ^uint64(i), val)
	}
}

func TestMemtable_GetFrom_menyaringVersiBaru(t *testing.T) {
	m := New(env.NewRand(7))
	for _, e := range []struct {
		key, val string
		ts       uint64
	}{{"k", "v3", 3}, {"k", "", 5}, {"k", "v7", 7}, {"k1", "lain", 1}} {
		if err := m.Add([]byte(e.key), ^e.ts, []byte(e.val)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		snap  uint64
		want  string
		found bool
	}{{2, "", false}, {3, "v3", true}, {4, "v3", true}, {5, "", true}, {6, "", true}, {7, "v7", true}, {^uint64(0), "v7", true}} {
		v, found := m.GetFrom([]byte("k"), ^tc.snap)
		if found != tc.found || string(v) != tc.want {
			t.Errorf("snap %d: %q %v, ingin %q %v", tc.snap, v, found, tc.want, tc.found)
		}
	}
}
