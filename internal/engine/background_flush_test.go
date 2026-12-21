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
	e, err := Open(fs, Options{MemTableSize: 64, MaxFlushBytes: 120, Env: workerEnv})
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
	e, err := Open(vfs.NewMem(), Options{MemTableSize: 64, MaxFlushBytes: 128, Env: workerEnv})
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

func TestEngine_backgroundFlush_survivesCloseAndReopen(t *testing.T) {
	fs := vfs.NewMem()
	workerEnv, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(fs, Options{MemTableSize: 64, MaxFlushBytes: 128, Env: workerEnv})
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

	reopened, err := Open(fs, Options{})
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
	e, err := Open(fs, Options{MemTableSize: 64, MaxFlushBytes: 128, Env: workerEnv})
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

	reopened, err := Open(base, Options{})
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
