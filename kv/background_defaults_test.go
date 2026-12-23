package kv

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

func TestDB_backgroundFlush_defaultAktif(t *testing.T) {
	base := vfs.NewMem()
	fs := &gateKVCreateFS{FS: base, entered: make(chan struct{}, 1), release: make(chan struct{})}
	db, err := Open("default-flush", &Options{InsecureNoEncryption: true, FS: fs, MemTableSize: 1, MaxFlushBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		fs.releaseFlush()
		_ = db.Close()
	}()
	done := make(chan error, 1)
	go func() { done <- db.Put([]byte("a"), []byte("a")) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Put terblokir padahal flush latar harus aktif default")
	}
	select {
	case <-fs.entered:
	case <-time.After(time.Second):
		t.Fatal("worker flush latar default tidak mulai")
	}
	if !db.Stats().FlushInProgress {
		t.Fatal("FlushInProgress=false pada flush latar default")
	}
	fs.releaseFlush()
	deadline := time.Now().Add(time.Second)
	for db.Stats().FlushInProgress {
		if time.Now().After(deadline) {
			t.Fatal("flush latar default tidak selesai")
		}
		time.Sleep(time.Millisecond)
	}
	if got, err := db.Get([]byte("a")); err != nil || string(got) != "a" {
		t.Fatalf("Get(a)=%q, %v", got, err)
	}
}

func TestDB_disableBackgroundFlush_flushSinkron(t *testing.T) {
	base := vfs.NewMem()
	fs := &gateKVCreateFS{FS: base, entered: make(chan struct{}, 1), release: make(chan struct{})}
	db, err := Open("sync-flush", &Options{
		InsecureNoEncryption:   true,
		FS:                     fs,
		MemTableSize:           1,
		DisableBackgroundFlush: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		fs.releaseFlush()
		_ = db.Close()
	}()
	done := make(chan error, 1)
	go func() { done <- db.Put([]byte("a"), []byte("a")) }()
	select {
	case <-fs.entered:
	case <-time.After(time.Second):
		t.Fatal("flush sinkron tidak mencapai create SST")
	}
	select {
	case err := <-done:
		t.Fatalf("Put selesai (%v) padahal flush sinkron masih tertahan", err)
	case <-time.After(30 * time.Millisecond):
	}
	fs.releaseFlush()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Put tidak selesai setelah flush sinkron dilepas")
	}
}

func TestDB_backgroundCompaction_defaultAktif(t *testing.T) {
	db, err := Open("default-compaction", &Options{
		InsecureNoEncryption: true,
		FS:                   vfs.NewMem(),
		MemTableSize:         64,
		MaxFlushBytes:        512,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	value := bytes.Repeat([]byte("v"), 100)
	for i := 0; i < 30; i++ {
		key := []byte("k" + strings.Repeat("0", 2) + string(rune('a'+i%26)) + string(rune('a'+i/26)))
		if err := db.Put(key, value); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for db.Stats().CompactionJobs == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("compaction latar default tidak pernah selesai: %+v", db.Stats())
		}
		time.Sleep(time.Millisecond)
	}
}
