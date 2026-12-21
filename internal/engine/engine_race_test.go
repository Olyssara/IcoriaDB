package engine

import (
	"fmt"
	"sync"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/memtable"
)

func TestFlush_paskaBukaUlang_versiUtuh(t *testing.T) {
	fs, vs := setup(t)
	for i := 1; i <= 3; i++ {
		mt := memtable.New(nil)
		_ = mt.Add([]byte(fmt.Sprintf("k%d", i)), ^uint64(i), []byte("v"))
		if _, err := FlushSSTable(mt, vs, FlushOptions{WALNumber: uint64(i), LastSeq: uint64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	_ = vs.log.Close()

	log2, _, err := manifest.Open(fs, manifest.Options{Comparator: "icoria"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log2.Close() }()
	vs2 := NewVersionSet(fs, log2)
	cur := vs2.Current()
	if len(cur.Files[0]) != 3 || cur.LastSeq != 3 || cur.NextFileNum != 4 {
		t.Fatalf("versi pasca-buka ulang salah: %+v", cur)
	}
	// lanjut flush: id berlanjut
	mt := memtable.New(nil)
	_ = mt.Add([]byte("k4"), ^uint64(4), []byte("v"))
	meta, err := FlushSSTable(mt, vs2, FlushOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if meta.FileID != 4 {
		t.Fatalf("fileID = %d, mau 4", meta.FileID)
	}
}

func TestVersionSet_konkurensi_race(t *testing.T) {
	_, vs := setup(t)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				// pinjam-lepas
				v := vs.Acquire()
				vs.Release(v)
				// tulis edit kecil (file fiktif tidak ditulis ke disk;
				// hanya latihan jalur Append/kunci)
				id := vs.NextFileID()
				_ = vs.Append(&manifest.Edit{
					NewFiles: []manifest.FileMeta{{
						Level: 0, FileID: id, Size: 1,
						Smallest: []byte("a"), Largest: []byte("z"),
					}},
				})
			}
		}(g)
	}
	wg.Wait()
	cur := vs.Current()
	if int(cur.NextFileNum) != 1+4*25 {
		t.Fatalf("nextFileNum = %d, mau %d", cur.NextFileNum, 1+4*25)
	}
}
