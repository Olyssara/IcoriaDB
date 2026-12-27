package kv

import (
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// Regresi ADR-0048: flush gagal bila satu kunci adalah awalan kunci lain.
func TestKV_kunciBerawalan_flushDanBukaUlang(t *testing.T) {
	for _, keys := range [][]string{
		{"k1", "k10"},
		{"a", "ab", "abc"},
		{"k", "k\x00", "k\xff"},
		{"scram/ann", "scram/anna"},
	} {
		t.Run(fmt.Sprintf("%q", keys), func(t *testing.T) {
			opts := &Options{InsecureNoEncryption: true, SyncAlways: true, FS: vfs.NewMem()}
			for round := 0; round < 3; round++ {
				db, err := Open("d", opts)
				if err != nil {
					t.Fatal(err)
				}
				for _, k := range keys {
					if round > 0 {
						if v, err := db.Get([]byte(k)); err != nil || string(v) != fmt.Sprint(k, round-1) {
							t.Fatalf("putaran %d: Get(%q) = %q, %v", round, k, v, err)
						}
					}
					if err := db.Put([]byte(k), []byte(fmt.Sprint(k, round))); err != nil {
						t.Fatal(err)
					}
				}
				if err := db.Close(); err != nil {
					t.Fatalf("putaran %d: Close: %v", round, err)
				}
			}
		})
	}
}

// Operasi acak dibandingkan dengan map, melewati flush, compaction, dan
// buka ulang, dengan kunci yang sering saling berawalan.
func TestKV_kunciBerawalan_samaDenganModel(t *testing.T) {
	alphabet := []byte{0x00, 'a', 0xFF}
	for seed := int64(0); seed < 6; seed++ {
		r := rand.New(rand.NewSource(seed)) // #nosec G404 -- data uji deterministik
		randKey := func() []byte {
			k := make([]byte, 1+r.Intn(11))
			for i := range k {
				k[i] = alphabet[r.Intn(len(alphabet))]
			}
			return k
		}
		opts := &Options{InsecureNoEncryption: true, FS: vfs.NewMem(), MemTableSize: 16 << 10}
		model := map[string]string{}
		db, err := Open("d", opts)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 6000; i++ {
			k := randKey()
			if r.Intn(4) == 0 {
				err = db.Delete(k)
				delete(model, string(k))
			} else {
				v := fmt.Sprintf("%d-%032d", i, i)
				err = db.Put(k, []byte(v))
				model[string(k)] = v
			}
			if err != nil {
				t.Fatalf("seed %d op %d: %v", seed, i, err)
			}
			if i%2000 == 1999 {
				if err := db.Close(); err != nil {
					t.Fatalf("seed %d op %d: Close: %v", seed, i, err)
				}
				if db, err = Open("d", opts); err != nil {
					t.Fatal(err)
				}
			}
			q := randKey()
			want, ok := model[string(q)]
			got, err := db.Get(q)
			if ok && (err != nil || string(got) != want) || !ok && !errors.Is(err, ErrNotFound) {
				t.Fatalf("seed %d op %d: Get(%x) = %q, %v; ingin %q %v", seed, i, q, got, err, want, ok)
			}
		}
		checkScans(t, db, model, randKey)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func checkScans(t *testing.T, db *DB, model map[string]string, randKey func() []byte) {
	t.Helper()
	keys := make([]string, 0, len(model))
	for k := range model {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	snap, err := db.NewSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Release()
	for i := 0; i < 50; i++ {
		lo, hi := randKey(), randKey()
		if string(lo) > string(hi) {
			lo, hi = hi, lo
		}
		it, err := snap.NewIterator(lo, hi)
		if err != nil {
			t.Fatal(err)
		}
		at := sort.SearchStrings(keys, string(lo))
		for it.First(); it.Valid(); it.Next() {
			if at >= len(keys) || string(it.Key()) != keys[at] || string(it.Value()) != model[keys[at]] {
				t.Fatalf("scan %x..%x: kunci %x tidak sesuai model", lo, hi, it.Key())
			}
			at++
		}
		if err := it.Err(); err != nil {
			t.Fatal(err)
		}
		it.Close()
		if end := sort.SearchStrings(keys, string(hi)); at != end {
			t.Fatalf("scan %x..%x berhenti di %d, ingin %d", lo, hi, at, end)
		}
	}
}
