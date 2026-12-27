package kv

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// Snapshot.Get dibandingkan dengan salinan model saat snapshot dibuat dan
// dengan iterator snapshot, sementara tulisan, flush, dan compaction terus
// berjalan setelah titik potong.
func TestSnapshotGet_samaDenganModelDanIterator(t *testing.T) {
	type view struct {
		snap  *Snapshot
		model map[string]string
	}
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"latar", Options{}},
		{"sinkron", Options{DisableBackgroundFlush: true, DisableBackgroundCompaction: true}},
		{"blob", Options{BlobThresholdBytes: 24}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			opts.InsecureNoEncryption = true
			opts.FS = vfs.NewMem()
			opts.MemTableSize = 8 << 10
			db, err := Open("d", &opts)
			if err != nil {
				t.Fatal(err)
			}
			r := rand.New(rand.NewSource(1)) // #nosec G404 -- data uji deterministik
			// "k1" dan "k10" sengaja saling berawalan.
			randKey := func() []byte { return []byte(fmt.Sprintf("k%d", r.Intn(300))) }
			model := map[string]string{}
			check := func(v view) {
				t.Helper()
				it, err := v.snap.NewIterator(nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer it.Close()
				for i := 0; i < 40; i++ {
					k := randKey()
					want, ok := v.model[string(k)]
					got, err := v.snap.Get(k)
					if ok && (err != nil || string(got) != want) || !ok && !errors.Is(err, ErrNotFound) {
						t.Fatalf("Get(%q) = %q, %v; ingin %q %v", k, got, err, want, ok)
					}
					if hit := it.SeekGE(k) && bytes.Equal(it.Key(), k); hit != ok || hit && string(it.Value()) != want {
						t.Fatalf("iterator(%q) tidak sama dengan Get", k)
					}
				}
			}
			var views []view
			for i := 0; i < 6000; i++ {
				k := randKey()
				if r.Intn(4) == 0 {
					err = db.Delete(k)
					delete(model, string(k))
				} else {
					v := fmt.Sprintf("%d-%0*d", i, r.Intn(48), i)
					err = db.Put(k, []byte(v))
					model[string(k)] = v
				}
				if err != nil {
					t.Fatal(err)
				}
				if i%400 == 399 {
					snap, err := db.NewSnapshot()
					if err != nil {
						t.Fatal(err)
					}
					frozen := make(map[string]string, len(model))
					for k, v := range model {
						frozen[k] = v
					}
					views = append(views, view{snap, frozen})
					for _, v := range views {
						check(v)
					}
				}
				// Lepas snapshot berkala agar compaction ikut berjalan.
				if len(views) == 4 {
					for _, v := range views {
						check(v)
						v.snap.Release()
					}
					views = nil
				}
			}
			for _, v := range views {
				check(v)
				v.snap.Release()
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
