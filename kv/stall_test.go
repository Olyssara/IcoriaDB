package kv

import (
	"errors"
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
		{"positif tanpa background", Options{FS: vfs.NewMem(), WriteStallTimeout: time.Second}, "IC2004"},
		{"negatif", Options{FS: vfs.NewMem(), WriteStallTimeout: -time.Second}, "IC2004"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Open("stall", &tc.opts); !errs.Is(err, tc.wantErr) {
				t.Fatalf("Open harus menolak dengan %s, dapat %v", tc.wantErr, err)
			}
		})
	}
}

func TestDB_backgroundCompaction_requiresBackgroundFlush(t *testing.T) {
	_, err := Open("bgcompaction", &Options{FS: vfs.NewMem(), BackgroundCompaction: true})
	if !errs.Is(err, "IC2004") {
		t.Fatalf("Open harus menolak BackgroundCompaction tanpa BackgroundFlush dengan IC2004, dapat %v", err)
	}
}

func TestDB_mapErr_writeStallTimeout(t *testing.T) {
	err := mapErr(errs.New("IC6003", "uji", nil))
	if !errors.Is(err, ErrWriteStall) {
		t.Fatalf("mapErr(IC6003) = %v, mau ErrWriteStall", err)
	}
}

func TestDB_stats_initialSnapshot(t *testing.T) {
	db, err := Open("stats", &Options{FS: vfs.NewMem()})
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
