package engine

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

type gateSSTCreateFS struct {
	vfs.FS
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (fs *gateSSTCreateFS) releaseFlush() { fs.once.Do(func() { close(fs.release) }) }

func (fs *gateSSTCreateFS) Create(name string) (vfs.File, error) {
	if strings.HasPrefix(name, "sst/") {
		select {
		case fs.entered <- struct{}{}:
		default:
		}
		<-fs.release
	}
	return fs.FS.Create(name)
}

func TestEngine_backgroundFlush_byteBudgetBlocksBeforeWAL(t *testing.T) {
	base := vfs.NewMem()
	fs := &gateSSTCreateFS{FS: base, entered: make(chan struct{}, 1), release: make(chan struct{})}
	workerEnv, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(fs, Options{InsecureNoEncryption: true, MemTableSize: 64, MaxFlushBytes: 120, Env: workerEnv})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		fs.releaseFlush()
		_ = e.Close()
	}()
	commit := func(seq uint64, key string) error {
		return e.Commit(&wal.Batch{Seq: seq, Ops: []wal.Op{wal.OpPut(1, []byte(key), []byte(key))}})
	}
	if err := commit(1, "a"); err != nil {
		t.Fatal(err)
	}
	if err := commit(2, "b"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fs.entered:
	case <-time.After(time.Second):
		t.Fatal("flush worker tidak mulai")
	}
	done := make(chan error, 1)
	go func() { done <- commit(3, "c") }()
	select {
	case err := <-done:
		t.Fatalf("commit melewati batas byte sebelum flush selesai: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	if got := e.Seq(); got != 2 {
		t.Fatalf("seq=%d saat commit tertahan; want 2", got)
	}
	fs.releaseFlush()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("commit tidak lanjut setelah flush selesai")
	}
}

func TestEngine_backgroundFlush_singleBatchMayExceedMemtable(t *testing.T) {
	workerEnv, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(vfs.NewMem(), Options{InsecureNoEncryption: true, MemTableSize: 64, MaxFlushBytes: 128, Env: workerEnv})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("k"), make([]byte, 70))}}); err != nil {
		t.Fatalf("single batch under MaxFlushBytes must commit: %v", err)
	}
	if e.Seq() != 1 {
		t.Fatalf("seq=%d, want 1", e.Seq())
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	// WaitTimeout menunggu wg.Done (dipanggil setelah entri pend dihapus);
	// Pend() segera setelah Close dapat mendahului cleanup env.RealEnv.Go.
	if err := workerEnv.WaitTimeout(time.Second); err != nil {
		t.Fatal(err)
	}
	if got := workerEnv.Pend(); got != 0 {
		t.Fatalf("worker tersisa: %d", got)
	}
}

type failSSTCreateFS struct {
	vfs.FS
	failed bool
}

func (fs *failSSTCreateFS) Create(name string) (vfs.File, error) {
	if strings.HasPrefix(name, "sst/") && !fs.failed {
		fs.failed = true
		return nil, errors.New("injected SST create failure")
	}
	return fs.FS.Create(name)
}

type flushFaultFS struct {
	vfs.FS
	point       string
	entered     chan struct{}
	release     chan struct{}
	mu          sync.Mutex
	releaseOnce sync.Once
	armed       bool
	failed      bool
}

func (fs *flushFaultFS) releaseFlush() { fs.releaseOnce.Do(func() { close(fs.release) }) }

func (fs *flushFaultFS) arm() {
	fs.mu.Lock()
	fs.armed = true
	fs.mu.Unlock()
}

func (fs *flushFaultFS) fail(point string) bool {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.armed && !fs.failed && fs.point == point {
		fs.failed = true
		return true
	}
	return false
}

func (fs *flushFaultFS) Create(name string) (vfs.File, error) {
	if strings.HasPrefix(name, "sst/") {
		select {
		case fs.entered <- struct{}{}:
		default:
		}
		<-fs.release
		if fs.fail("sst-create") {
			return nil, errors.New("injected SST create failure")
		}
	}
	f, err := fs.FS.Create(name)
	if err != nil {
		return nil, err
	}
	return &flushFaultFile{File: f, fs: fs, sst: strings.HasPrefix(name, "sst/"), manifest: strings.HasPrefix(name, "MANIFEST-")}, nil
}

func (fs *flushFaultFS) Open(name string) (vfs.File, error) {
	f, err := fs.FS.Open(name)
	if err != nil {
		return nil, err
	}
	return &flushFaultFile{File: f, fs: fs, sst: strings.HasPrefix(name, "sst/"), manifest: strings.HasPrefix(name, "MANIFEST-")}, nil
}

type flushFaultFile struct {
	vfs.File
	fs            *flushFaultFS
	sst, manifest bool
}

func (f *flushFaultFile) WriteAt(p []byte, off int64) (int, error) {
	if f.sst && f.fs.fail("sst-write") || f.manifest && f.fs.fail("manifest-write") {
		return 0, errors.New("injected flush write failure")
	}
	return f.File.WriteAt(p, off)
}

