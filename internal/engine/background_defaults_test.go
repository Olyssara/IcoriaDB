package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

func TestEngine_compactionLatarbenDefaultDenganEnv(t *testing.T) {
	workerEnv, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(vfs.NewMem(), Options{InsecureNoEncryption: true, Env: workerEnv})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }()
	if e.compactWorker == nil {
		t.Fatal("compaction latar harus aktif default saat Env tersedia")
	}
	if e.worker == nil {
		t.Fatal("flush latar harus aktif default saat Env tersedia")
	}
}

func TestEngine_disableBackgroundCompaction_menonaktifkanWorker(t *testing.T) {
	workerEnv, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(vfs.NewMem(), Options{InsecureNoEncryption: true, Env: workerEnv, DisableBackgroundCompaction: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }()
	if e.worker == nil {
		t.Fatal("flush latar harus tetap aktif")
	}
	if e.compactWorker != nil {
		t.Fatal("compaction latar harus nonaktif dengan DisableBackgroundCompaction")
	}
}

func TestEngine_backgroundDefaults_compactionBerjalan(t *testing.T) {
	base := vfs.NewMem()
	fs := &nthSSTCreateFS{
		FS:      base,
		n:       3,
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	workerEnv, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(fs, Options{
		InsecureNoEncryption: true,
		MemTableSize:         128,
		MaxFlushBytes:        512,
		Env:                  workerEnv,
		L0Trigger:            2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		fs.releaseCreate()
		_ = e.Close()
	}()
	big := []byte(strings.Repeat("x", 100))
	commitVal(t, e, "a", big)
	if err := e.worker.wait(); err != nil {
		t.Fatal(err)
	}
	commitVal(t, e, "b", big)
	if err := e.worker.wait(); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	err = e.finishFlush()
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-fs.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("compaction latar default tidak mulai")
	}
	if s := e.Stats(); !s.CompactionInProgress {
		t.Fatalf("CompactionInProgress=false saat worker tertahan: %+v", s)
	}
	fs.releaseCreate()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s := e.Stats()
		if s.CompactionJobs == 1 && !s.CompactionInProgress {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("compaction latar default tidak selesai: %+v", s)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestEngine_allowPlaintextMigration_menonaktifkanCompactionLatar(t *testing.T) {
	workerEnv, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(vfs.NewMem(), Options{
		InsecureNoEncryption:    true,
		AllowPlaintextMigration: true,
		Env:                     workerEnv,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }()
	if e.compactWorker != nil {
		t.Fatal("migrasi plaintext harus berjalan tanpa compaction latar")
	}
}
