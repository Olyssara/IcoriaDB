package kv

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

func TestDB_writeStallTimeout_requiresBackgroundFlush(t *testing.T) {
	for _, tc := range []struct {
		name    string
		opts    Options
		wantErr string
	}{
		{"positif tanpa background", Options{InsecureNoEncryption: true, FS: vfs.NewMem(), DisableBackgroundFlush: true, WriteStallTimeout: time.Second}, "IC2004"},
		{"negatif", Options{InsecureNoEncryption: true, FS: vfs.NewMem(), DisableBackgroundFlush: true, WriteStallTimeout: -time.Second}, "IC2004"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Open("stall", &tc.opts); !errs.Is(err, tc.wantErr) {
				t.Fatalf("Open harus menolak dengan %s, dapat %v", tc.wantErr, err)
			}
		})
	}
}

func TestDB_backgroundCompaction_requiresBackgroundFlush(t *testing.T) {
	_, err := Open("bgcompaction", &Options{InsecureNoEncryption: true, FS: vfs.NewMem(), BackgroundCompaction: true, DisableBackgroundFlush: true})
	if !errs.Is(err, "IC2004") {
		t.Fatalf("Open harus menolak BackgroundCompaction tanpa BackgroundFlush dengan IC2004, dapat %v", err)
	}
	if _, err := Open("bgcompaction-conflict", &Options{InsecureNoEncryption: true, FS: vfs.NewMem(), BackgroundCompaction: true, DisableBackgroundCompaction: true}); !errs.Is(err, "IC2004") {
		t.Fatalf("Open harus menolak BackgroundCompaction dengan DisableBackgroundCompaction (IC2004), dapat %v", err)
	}
}

func TestDB_writeStallTimeout_positiveAllowedByDefault(t *testing.T) {
	db, err := Open("stall-default", &Options{InsecureNoEncryption: true, FS: vfs.NewMem(), WriteStallTimeout: time.Second})
	if err != nil {
		t.Fatalf("WriteStallTimeout positif harus diterima dengan flush latar default: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDB_mapErr_writeStallTimeout(t *testing.T) {
	err := mapErr(errs.New("IC6003", "uji", nil))
	if !errors.Is(err, ErrWriteStall) {
		t.Fatalf("mapErr(IC6003) = %v, mau ErrWriteStall", err)
	}
}

func TestDB_stats_initialSnapshot(t *testing.T) {
	db, err := Open("stats", &Options{InsecureNoEncryption: true, FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	s := db.Stats()
	if s.WriteStallCount != 0 || s.WriteStallTimeouts != 0 || s.WriteStallDuration != 0 || s.FlushInProgress || s.CompactionInProgress || s.CompactionJobs != 0 {
		t.Fatalf("stats awal tidak nol: %+v", s)
	}
	if s.FlushBufferedBytes <= 0 {
		t.Fatalf("FlushBufferedBytes=%d, mau positif setelah Put", s.FlushBufferedBytes)
	}
}

type gateKVCreateFS struct {
	vfs.FS
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (fs *gateKVCreateFS) releaseFlush() { fs.once.Do(func() { close(fs.release) }) }

func (fs *gateKVCreateFS) Create(name string) (vfs.File, error) {
	if strings.HasPrefix(name, "sst/") {
		select {
		case fs.entered <- struct{}{}:
		default:
		}
		<-fs.release
	}
	return fs.FS.Create(name)
}

func TestDB_applyContext_cancelWhileStalled_thenRetry(t *testing.T) {
	base := vfs.NewMem()
	fs := &gateKVCreateFS{FS: base, entered: make(chan struct{}, 1), release: make(chan struct{})}
	db, err := Open(t.TempDir(), &Options{InsecureNoEncryption: true,
		FS:              fs,
		BackgroundFlush: true,
		MemTableSize:    64,
		MaxFlushBytes:   120,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		fs.releaseFlush()
		_ = db.Close()
	}()
	if err := db.Put([]byte("a"), []byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("b"), []byte("b")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fs.entered:
	case <-time.After(time.Second):
		t.Fatal("flush worker tidak mulai")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- db.PutContext(ctx, []byte("c"), []byte("c")) }()
	deadline := time.Now().Add(time.Second)
	for db.Stats().WriteStallCount != 1 {
		if time.Now().After(deadline) {
			t.Fatal("PutContext tidak masuk write stall")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("PutContext = %v, mau context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("PutContext tidak kembali setelah cancel")
	}
	if _, err := db.Get([]byte("c")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(c) setelah cancel = %v, mau ErrNotFound", err)
	}
	if s := db.Stats(); s.WriteStallCanceled != 1 || s.WriteStallTimeouts != 0 {
		t.Fatalf("stats canceled=%d timeout=%d, mau 1/0", s.WriteStallCanceled, s.WriteStallTimeouts)
	}
	fs.releaseFlush()
	deadline = time.Now().Add(time.Second)
	for db.Stats().FlushInProgress {
		if time.Now().After(deadline) {
			t.Fatal("flush tidak selesai")
		}
		time.Sleep(time.Millisecond)
	}
	if err := db.Put([]byte("c"), []byte("c")); err != nil {
		t.Fatalf("retry Put: %v", err)
	}
	if got, err := db.Get([]byte("c")); err != nil || string(got) != "c" {
		t.Fatalf("Get(c) = %q, %v", got, err)
	}
}
