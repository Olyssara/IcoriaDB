package kv

import (
	"context"
	"errors"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// syncFailFS menggagalkan fsync file setelah fail diaktifkan.
type syncFailFS struct {
	vfs.FS
	fail bool
}

type syncFailFile struct {
	vfs.File
	fs *syncFailFS
}

func (f *syncFailFS) Create(name string) (vfs.File, error) {
	file, err := f.FS.Create(name)
	if err != nil {
		return nil, err
	}
	return &syncFailFile{File: file, fs: f}, nil
}

func (f *syncFailFile) Sync() error {
	if f.fs.fail {
		return errors.New("fsync gagal (uji)")
	}
	return f.File.Sync()
}

func snapshotSeq(t *testing.T, db *DB) uint64 {
	t.Helper()
	snap, err := db.NewSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Release()
	return snap.Seq()
}

func putSeq(t *testing.T, db *DB, key string) uint64 {
	t.Helper()
	b := db.NewBatch()
	b.Put([]byte(key), []byte("v"))
	if err := db.Apply(b); err != nil {
		t.Fatal(err)
	}
	return b.Seq()
}

func TestSeq_commitDanSnapshot_naikKetatMelewatiReopen(t *testing.T) {
	fs := vfs.NewMem()
	opts := &Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true}
	var last uint64
	// Buka-tutup berulang: Close menuang memtable, jadi seq harus pulih dari
	// manifest walaupun WAL sudah tidak memuat batch lama.
	for range 3 {
		db, err := Open("data", opts)
		if err != nil {
			t.Fatal(err)
		}
		if got := snapshotSeq(t, db); got != last {
			t.Fatalf("seq snapshot setelah buka = %d, mau %d", got, last)
		}
		for range 3 {
			seq := putSeq(t, db, "k")
			if seq <= last {
				t.Fatalf("seq commit = %d, tidak naik dari %d", seq, last)
			}
			if got := snapshotSeq(t, db); got != seq {
				t.Fatalf("seq snapshot = %d, mau %d", got, seq)
			}
			last = seq
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSeq_snapshotLama_tidakBerubahOlehCommit(t *testing.T) {
	db, _ := openDB(t)
	defer func() { _ = db.Close() }()
	first := putSeq(t, db, "a")
	snap, err := db.NewSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Release()
	putSeq(t, db, "b")
	if snap.Seq() != first {
		t.Fatalf("seq snapshot = %d, mau %d", snap.Seq(), first)
	}
	if _, err := snap.Get([]byte("b")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("commit setelah snapshot terlihat: %v", err)
	}
}

func TestSeq_applyGagalAtauKosong_nol(t *testing.T) {
	db, _ := openDB(t)
	defer func() { _ = db.Close() }()
	b := db.NewBatch()
	b.Put([]byte("k"), []byte("v"))
	if err := db.Apply(b); err != nil || b.Seq() == 0 {
		t.Fatalf("seq = %d, err = %v", b.Seq(), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := db.ApplyContext(ctx, b); !errors.Is(err, context.Canceled) || b.Seq() != 0 {
		t.Fatalf("setelah batal: seq = %d, err = %v", b.Seq(), err)
	}
	b.Reset()
	if err := db.Apply(b); err != nil || b.Seq() != 0 {
		t.Fatalf("batch kosong: seq = %d, err = %v", b.Seq(), err)
	}
}

func TestSeq_fsyncGagal_nolDanTidakTerlihat(t *testing.T) {
	fs := &syncFailFS{FS: vfs.NewMem()}
	db, err := Open("data", &Options{InsecureNoEncryption: true, FS: fs, SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	before := putSeq(t, db, "a")
	fs.fail = true
	b := db.NewBatch()
	b.Put([]byte("b"), []byte("v"))
	if err := db.Apply(b); err == nil || b.Seq() != 0 {
		t.Fatalf("seq = %d, err = %v", b.Seq(), err)
	}
	if got := snapshotSeq(t, db); got != before {
		t.Fatalf("seq snapshot = %d, mau %d", got, before)
	}
}
