package sstable

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

func TestCompareInternal_userKeyLaluVersi(t *testing.T) {
	cases := []struct {
		name string
		a, b []byte
		want int
	}{
		{"awalan mendahului", makeIKey("k1", 1, KindValue), makeIKey("k10", 9, KindValue), -1},
		{"awalan dengan 0xFF", makeIKey("k1", 1, KindValue), makeIKey("k1\xff\xff\xff\xff\xff\xff\xff\xff\xff", 1, KindValue), -1},
		{"awalan dengan 0x00", makeIKey("k", 1, KindValue), makeIKey("k\x00", 1, KindValue), -1},
		{"versi baru lebih dulu", makeIKey("k", 9, KindValue), makeIKey("k", 1, KindValue), -1},
		{"kind memutus seri", makeIKey("k", 1, KindValue), makeIKey("k", 1, KindTombstone), -1},
		{"sama", makeIKey("k", 1, KindValue), makeIKey("k", 1, KindValue), 0},
		{"user key kosong", makeIKey("", 1, KindValue), makeIKey("a", 1, KindValue), -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := compareInternal(tc.a, tc.b); got != tc.want {
				t.Fatalf("compare(a, b) = %d, ingin %d", got, tc.want)
			}
			if got := compareInternal(tc.b, tc.a); got != -tc.want {
				t.Fatalf("compare(b, a) = %d, ingin %d", got, -tc.want)
			}
		})
	}
}

// Kunci acak dari alfabet kecil supaya banyak yang saling berawalan; blok
// kecil supaya batas blok dan index ikut teruji.
func TestSSTable_kunciSalingBerawalan_terbacaBenar(t *testing.T) {
	alphabet := []byte{0x00, 'a', 0xFF}
	for seed := int64(0); seed < 20; seed++ {
		r := rand.New(rand.NewSource(seed)) // #nosec G404 -- data uji deterministik
		randKey := func() string {
			k := make([]byte, 1+r.Intn(11))
			for i := range k {
				k[i] = alphabet[r.Intn(len(alphabet))]
			}
			return string(k)
		}
		set := map[string]bool{}
		for len(set) < 400 {
			set[randKey()] = true
		}
		users := make([]string, 0, len(set))
		for u := range set {
			users = append(users, u)
		}
		sort.Strings(users)

		fs := newTestFS(t)
		b, err := OpenBuilder(fs, "p.sst", Options{BlockSize: 64 + r.Intn(512), BitsPerKey: 10})
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range users {
			for _, ts := range []uint64{7, 3} {
				if err := b.Add(makeIKey(u, ts, KindValue), []byte(fmt.Sprintf("%x@%d", u, ts))); err != nil {
					t.Fatalf("seed %d: Add(%x): %v", seed, u, err)
				}
			}
		}
		if _, err := b.Finish(); err != nil {
			t.Fatal(err)
		}
		rd, err := OpenReader(fs, "p.sst")
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		for i := 0; i < 1500; i++ {
			u := randKey()
			snap := []uint64{2, 5, 9}[r.Intn(3)]
			v, _, found, err := rd.GetVisible([]byte(u), snap)
			if err != nil {
				t.Fatal(err)
			}
			want := ""
			if set[u] && snap >= 3 {
				want = fmt.Sprintf("%x@%d", u, map[uint64]int{5: 3, 9: 7}[snap])
			}
			if found != (want != "") || string(v) != want {
				t.Fatalf("seed %d: GetVisible(%x, %d) = %q %v, ingin %q", seed, u, snap, v, found, want)
			}
		}
		it, err := rd.Iter()
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 500; i++ {
			u := randKey()
			at := sort.SearchStrings(users, u)
			if ok := it.Seek(anyVersion(u)); ok != (at < len(users)) {
				t.Fatalf("seed %d: Seek(%x) = %v", seed, u, ok)
			} else if ok && iUser(it.Key()) != users[at] {
				t.Fatalf("seed %d: Seek(%x) di %x, ingin %x", seed, u, iUser(it.Key()), users[at])
			}
		}
		it.Close()
		if err := rd.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSSTable_urutanTurun_ditolak(t *testing.T) {
	b, err := OpenBuilder(newTestFS(t), "x.sst", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Add(makeIKey("k10", 1, KindValue), nil); err != nil {
		t.Fatal(err)
	}
	if err := b.Add(makeIKey("k1", 1, KindValue), nil); err == nil {
		t.Fatal("kunci yang mundur harus ditolak")
	}
}

// testdata/v2-plaintext.bin ditulis oleh kode tag v0.1.0 (format_ver 2,
// BlockSize 64): user000000..user000199 ts=5, lalu "z" dan "z"+0xFF*9.
func TestSSTable_fileV2DariRilis010_tetapTerbaca(t *testing.T) {
	raw, err := os.ReadFile("testdata/v2-plaintext.bin")
	if err != nil {
		t.Fatal(err)
	}
	if v := binary.LittleEndian.Uint16(raw[6:8]); v != 2 {
		t.Fatalf("fixture format_ver = %d, ingin 2", v)
	}
	fs := vfs.NewMem()
	if err := writeTestFile(fs, "v2.sst", raw); err != nil {
		t.Fatal(err)
	}
	r, err := OpenReader(fs, "v2.sst")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	var users []string
	for i := 0; i < 200; i++ {
		users = append(users, fmt.Sprintf("user%06d", i))
	}
	users = append(users, "z", "z"+strings.Repeat("\xff", 9))
	it, err := r.Iter()
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	for i, u := range users {
		if !it.Valid() || !bytes.Equal(it.Key(), makeIKey(u, 5, KindValue)) {
			t.Fatalf("entri %d bukan %q", i, u)
		}
		v, _, found, err := r.GetVisible([]byte(u), 9)
		if err != nil || !found || string(v) != "v-"+u {
			t.Fatalf("GetVisible(%q) = %q %v %v", u, v, found, err)
		}
		it.Next()
	}
	if it.Valid() || it.Err() != nil {
		t.Fatalf("sisa entri tidak terduga, err=%v", it.Err())
	}
	if _, _, found, err := r.GetVisible([]byte("use"), 9); found || err != nil {
		t.Fatalf("awalan yang tidak ada: found=%v err=%v", found, err)
	}
}
