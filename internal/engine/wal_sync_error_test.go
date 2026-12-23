package engine

import (
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

type syncFaultRand struct {
	values []float64
	i      int
}

func (r *syncFaultRand) Float64() float64 {
	if r.i == len(r.values) {
		return 0.9
	}
	v := r.values[r.i]
	r.i++
	return v
}

func (*syncFaultRand) Intn(int) int { return 0 }

func TestEngine_maxFlushBytesNegatif_ditolak(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"mode sinkron", Options{InsecureNoEncryption: true, MaxFlushBytes: -1}},
		{"mode worker latar", Options{InsecureNoEncryption: true, MaxFlushBytes: -1, Env: env.NewSim(1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := vfs.NewMem()
			if _, err := Open(fs, tc.opts); !errs.Is(err, "IC2004") {
				t.Fatalf("Open harus menolak MaxFlushBytes negatif dengan IC2004, dapat %v", err)
			}
			if names, err := fs.List("."); err != nil || len(names) != 0 {
				t.Fatalf("Open gagal meninggalkan file: %v (err=%v)", names, err)
			}
		})
	}
}

func TestEngine_walSyncFailureRejectsFurtherCommits(t *testing.T) {
	mem := vfs.NewMem()
	fs := vfs.NewFaulty(mem, vfs.Config{FsyncFail: 0.5}, &syncFaultRand{
		// Manifest dan CURRENT lolos; fsync WAL pertama gagal, berikutnya lolos.
		values: []float64{0.9, 0.9, 0.1, 0.9},
	})
	e, err := Open(fs, Options{InsecureNoEncryption: true})
	if err != nil {
		t.Fatal(err)
	}
	first := &wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("a"), []byte("1"))}}
	if err := e.Commit(first); err == nil {
		t.Fatal("first commit must report WAL fsync failure")
	}
	second := &wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("b"), []byte("2"))}}
	if err := e.Commit(second); err == nil {
		t.Fatal("commit after ambiguous WAL durability must be rejected")
	}
	if got := e.Seq(); got != 0 {
		t.Fatalf("visible sequence=%d, want 0", got)
	}
	if _, found, err := e.Get([]byte("a")); err != nil || found {
		t.Fatalf("failed commit visible before recovery: found=%v err=%v", found, err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	// Batch gagal dapat bertahan saat Close; commit baru tetap harus berurutan.
	reopened, err := Open(mem, Options{InsecureNoEncryption: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if got := reopened.Seq(); got > 1 {
		t.Fatalf("recovered sequence=%d, want at most ambiguous seq 1", got)
	}
	if got, found, err := reopened.Get([]byte("a")); err != nil || !found || string(got) != "1" {
		t.Fatalf("ambiguous batch recovery: value=%q found=%v err=%v", got, found, err)
	}
	if _, found, err := reopened.Get([]byte("b")); err != nil || found {
		t.Fatalf("rejected commit recovered: found=%v err=%v", found, err)
	}
	previous := reopened.Seq()
	third := &wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("c"), []byte("3"))}}
	if err := reopened.Commit(third); err != nil {
		t.Fatal(err)
	}
	if third.Seq != previous+1 || reopened.Seq() != previous+1 {
		t.Fatalf("sequence after recovery=%d, batch=%d, want %d", reopened.Seq(), third.Seq, previous+1)
	}
}
