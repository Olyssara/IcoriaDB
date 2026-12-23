package engine

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

// nthSSTCreateFS menggate atau menggagalkan pembuatan file SST ke-n.
type nthSSTCreateFS struct {
	vfs.FS
	n       int32
	count   int32
	fail    bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (fs *nthSSTCreateFS) releaseCreate() {
	if fs.release != nil {
		fs.once.Do(func() { close(fs.release) })
	}
}

func (fs *nthSSTCreateFS) Create(name string) (vfs.File, error) {
	if strings.HasPrefix(name, "sst/") {
		call := atomic.AddInt32(&fs.count, 1)
		if call == fs.n {
			if fs.entered != nil {
				select {
				case fs.entered <- struct{}{}:
				default:
				}
			}
			if fs.release != nil {
				<-fs.release
			}
			if fs.fail {
				return nil, errors.New("injected compaction create failure")
			}
		}
	}
	return fs.FS.Create(name)
}

func commitVal(t *testing.T, e *Engine, key string, val []byte) {
	t.Helper()
	if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte(key), val)}}); err != nil {
		t.Fatalf("commit %q: %v", key, err)
	}
}

func commitKeys(t *testing.T, e *Engine, keys ...string) {
	t.Helper()
	for _, k := range keys {
		commitVal(t, e, k, []byte(k))
	}
}

// prepareTwoL0 memicu dua flush L0 (SST id 1 dan 2) lalu berhenti dengan
// memtable kedua masih menunggu publikasi. Commit berikutnya atau
// finishFlush manual akan memulai compaction latar (SST id 3).
func prepareTwoL0(t *testing.T, fs vfs.FS) *Engine {
	t.Helper()
	workerEnv, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(fs, Options{InsecureNoEncryption: true,
		MemTableSize:         128,
		MaxFlushBytes:        512,
		Env:                  workerEnv,
		BackgroundCompaction: true,
		L0Trigger:            2,
	})
	if err != nil {
		t.Fatal(err)
	}
	big := []byte(strings.Repeat("x", 100))
	commitVal(t, e, "a", big)
	if err := e.worker.wait(); err != nil {
		t.Fatal(err)
	}
	commitVal(t, e, "b", big)
	if err := e.worker.wait(); err != nil {
		t.Fatal(err)
	}
	return e
}

func publishSecondFlushAndWaitCompaction(t *testing.T, e *Engine, fs *nthSSTCreateFS) {
	t.Helper()
	e.mu.Lock()
	if err := e.finishFlush(); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	e.mu.Unlock()
	select {
	case <-fs.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("compaction latar tidak mencapai create SST output")
	}
}

func TestBackgroundCompaction_requiresEnv(t *testing.T) {
	fs := vfs.NewMem()
	if _, err := Open(fs, Options{InsecureNoEncryption: true, BackgroundCompaction: true}); !errs.Is(err, "IC2004") {
		t.Fatalf("Open harus menolak BackgroundCompaction tanpa Env dengan IC2004, dapat %v", err)
	}
	if names, err := fs.List("."); err != nil || len(names) != 0 {
		t.Fatalf("Open gagal meninggalkan file: %v (err=%v)", names, err)
	}
}

func TestBackgroundCompaction_runsWhileCommitsContinueAndCloseDrains(t *testing.T) {
	base := vfs.NewMem()
	fs := &nthSSTCreateFS{
		FS: base, n: 3,
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	e := prepareTwoL0(t, fs)
	defer fs.releaseCreate()
	publishSecondFlushAndWaitCompaction(t, e, fs)
	if s := e.Stats(); !s.CompactionInProgress {
		t.Fatalf("CompactionInProgress=false saat job tertahan: %+v", s)
	}
	// Commit tetap maju selama compaction I/O tertahan.
	commitKeys(t, e, "e", "f")
	if got, found, err := e.Get([]byte("f")); err != nil || !found || string(got) != "f" {
		t.Fatalf("Get(f) saat compaction = %q, %t, %v", got, found, err)
	}
	snap, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	it, err := snap.NewIterator(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for it.First(); it.Valid(); it.Next() {
		seen++
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	it.Close()
	snap.Release()
	if seen != 4 {
		t.Fatalf("snapshot melihat %d kunci, mau 4", seen)
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- e.Close() }()
	select {
	case err := <-closeDone:
		t.Fatalf("Close kembali sebelum compaction selesai: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	fs.releaseCreate()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close tidak selesai setelah compaction dilepas")
	}
	if s := e.Stats(); s.CompactionJobs != 1 || s.CompactionInProgress {
		t.Fatalf("stats setelah Close: jobs=%d inProgress=%t", s.CompactionJobs, s.CompactionInProgress)
	}
	reopened, err := Open(base, Options{InsecureNoEncryption: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	for _, k := range []string{"a", "b"} {
		got, found, err := reopened.Get([]byte(k))
		if err != nil || !found || string(got) != strings.Repeat("x", 100) {
			t.Fatalf("reopen Get(%q) = len %d, %t, %v", k, len(got), found, err)
		}
	}
	for _, k := range []string{"e", "f"} {
		got, found, err := reopened.Get([]byte(k))
		if err != nil || !found || string(got) != k {
			t.Fatalf("reopen Get(%q) = %q, %t, %v", k, got, found, err)
		}
	}
}

func TestBackgroundCompaction_failureSurfacesAndRecoveryPreservesData(t *testing.T) {
	base := vfs.NewMem()
	fs := &nthSSTCreateFS{FS: base, n: 3, fail: true}
	e := prepareTwoL0(t, fs)
	e.mu.Lock()
	if err := e.finishFlush(); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	e.mu.Unlock()
	if err := e.compactWorker.wait(); err == nil {
		t.Fatal("compaction latar harus gagal di create SST")
	}
	if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("f"), []byte("f"))}}); !errs.Is(err, "IC1003") {
		t.Fatalf("commit setelah compaction gagal harus IC1003, dapat %v", err)
	}
	if err := e.Close(); err == nil {
		t.Fatal("Close harus melaporkan error compaction")
	}
	reopened, err := Open(base, Options{InsecureNoEncryption: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	for _, k := range []string{"a", "b"} {
		got, found, err := reopened.Get([]byte(k))
		if err != nil || !found || string(got) != string([]byte(strings.Repeat("x", 100))) {
			t.Fatalf("reopen Get(%q) = len %d, %t, %v", k, len(got), found, err)
		}
	}
	if _, found, err := reopened.Get([]byte("f")); err != nil || found {
		t.Fatalf("commit ditolak terlihat setelah reopen: found=%t err=%v", found, err)
	}
}

func TestBackgroundCompaction_concurrentCommitsAndSnapshots(t *testing.T) {
	workerEnv, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(vfs.NewMem(), Options{InsecureNoEncryption: true,
		MemTableSize:         128,
		MaxFlushBytes:        512,
		Env:                  workerEnv,
		BackgroundCompaction: true,
		L0Trigger:            2,
		TargetFileSize:       256,
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			s, err := e.Snapshot()
			if err != nil {
				return
			}
			it, err := s.NewIterator(nil, nil)
			if err == nil {
				for it.First(); it.Valid(); it.Next() {
				}
				it.Close()
			}
			s.Release()
		}
	}()
	for i := 0; i < 60; i++ {
		key := fmt.Sprintf("k-%03d", i)
		val := []byte(strings.Repeat("v", 24))
		if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte(key), val)}}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("commit %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
}
