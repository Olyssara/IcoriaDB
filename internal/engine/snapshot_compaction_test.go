package engine

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

// assertDiskHanyaVersiCurrent memastikan tidak ada file yatim: isi sst/ dan
// blob/ persis sama dengan yang dirujuk versi current.
func assertDiskHanyaVersiCurrent(t *testing.T, fs vfs.FS, vs *VersionSet) {
	t.Helper()
	v := vs.Current()
	want := map[string]bool{}
	for lvl := range v.Files {
		for _, f := range v.Files[lvl] {
			want[sstName(f.FileID)] = true
		}
	}
	for id := range v.Blobs {
		want[blobName(id)] = true
	}
	n := 0
	for _, dir := range []string{"sst", "blob"} {
		names, err := fs.List(dir)
		if err != nil && !errors.Is(err, vfs.ErrNotExist) {
			t.Fatal(err)
		}
		for _, name := range names {
			n++
			if !want[dir+"/"+name] {
				t.Errorf("file yatim %s/%s", dir, name)
			}
		}
	}
	if n != len(want) {
		t.Fatalf("disk %d file, versi merujuk %d", n, len(want))
	}
}

type heldSnapshot struct {
	s     *Snapshot
	model map[string][]byte
}

// check membandingkan Get dan iterator snapshot dengan salinan model saat
// snapshot dibuat.
func (h heldSnapshot) check(keys int) error {
	for i := 0; i < keys; i++ {
		k := fmt.Sprintf("k%03d", i)
		got, found, err := h.s.Get([]byte(k))
		want, ok := h.model[k]
		if err != nil {
			return fmt.Errorf("Get(%s): %w", k, err)
		}
		if found != ok || !bytes.Equal(got, want) {
			return fmt.Errorf("Get(%s) = %d byte, %t; mau %d byte, %t", k, len(got), found, len(want), ok)
		}
	}
	it, err := h.s.NewIterator(nil, nil)
	if err != nil {
		return err
	}
	defer it.Close()
	n := 0
	for it.First(); it.Valid(); it.Next() {
		if want, ok := h.model[string(it.Key().User)]; !ok || !bytes.Equal(it.Value(), want) {
			return fmt.Errorf("iterator: kunci %q tidak sesuai model", it.Key().User)
		}
		n++
	}
	if err := it.Err(); err != nil {
		return err
	}
	if n != len(h.model) {
		return fmt.Errorf("iterator memuat %d kunci, mau %d", n, len(h.model))
	}
	return nil
}

// TestSnapshotCompaction_modelAcak menahan beberapa snapshot selama flush dan
// compaction berjalan, lalu membandingkan tiap snapshot dengan model.
func TestSnapshotCompaction_modelAcak(t *testing.T) {
	const keys, ops = 60, 1500
	for _, background := range []bool{false, true} {
		for _, blobAt := range []int{0, 64} {
			for seed := int64(1); seed <= 3; seed++ {
				t.Run(fmt.Sprintf("latar=%t/blob=%d/seed=%d", background, blobAt, seed), func(t *testing.T) {
					t.Parallel()
					fs := vfs.NewMem()
					opts := Options{
						InsecureNoEncryption: true, MemTableSize: 2 << 10, L0Trigger: 2,
						TargetFileSize: 4 << 10, BlobThresholdBytes: blobAt,
					}
					if background {
						e, err := env.NewReal(t.TempDir())
						if err != nil {
							t.Fatal(err)
						}
						opts.Env, opts.BackgroundCompaction, opts.MaxFlushBytes = e, true, 16<<10
					}
					e, err := Open(fs, opts)
					if err != nil {
						t.Fatal(err)
					}
					rnd := rand.New(rand.NewSource(seed)) // #nosec G404 -- urutan operasi uji ber-seed.
					model := map[string][]byte{}
					take := func() heldSnapshot {
						s, err := e.Snapshot()
						if err != nil {
							t.Fatal(err)
						}
						m := make(map[string][]byte, len(model))
						for k, v := range model {
							m[k] = v
						}
						return heldSnapshot{s, m}
					}
					var held []heldSnapshot
					var first heldSnapshot
					firstID := e.vs.Current().NextFileNum
					for i := 0; i < ops; i++ {
						k := fmt.Sprintf("k%03d", rnd.Intn(keys))
						op := wal.OpDelete(1, []byte(k))
						if rnd.Intn(5) > 0 {
							v := bytes.Repeat([]byte{byte('a' + i%26)}, 1+rnd.Intn(150))
							op, model[k] = wal.OpPut(1, []byte(k), v), v
						} else {
							delete(model, k)
						}
						if err := e.Commit(&wal.Batch{Ops: []wal.Op{op}}); err != nil {
							t.Fatal(err)
						}
						if i == ops/10 {
							// Ditahan sampai akhir, jadi seluruh compaction
							// sesudahnya berjalan dengan snapshot aktif.
							first = take()
							firstID = e.vs.Current().NextFileNum
						}
						switch rnd.Intn(40) {
						case 0:
							if len(held) < 4 {
								held = append(held, take())
							}
						case 1:
							if len(held) > 0 {
								j := rnd.Intn(len(held))
								if err := held[j].check(keys); err != nil {
									t.Fatalf("op %d: %v", i, err)
								}
								held[j].s.Release()
								held = append(held[:j], held[j+1:]...)
							}
						}
					}
					held = append(held, first)
					for _, h := range held {
						if err := h.check(keys); err != nil {
							t.Fatal(err)
						}
					}
					compacted := false
					v := e.vs.Current()
					for lvl := 1; lvl <= maxLevel; lvl++ {
						for _, f := range v.Files[lvl] {
							compacted = compacted || f.FileID >= firstID
						}
					}
					if !compacted {
						t.Fatal("tidak ada output compaction selama snapshot ditahan")
					}
					for _, h := range held {
						h.s.Release()
					}
					if err := e.Close(); err != nil {
						t.Fatal(err)
					}
					assertDiskHanyaVersiCurrent(t, fs, e.vs)
					again, err := Open(fs, Options{InsecureNoEncryption: true, BlobThresholdBytes: blobAt})
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = again.Close() }()
					s, err := again.Snapshot()
					if err != nil {
						t.Fatal(err)
					}
					defer s.Release()
					if err := (heldSnapshot{s, model}).check(keys); err != nil {
						t.Fatalf("setelah reopen: %v", err)
					}
				})
			}
		}
	}
}

