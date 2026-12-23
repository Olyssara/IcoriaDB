package engine

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

type countOpenFS struct {
	vfs.FS
	mu    sync.Mutex
	opens map[string]int
}

func (c *countOpenFS) Open(name string) (vfs.File, error) {
	c.mu.Lock()
	if c.opens == nil {
		c.opens = make(map[string]int)
	}
	c.opens[name]++
	c.mu.Unlock()
	return c.FS.Open(name)
}

func (c *countOpenFS) sstOpens() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for name, count := range c.opens {
		if strings.HasPrefix(name, "sst/") {
			n += count
		}
	}
	return n
}

func TestEngine_readerCache_reusesReaderAndBlockCache(t *testing.T) {
	fs := &countOpenFS{FS: vfs.NewMem()}
	e, err := Open(fs, Options{InsecureNoEncryption: true,
		MemTableSize:    1, // setiap commit langsung flush ke SST
		BlockCacheBytes: 1 << 20,
		L0Trigger:       100,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }()
	value := bytes.Repeat([]byte("v"), 64)
	if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("k"), value)}}); err != nil {
		t.Fatal(err)
	}
	baseSSTOpens := fs.sstOpens()
	for i := 0; i < 8; i++ {
		got, found, err := e.Get([]byte("k"))
		if err != nil || !found || !bytes.Equal(got, value) {
			t.Fatalf("Get %d = (%d byte, %v, %v)", i, len(got), found, err)
		}
	}
	if opens, entries := e.getReaderCache().stats(); opens != 1 || entries != 1 {
		t.Fatalf("Get berulang membuka reader %d kali (entri %d), mau 1/1", opens, entries)
	}
	if n := fs.sstOpens(); n != baseSSTOpens+1 {
		t.Fatalf("Get berulang membuka file SST %d kali, mau %d", n, baseSSTOpens+1)
	}
	if hits, misses, _ := e.BlockCacheStats(); hits == 0 || misses == 0 {
		t.Fatalf("block cache stats hits=%d misses=%d, mau keduanya > 0", hits, misses)
	}

	// Iterator snapshot memakai reader yang sama.
	snap, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	it, err := snap.NewIterator(nil, nil)
	if err != nil {
		snap.Release()
		t.Fatal(err)
	}
	if !it.SeekGE([]byte("k")) || !bytes.Equal(it.Value(), value) {
		t.Fatalf("iterator tidak menemukan k: valid=%v", it.Valid())
	}
	it.Close()
	snap.Release()
	if opens, entries := e.getReaderCache().stats(); opens != 1 || entries != 1 {
		t.Fatalf("iterator membuka reader baru: opens=%d entries=%d", opens, entries)
	}
	if n := fs.sstOpens(); n != baseSSTOpens+1 {
		t.Fatalf("iterator membuka file SST %d kali, mau tetap %d", n, baseSSTOpens+1)
	}

	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if _, entries := e.getReaderCache().stats(); entries != 0 {
		t.Fatalf("Close menyisakan %d entri reader", entries)
	}
	// Close kedua tetap no-op.
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestEngine_readerCache_evictsIdleBounded(t *testing.T) {
	fs := vfs.NewMem()
	e, err := Open(fs, Options{InsecureNoEncryption: true, MemTableSize: 1, L0Trigger: 100})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }()
	e.getReaderCache().maxEntries = 2
	for i := 0; i < 4; i++ {
		k := []byte(fmt.Sprintf("k%d", i))
		v := []byte(fmt.Sprintf("v%d", i))
		if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, k, v)}}); err != nil {
			t.Fatal(err)
		}
		got, found, err := e.Get(k)
		if err != nil || !found || !bytes.Equal(got, v) {
			t.Fatalf("Get k%d = (%q, %v, %v)", i, got, found, err)
		}
		if _, entries := e.getReaderCache().stats(); entries > 2 {
			t.Fatalf("entri reader %d melebihi batas 2", entries)
		}
	}
	if opens, entries := e.getReaderCache().stats(); opens != 4 || entries != 2 {
		t.Fatalf("opens=%d entries=%d, mau 4/2", opens, entries)
	}
}

func TestEngine_readerCache_concurrentGetSnapshotCompaction(t *testing.T) {
	fs := vfs.NewMem()
	e, err := Open(fs, Options{InsecureNoEncryption: true,
		MemTableSize:    64,
		L0Trigger:       2,
		BlockCacheBytes: 1 << 20,
		SyncAlways:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }()
	// Isi awal agar ada SST yang dapat dibaca pembaca.
	for i := 0; i < 20; i++ {
		k := fmt.Sprintf("k%02d", i)
		if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte(k), []byte("awal"))}}); err != nil {
			t.Fatal(err)
		}
	}

	errCh := make(chan error, 1)
	report := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			n := 0
			for {
				select {
				case <-stop:
					return
				default:
				}
				key := []byte(fmt.Sprintf("k%02d", (n+seed*7)%20))
				v, found, err := e.Get(key)
				if err != nil {
					report(fmt.Errorf("Get: %w", err))
					return
				}
				if !found || len(v) == 0 {
					report(fmt.Errorf("Get %s: found=%v len=%d", key, found, len(v)))
					return
				}
				snap, err := e.Snapshot()
				if err != nil {
					report(fmt.Errorf("Snapshot: %w", err))
					return
				}
				it, err := snap.NewIterator(key, nil)
				if err != nil {
					snap.Release()
					msg := ""
					for e := err; e != nil; e = errors.Unwrap(e) {
						msg += " <- " + e.Error()
					}
					report(fmt.Errorf("NewIterator chain: %s", msg))
					return
				}
				ok := it.SeekGE(key)
				matched := ok && bytes.Equal(it.Key().User, key)
				it.Close()
				snap.Release()
				if !matched {
					report(fmt.Errorf("SeekGE %s gagal: ok=%v", key, ok))
					return
				}
				n++
			}
		}(r)
	}
	for i := 0; i < 80; i++ {
		k := fmt.Sprintf("k%02d", i%20)
		if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte(k), []byte(fmt.Sprintf("v%d", i)))}}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("commit %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
	// Setelah quiet, cache tetap dapat memenuhi Get.
	if _, found, err := e.Get([]byte("k00")); err != nil || !found {
		t.Fatalf("Get akhir: found=%v err=%v", found, err)
	}
}

func TestReaderCache_openFailureNotCached(t *testing.T) {
	fs := vfs.NewMem()
	c := newReaderCache(fs, nil, nil, 2)
	if _, release, err := c.acquire(99); err == nil {
		release()
		t.Fatal("acquire file tidak ada harus gagal")
	}
	if opens, entries := c.stats(); opens != 1 || entries != 0 {
		t.Fatalf("opens=%d entries=%d, mau 1/0", opens, entries)
	}
}