func (f *flushFaultFile) Sync() error {
	if f.sst && f.fs.fail("sst-sync") || f.manifest && f.fs.fail("manifest-sync") {
		return errors.New("injected flush sync failure")
	}
	return f.File.Sync()
}

func TestEngine_backgroundFlush_faultMatrix_preservesCommittedData(t *testing.T) {
	for _, point := range []string{"sst-create", "sst-write", "sst-sync", "manifest-write", "manifest-sync"} {
		t.Run(point, func(t *testing.T) {
			base := vfs.NewMem()
			fs := &flushFaultFS{FS: base, point: point, entered: make(chan struct{}, 1), release: make(chan struct{})}
			workerEnv, err := env.NewReal(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			e, err := Open(fs, Options{InsecureNoEncryption: true, MemTableSize: 64, MaxFlushBytes: 128, Env: workerEnv})
			if err != nil {
				t.Fatal(err)
			}
			closeEngine := true
			defer func() {
				fs.releaseFlush()
				if closeEngine {
					_ = e.Close()
				}
			}()
			commit := func(key string) error {
				return e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte(key), []byte(key))}})
			}
			if err := commit("a"); err != nil {
				t.Fatal(err)
			}
			if err := commit("b"); err != nil {
				t.Fatal(err)
			}
			select {
			case <-fs.entered:
			case <-time.After(time.Second):
				t.Fatal("worker tidak mencapai pembuatan SST")
			}
			fs.arm()
			fs.releaseFlush()
			if err := e.worker.wait(); err == nil {
				t.Fatalf("fault %q tidak terpicu", point)
			}
			fs.mu.Lock()
			injected := fs.failed
			fs.mu.Unlock()
			if !injected {
				t.Fatalf("fault %q tidak mencapai titik injeksi yang diminta", point)
			}
			if err := commit("c"); err == nil {
				t.Fatal("commit harus ditolak setelah flush gagal")
			}
			if err := e.Close(); err == nil {
				t.Fatal("Close harus melaporkan kegagalan flush")
			}
			closeEngine = false

			reopened, err := Open(base, Options{InsecureNoEncryption: true})
			if err != nil {
				t.Fatalf("reopen setelah %s: %v", point, err)
			}
			defer func() { _ = reopened.Close() }()
			for _, key := range []string{"a", "b"} {
				got, found, err := reopened.Get([]byte(key))
				if err != nil || !found || string(got) != key {
					t.Fatalf("Get(%q) = %q, %t, %v setelah %s", key, got, found, err, point)
				}
			}
			if _, found, err := reopened.Get([]byte("c")); err != nil || found {
				t.Fatalf("commit ditolak terlihat setelah %s: found=%t err=%v", point, found, err)
			}
		})
	}
}

func TestEngine_backgroundFlush_survivesCloseAndReopen(t *testing.T) {
	fs := vfs.NewMem()
	workerEnv, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(fs, Options{InsecureNoEncryption: true, MemTableSize: 64, MaxFlushBytes: 128, Env: workerEnv})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"a", "b", "c"} {
		if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte(key), []byte(key))}}); err != nil {
			t.Fatalf("commit %q: %v", key, err)
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if got := workerEnv.Pend(); got != 0 {
		t.Fatalf("worker tersisa: %d", got)
	}

	reopened, err := Open(fs, Options{InsecureNoEncryption: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	for _, key := range []string{"a", "b", "c"} {
		got, found, err := reopened.Get([]byte(key))
		if err != nil || !found || string(got) != key {
			t.Fatalf("Get(%q) = %q, %t, %v", key, got, found, err)
		}
	}
}

func TestEngine_backgroundFlushFailure_rejectsWritesAndRecoversWAL(t *testing.T) {
	base := vfs.NewMem()
	fs := &failSSTCreateFS{FS: base}
	workerEnv, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(fs, Options{InsecureNoEncryption: true, MemTableSize: 64, MaxFlushBytes: 128, Env: workerEnv})
	if err != nil {
		t.Fatal(err)
	}
	commit := func(seq uint64, key string) error {
		return e.Commit(&wal.Batch{Seq: seq, Ops: []wal.Op{wal.OpPut(1, []byte(key), []byte(key))}})
	}
	if err := commit(1, "a"); err != nil {
		t.Fatal(err)
	}
	if err := commit(2, "b"); err != nil {
		t.Fatal(err)
	}
	if err := commit(3, "c"); err == nil {
		t.Fatal("commit harus ditolak setelah flush gagal")
	}
	if err := e.Close(); err == nil {
		t.Fatal("Close harus melaporkan kegagalan flush")
	}

	reopened, err := Open(base, Options{InsecureNoEncryption: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	for _, key := range []string{"a", "b"} {
		got, found, err := reopened.Get([]byte(key))
		if err != nil || !found || string(got) != key {
			t.Fatalf("Get(%q) = %q, %t, %v", key, got, found, err)
		}
	}
	if _, found, err := reopened.Get([]byte("c")); err != nil || found {
		t.Fatalf("commit yang ditolak terlihat setelah reopen: found=%t err=%v", found, err)
	}
}
