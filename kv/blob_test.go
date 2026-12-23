package kv

import (
	"bytes"
	"os"
	"testing"
)

func TestDB_blobValueSeparationReopenAndGC(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, &Options{InsecureNoEncryption: true,
		MemTableSize:       1,
		MaxFlushBytes:      1 << 20,
		BlobThresholdBytes: 64,
		SyncAlways:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	val := bytes.Repeat([]byte("kv-blob-"), 40)
	if err := db.Put([]byte("big"), val); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("small"), []byte("inline")); err != nil {
		t.Fatal(err)
	}
	got, err := db.Get([]byte("big"))
	if err != nil || !bytes.Equal(got, val) {
		t.Fatalf("Get big len=%d err=%v", len(got), err)
	}
	if got, err := db.Get([]byte("small")); err != nil || string(got) != "inline" {
		t.Fatalf("Get small = %q, %v", got, err)
	}
	if n, err := db.GCBlobs(); err != nil || n != 0 {
		t.Fatalf("GCBlobs = %d, %v", n, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir + "/blob")
	if err != nil || len(entries) == 0 {
		t.Fatalf("blob dir = %v, err=%v", entries, err)
	}
	// Reopen tanpa opsi blob tetap bisa membaca pointer blob yang ada.
	db2, err := Open(dir, &Options{InsecureNoEncryption: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db2.Close() }()
	got, err = db2.Get([]byte("big"))
	if err != nil || !bytes.Equal(got, val) {
		t.Fatalf("reopen Get big len=%d err=%v", len(got), err)
	}
}
