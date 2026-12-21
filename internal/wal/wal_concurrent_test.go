package wal

import (
	"fmt"
	"sync"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// TestWal_concurrentAppendSync_semuaBatchUtuh: banyak goroutine commit
// bersamaan; group commit memastikan tidak ada tear — semua batch yang
// kembali nil harus muncul di recovery dengan seq unik naik.
func TestWal_concurrentAppendSync_semuaBatchUtuh(t *testing.T) {
	l, fs := newLog(t)
	defer func() { _ = l.Close() }()

	const goroutines = 8
	const perG = 25
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				b := &Batch{Ops: []Op{OpPut(1, []byte(fmt.Sprintf("g%d-k%d", g, i)), []byte("v"))}}
				if err := l.AppendSync(b); err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	rec, err := OpenReader("data", fs).Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Batches) != goroutines*perG {
		t.Fatalf("batch = %d, mau %d", len(rec.Batches), goroutines*perG)
	}
	seen := make(map[uint64]bool)
	for _, b := range rec.Batches {
		if seen[b.Seq] {
			t.Fatalf("seq %d duplikat", b.Seq)
		}
		seen[b.Seq] = true
	}
	if rec.LastSeq != uint64(goroutines*perG) {
		t.Fatalf("lastSeq = %d", rec.LastSeq)
	}
}

// TestWal_lanjutSetelahRecovery_seqTidakTabrakan: engine membuka WAL baru
// dengan StartSeq dari hasil recovery; seq berlanjut tanpa duplikat.
func TestWal_lanjutSetelahRecovery_seqTidakTabrakan(t *testing.T) {
	fs := vfs.NewMem()
	l, _ := Open("data", fs, Options{})
	for i := 0; i < 3; i++ {
		_ = l.AppendSync(&Batch{Ops: []Op{OpPut(1, []byte("k"), []byte("v"))}})
	}
	_ = l.Close()

	rec, err := OpenReader("data", fs).Recover()
	if err != nil {
		t.Fatal(err)
	}

	l2, err := Open("data", fs, Options{StartSeq: rec.LastSeq})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l2.Close() }()
	b := &Batch{Ops: []Op{OpPut(1, []byte("k2"), []byte("v2"))}}
	if err := l2.AppendSync(b); err != nil {
		t.Fatal(err)
	}
	if b.Seq != rec.LastSeq+1 {
		t.Fatalf("seq = %d, mau %d", b.Seq, rec.LastSeq+1)
	}
	rec2, err := OpenReader("data", fs).Recover()
	if err != nil {
		t.Fatal(err)
	}
	// segmen lama (seq 1-3) + segmen baru (seq 4)
	if len(rec2.Batches) != 4 || rec2.LastSeq != 4 {
		t.Fatalf("recover2: %d batch lastSeq %d", len(rec2.Batches), rec2.LastSeq)
	}
}
