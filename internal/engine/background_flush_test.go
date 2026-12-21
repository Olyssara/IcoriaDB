package engine

import (
	"errors"
	"strings"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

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
	e, err := Open(fs, Options{MemTableSize: 1, Env: workerEnv})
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
	e, err := Open(fs, Options{MemTableSize: 1, Env: workerEnv})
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
