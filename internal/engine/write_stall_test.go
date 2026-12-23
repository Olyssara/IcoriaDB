package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

func TestEngine_writeStallTimeout_invalid(t *testing.T) {
	cases := []struct {
		name string
		opts Options
	}{
		{"negatif tanpa worker", Options{InsecureNoEncryption: true, WriteStallTimeout: -time.Second}},
		{"negatif dengan worker", Options{InsecureNoEncryption: true, WriteStallTimeout: -time.Second, Env: env.NewSim(1)}},
		{"positif tanpa worker", Options{InsecureNoEncryption: true, WriteStallTimeout: time.Second}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := vfs.NewMem()
			if _, err := Open(fs, tc.opts); !errs.Is(err, "IC2004") {
				t.Fatalf("Open harus menolak konfigurasi timeout dengan IC2004, dapat %v", err)
			}
			if names, err := fs.List("."); err != nil || len(names) != 0 {
				t.Fatalf("Open gagal meninggalkan file: %v (err=%v)", names, err)
			}
		})
	}
}

func TestEngine_writeStallTimeout_returnsIC6003AndRetrySucceeds(t *testing.T) {
	base := vfs.NewMem()
	fs := &gateSSTCreateFS{FS: base, entered: make(chan struct{}, 1), release: make(chan struct{})}
	workerEnv, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(fs, Options{InsecureNoEncryption: true,
		MemTableSize:      64,
		MaxFlushBytes:     120,
		WriteStallTimeout: 25 * time.Millisecond,
		Env:               workerEnv,
	})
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
	if err := commit(3, "c"); !errs.Is(err, "IC6003") {
		t.Fatalf("commit saat stall harus timeout IC6003, dapat %v", err)
	}
	if got := e.Seq(); got != 2 {
		t.Fatalf("seq=%d setelah timeout, mau 2", got)
	}
	if _, found, err := e.Get([]byte("c")); err != nil || found {
		t.Fatalf("commit timeout terlihat: found=%v err=%v", found, err)
	}
	stats := e.Stats()
	if stats.WriteStallCount != 1 || stats.WriteStallTimeouts != 1 {
		t.Fatalf("stats stall=%d timeout=%d, mau 1/1", stats.WriteStallCount, stats.WriteStallTimeouts)
	}
	if stats.WriteStallDuration <= 0 {
		t.Fatalf("durasi stall=%s, mau > 0", stats.WriteStallDuration)
	}
	if stats.FlushBufferedBytes <= 0 || !stats.FlushInProgress {
		t.Fatalf("stats flush buffered=%d inProgress=%v, mau positif/true", stats.FlushBufferedBytes, stats.FlushInProgress)
	}

	fs.releaseFlush()
	if err := workerEnv.WaitTimeout(time.Second); err != nil {
		t.Fatal(err)
	}
	if err := commit(3, "c"); err != nil {
		t.Fatalf("retry commit setelah flush selesai: %v", err)
	}
	if got, found, err := e.Get([]byte("c")); err != nil || !found || string(got) != "c" {
		t.Fatalf("Get(c) = %q, %v, %v", got, found, err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if got := e.Stats(); got.WriteStallCount != 1 || got.WriteStallTimeouts != 1 {
		t.Fatalf("stats akhir stall=%d timeout=%d, mau 1/1", got.WriteStallCount, got.WriteStallTimeouts)
	}
}

func TestEngine_stats_reportsWriteStallInProgress(t *testing.T) {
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
	deadline := time.Now().Add(time.Second)
	for {
		stats := e.Stats()
		if stats.WriteStallCount == 1 {
			if stats.FlushBufferedBytes <= 0 || !stats.FlushInProgress {
				t.Fatalf("stats saat stall buffered=%d inProgress=%v", stats.FlushBufferedBytes, stats.FlushInProgress)
			}
			if stats.WriteStallTimeouts != 0 {
				t.Fatalf("timeout tak terduga: %d", stats.WriteStallTimeouts)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stall tidak teramati: %+v", stats)
		}
		time.Sleep(time.Millisecond)
	}
	fs.releaseFlush()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("commit tidak lanjut setelah flush dilepas")
	}
	stats := e.Stats()
	if stats.WriteStallCount != 1 || stats.WriteStallDuration <= 0 || stats.WriteStallTimeouts != 0 {
		t.Fatalf("stats akhir tidak sesuai: %+v", stats)
	}
}

func TestEngine_commitContext_cancelWhileStalled_thenRetry(t *testing.T) {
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
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- e.CommitContext(ctx, &wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("c"), []byte("c"))}})
	}()
	deadline := time.Now().Add(time.Second)
	for e.Stats().WriteStallCount != 1 {
		if time.Now().After(deadline) {
			t.Fatal("commit tidak masuk write stall")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CommitContext harus mengembalikan context.Canceled, dapat %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("CommitContext tidak dibatalkan")
	}
	if got := e.Seq(); got != 2 {
		t.Fatalf("seq=%d setelah cancel, mau 2", got)
	}
	if _, found, err := e.Get([]byte("c")); err != nil || found {
		t.Fatalf("commit batal terlihat: found=%v err=%v", found, err)
	}
	stats := e.Stats()
	if stats.WriteStallCanceled != 1 || stats.WriteStallTimeouts != 0 {
		t.Fatalf("stats canceled=%d timeout=%d, mau 1/0", stats.WriteStallCanceled, stats.WriteStallTimeouts)
	}
	// Context yang sudah batal juga ditolak tanpa menyentuh engine.
	if err := e.CommitContext(ctx, &wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("d"), []byte("d"))}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("CommitContext dengan ctx batal = %v", err)
	}
	fs.releaseFlush()
	if err := workerEnv.WaitTimeout(time.Second); err != nil {
		t.Fatal(err)
	}
	if err := commit(3, "c"); err != nil {
		t.Fatalf("retry setelah cancel: %v", err)
	}
	if got, found, err := e.Get([]byte("c")); err != nil || !found || string(got) != "c" {
		t.Fatalf("Get(c) = %q, %v, %v", got, found, err)
	}
}

func TestEngine_commitContext_deadlineWhileStalled(t *testing.T) {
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
	if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("a"), []byte("a"))}}); err != nil {
		t.Fatal(err)
	}
	if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("b"), []byte("b"))}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fs.entered:
	case <-time.After(time.Second):
		t.Fatal("flush worker tidak mulai")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := e.CommitContext(ctx, &wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("c"), []byte("c"))}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CommitContext deadline = %v, mau DeadlineExceeded", err)
	}
	if e.Stats().WriteStallCanceled != 1 {
		t.Fatalf("WriteStallCanceled = %d, mau 1", e.Stats().WriteStallCanceled)
	}
}