// TestSnapshotCompaction_pembacaKonkuren membaca satu snapshot dari goroutine
// lain selama penulis memicu flush dan compaction latar.
func TestSnapshotCompaction_pembacaKonkuren(t *testing.T) {
	real, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(vfs.NewMem(), Options{
		InsecureNoEncryption: true, MemTableSize: 2 << 10, MaxFlushBytes: 16 << 10,
		L0Trigger: 2, BlobThresholdBytes: 64, Env: real, BackgroundCompaction: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	const keys = 30
	model := map[string][]byte{}
	for i := 0; i < keys; i++ {
		k, v := fmt.Sprintf("k%03d", i), bytes.Repeat([]byte("x"), 40+i*2)
		commitVal(t, e, k, v)
		model[k] = v
	}
	s, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	stop, result := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			if err := (heldSnapshot{s, model}).check(keys); err != nil {
				result <- err
				return
			}
			select {
			case <-stop:
				result <- nil
				return
			default:
			}
		}
	}()
	jobs := e.Stats().CompactionJobs
	for i := 0; i < 2000; i++ {
		commitVal(t, e, fmt.Sprintf("k%03d", i%keys), bytes.Repeat([]byte("y"), 100))
	}
	if got := e.Stats().CompactionJobs; got == jobs {
		t.Error("compaction latar tidak berjalan selama snapshot ditahan")
	}
	close(stop)
	if err := <-result; err != nil {
		t.Error(err)
	}
	s.Release()
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotRelease_ganda_tidakMelepasPinLain(t *testing.T) {
	fs := vfs.NewMem()
	e, err := Open(fs, Options{InsecureNoEncryption: true, MemTableSize: 1, L0Trigger: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }()
	commitKeys(t, e, "k000")
	a, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	a.Release()
	a.Release()
	commitKeys(t, e, "k001", "k002", "k003")
	if err := (heldSnapshot{b, map[string][]byte{"k000": []byte("k000")}}).check(4); err != nil {
		t.Fatal(err)
	}
	b.Release()
	assertDiskHanyaVersiCurrent(t, fs, e.vs)
}

// Edit yang mungkin sudah tersimpan merujuk output, jadi melepas snapshot
// (yang memicu sweep) tidak boleh menghapusnya.
func TestSnapshotCompaction_appendAmbigu_releaseTidakMenghapusOutput(t *testing.T) {
	base := vfs.NewMem()
	fs := &flushFaultFS{FS: base, point: "manifest-sync", entered: make(chan struct{}, 1), release: make(chan struct{})}
	fs.releaseFlush()
	log, _, err := manifest.Open(fs, manifest.Options{SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	vs := NewVersionSet(fs, log)
	model := map[string][]byte{}
	for i := 0; i < 5; i++ {
		kvs := map[string][]byte{fmt.Sprintf("k%d", i): []byte("v")}
		flushBudgetBatch(t, vs, uint64(i+1), 0, kvs, FlushOptions{})
		applyBudgetModel(model, kvs)
	}
	pinned := vs.Acquire()
	fs.arm()
	e := &Engine{fs: fs, vs: vs}
	if err := e.maybeCompact(); !errors.Is(err, manifest.ErrAppendAmbiguous) {
		t.Fatalf("error = %v, mau ambigu", err)
	}
	if vs.Current() == pinned {
		t.Fatal("fixture harus membuat Release memicu sweep")
	}
	assertModel(t, base, pinned, model)
	vs.Release(pinned)
	log2, version, err := manifest.Open(base, manifest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log2.Close() }()
	if len(version.Files[1]) == 0 {
		t.Fatal("manifest harus memuat output compaction")
	}
	assertModel(t, base, version, model)
}
