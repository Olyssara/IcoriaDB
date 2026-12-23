package engine

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/blob"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/memtable"
	"github.com/Olyssara/IcoriaDB/internal/sstable"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

func readRawFile(t *testing.T, fs vfs.FS, name string) []byte {
	t.Helper()
	f, err := fs.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, st.Size)
	if _, err := f.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	return buf
}

func writeRawFile(t *testing.T, fs vfs.FS, name string, data []byte) {
	t.Helper()
	f, err := fs.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(data, 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestEngine_blob_valueSeparationRoundtripSnapshotAndReopen(t *testing.T) {
	fs := vfs.NewMem()
	e, err := Open(fs, Options{InsecureNoEncryption: true, MemTableSize: 1, BlobThresholdBytes: 64, L0Trigger: 100})
	if err != nil {
		t.Fatal(err)
	}
	big1 := bytes.Repeat([]byte("A"), 300)
	big2 := bytes.Repeat([]byte("B"), 180)
	small := []byte("nilai-kecil")
	if err := e.Commit(&wal.Batch{Ops: []wal.Op{
		wal.OpPut(1, []byte("big1"), big1),
		wal.OpPut(1, []byte("small"), small),
		wal.OpPut(1, []byte("big2"), big2),
	}}); err != nil {
		t.Fatal(err)
	}
	v := e.vs.Current()
	if len(v.Blobs) != 1 || len(v.Files[0]) != 1 {
		t.Fatalf("versi pasca-flush: files=%d blobs=%d", len(v.Files[0]), len(v.Blobs))
	}
	// SST harus menyimpan pointer untuk nilai besar dan inline untuk kecil.
	src, err := openSSTSource(fs, v.Files[0][0], nil)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]byte{}
	for src.Valid() {
		ik, _ := src.Entry()
		kinds[string(ik.User)] = ik.Kind
		src.Next()
	}
	if err := src.Err(); err != nil {
		t.Fatal(err)
	}
	src.Close()
	if kinds["big1"] != sstable.KindBlobPtr || kinds["big2"] != sstable.KindBlobPtr || kinds["small"] != sstable.KindValue {
		t.Fatalf("kind SST salah: %v", kinds)
	}
	for k, want := range map[string][]byte{"big1": big1, "big2": big2, "small": small} {
		got, found, err := e.Get([]byte(k))
		if err != nil || !found || !bytes.Equal(got, want) {
			t.Fatalf("Get(%q) len=%d found=%v err=%v", k, len(got), found, err)
		}
	}
	// Iterator snapshot harus meresolusi pointer blob.
	snap, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	it, err := snap.NewIterator(nil, nil)
	if err != nil {
		snap.Release()
		t.Fatal(err)
	}
	gotIter := map[string][]byte{}
	for it.First(); it.Valid(); it.Next() {
		gotIter[string(it.Key().User)] = append([]byte(nil), it.Value()...)
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	it.Close()
	snap.Release()
	for k, want := range map[string][]byte{"big1": big1, "big2": big2, "small": small} {
		if !bytes.Equal(gotIter[k], want) {
			t.Fatalf("iterator %q len=%d", k, len(gotIter[k]))
		}
	}
	// Overwrite + tombstone pada flush berikutnya.
	newBig1 := bytes.Repeat([]byte("C"), 250)
	if err := e.Commit(&wal.Batch{Ops: []wal.Op{
		wal.OpPut(1, []byte("big1"), newBig1),
		wal.OpDelete(1, []byte("big2")),
	}}); err != nil {
		t.Fatal(err)
	}
	if got, found, err := e.Get([]byte("big1")); err != nil || !found || !bytes.Equal(got, newBig1) {
		t.Fatalf("overwrite big1: found=%v err=%v", found, err)
	}
	if got, found, err := e.Get([]byte("big2")); err != nil || found || got != nil {
		t.Fatalf("tombstone big2: found=%v len=%d err=%v", found, len(got), err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	// Reopen tanpa opsi blob tetap bisa membaca pointer yang sudah ada.
	e2, err := Open(fs, Options{InsecureNoEncryption: true, L0Trigger: 100})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e2.Close() }()
	if got, found, err := e2.Get([]byte("big1")); err != nil || !found || !bytes.Equal(got, newBig1) {
		t.Fatalf("reopen big1: found=%v len=%d err=%v", found, len(got), err)
	}
	if got, found, err := e2.Get([]byte("small")); err != nil || !found || !bytes.Equal(got, small) {
		t.Fatalf("reopen small: found=%v err=%v", found, err)
	}
	if _, found, err := e2.Get([]byte("big2")); err != nil || found {
		t.Fatalf("reopen tombstone big2: found=%v err=%v", found, err)
	}
}

func TestEngine_blob_compactionRewriteDeletesOldBlob(t *testing.T) {
	fs := vfs.NewMem()
	e, err := Open(fs, Options{InsecureNoEncryption: true, MemTableSize: 1, BlobThresholdBytes: 64, L0Trigger: 2})
	if err != nil {
		t.Fatal(err)
	}
	oldBlobs := map[uint64]struct{}{}
	vals := map[string][]byte{}
	for i := 0; i < 4; i++ {
		k := fmt.Sprintf("k%d", i)
		val := bytes.Repeat([]byte{byte('a' + i)}, 200+i*10)
		vals[k] = val
		if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte(k), val)}}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			for id := range e.vs.Current().Blobs {
				oldBlobs[id] = struct{}{}
			}
		}
	}
	// Dua commit pertama sudah terkompaksi ke L1; blob lamanya hilang.
	v := e.vs.Current()
	if len(v.Files[1]) == 0 {
		t.Fatal("compaction tidak menghasilkan file L1")
	}
	for id := range oldBlobs {
		if _, ok := v.Blobs[id]; ok {
			t.Fatalf("blob lama %d masih tercatat di manifest", id)
		}
		if _, err := fs.Stat(blobName(id)); !errors.Is(err, vfs.ErrNotExist) {
			t.Fatalf("blob lama %d masih ada di disk: %v", id, err)
		}
	}
	for k, want := range vals {
		got, found, err := e.Get([]byte(k))
		if err != nil || !found || !bytes.Equal(got, want) {
			t.Fatalf("Get(%q) found=%v err=%v", k, found, err)
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestEngine_blob_encryptedCanaryAndMissingKeyring(t *testing.T) {
	fs := vfs.NewMem()
	master := bytes.Repeat([]byte{0x42}, 32)
	kr, err := crypto.NewKeyring(master, 1, env.NewRand(123))
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(fs, Options{
		MemTableSize: 1, BlobThresholdBytes: 64, L0Trigger: 100,
		Keyring: kr, Rnd: env.NewRand(124),
	})
	if err != nil {
		t.Fatal(err)
	}
	const canary = "TOPSECRET-BLOB-CANARY"
	secret := append([]byte(canary), bytes.Repeat([]byte("x"), 300)...)
	if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("secret"), secret)}}); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	names, err := fs.List("blob")
	if err != nil || len(names) != 1 {
		t.Fatalf("file blob = %v, err=%v", names, err)
	}
	raw := readRawFile(t, fs, "blob/"+names[0])
	if raw[4] != blob.FileTypeBlob || raw[5]&1 == 0 {
		t.Fatalf("header blob bukan terenkripsi: type=%d flags=%d", raw[4], raw[5])
	}
	if bytes.Contains(raw, []byte(canary)) || bytes.Contains(raw, secret) {
		t.Fatal("plaintext bocor di file blob terenkripsi")
	}
	// Reopen dengan master key yang sama (keyring baru) berhasil membaca.
	kr2, err := crypto.NewKeyring(master, 1, env.NewRand(125))
	if err != nil {
		t.Fatal(err)
	}
	e2, err := Open(fs, Options{L0Trigger: 100, Keyring: kr2, Rnd: env.NewRand(126)})
	if err != nil {
		t.Fatal(err)
	}
	got, found, err := e2.Get([]byte("secret"))
	if err != nil || !found || !bytes.Equal(got, secret) {
		t.Fatalf("Get terenkripsi found=%v len=%d err=%v", found, len(got), err)
	}
	if err := e2.Close(); err != nil {
		t.Fatal(err)
	}
	// Tanpa keyring, mode required menolak Open dengan IC7002.
	if _, err := Open(fs, Options{L0Trigger: 100}); !errs.Is(err, "IC7002") {
		t.Fatalf("Open tanpa keyring harus IC7002, dapat %v", err)
	}
	// Keyring salah juga ditolak saat unwrap DEK manifest.
	if _, err := Open(fs, Options{L0Trigger: 100, Keyring: wrongKR(t, 127), Rnd: env.NewRand(128)}); !errs.Is(err, "IC7001") {
		t.Fatalf("Open dengan keyring salah harus IC7001, dapat %v", err)
	}
}

func wrongKR(t *testing.T, seed uint64) *crypto.Keyring {
	t.Helper()
	kr, err := crypto.NewKeyring(bytes.Repeat([]byte{0x99}, 32), 1, env.NewRand(seed))
	if err != nil {
		t.Fatal(err)
	}
	return kr
}

func TestEngine_blob_corruptionRejected(t *testing.T) {
	fs := vfs.NewMem()
	e, err := Open(fs, Options{InsecureNoEncryption: true, MemTableSize: 1, BlobThresholdBytes: 64, L0Trigger: 100})
	if err != nil {
		t.Fatal(err)
	}
	val := bytes.Repeat([]byte("payload-"), 100)
	if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("k"), val)}}); err != nil {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	names, err := fs.List("blob")
	if err != nil || len(names) != 1 {
		t.Fatalf("blob = %v err=%v", names, err)
	}
	name := "blob/" + names[0]
	raw := readRawFile(t, fs, name)
	raw[len(raw)-1] ^= 0x80 // rusakkan isi record
	writeRawFile(t, fs, name, raw)
	e2, err := Open(fs, Options{InsecureNoEncryption: true, L0Trigger: 100})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e2.Close() }()
	got, found, err := e2.Get([]byte("k"))
	if err == nil || !errs.Is(err, "IC1001") {
		t.Fatalf("blob korup harus IC1001, found=%v len=%d err=%v", found, len(got), err)
	}
	if got != nil || found {
		t.Fatalf("data parsial dikembalikan: found=%v len=%d", found, len(got))
	}
}

func makeLowLiveBlob(t *testing.T) (*vfs.MemFS, *VersionSet, uint64, []byte) {
	t.Helper()
	fs := vfs.NewMem()
	log, _, err := manifest.Open(fs, manifest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	vs := NewVersionSet(fs, log)
	mt := memtable.New(nil)
	var latest []byte
	for i := 1; i <= 6; i++ {
		latest = bytes.Repeat([]byte{byte('a' + i)}, 200)
		if err := mt.Add([]byte("hot"), ^uint64(i), latest); err != nil {
			t.Fatal(err)
		}
	}
	if err := mt.Add([]byte("cold"), ^uint64(10), bytes.Repeat([]byte("z"), 200)); err != nil {
		t.Fatal(err)
	}
	if _, err := FlushSSTable(mt, vs, FlushOptions{BlobThresholdBytes: 64}); err != nil {
		t.Fatal(err)
	}
	v := vs.Current()
	if len(v.Blobs) != 1 {
		t.Fatalf("blob metadata = %d", len(v.Blobs))
	}
	var oldID uint64
	for id, b := range v.Blobs {
		oldID = id
		if !blobNeedsGC(b) {
			t.Fatalf("blob %+v harus memenuhi syarat GC", b)
		}
	}
	return fs, vs, oldID, latest
}

func collectMerge(t *testing.T, fs vfs.FS, v *manifest.Version) map[string][]byte {
	t.Helper()
	it, err := Merge(fs, v, nil, SnapAll, true)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	out := map[string][]byte{}
	for it.First(); it.Valid(); it.Next() {
		out[string(it.Key().User)] = append([]byte(nil), it.Value()...)
	}
	if err := it.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBlob_GC_rewritesLowLiveBlobAndDeletesOldFile(t *testing.T) {
	fs, vs, oldID, latest := makeLowLiveBlob(t)
	v0 := vs.Current()
	oldMeta := v0.Blobs[oldID]
	before := collectMerge(t, fs, v0)
	if !bytes.Equal(before["hot"], latest) {
		t.Fatalf("nilai hot sebelum GC berbeda: len=%d", len(before["hot"]))
	}
	e := &Engine{fs: fs, vs: vs, opts: Options{InsecureNoEncryption: true, BlobThresholdBytes: 64}}
	n, err := e.GCBlobs()
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("GCBlobs menjalankan %d job, mau 1", n)
	}
	v1 := vs.Current()
	if _, ok := v1.Blobs[oldID]; ok {
		t.Fatal("blob lama masih tercatat di manifest")
	}
	if _, err := fs.Stat(blobName(oldID)); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("file blob lama masih ada: %v", err)
	}
	if len(v1.Blobs) != 1 {
		t.Fatalf("blob baru = %d", len(v1.Blobs))
	}
	for id, b := range v1.Blobs {
		if b.FileID == oldID || b.LiveBytes > b.Size || b.LiveBytes == 0 {
			t.Fatalf("metadata blob baru salah: %+v", b)
		}
		if b.Size >= oldMeta.Size {
			t.Fatalf("blob baru %d byte harus lebih kecil dari %d", b.Size, oldMeta.Size)
		}
		if _, err := fs.Stat(blobName(id)); err != nil {
			t.Fatalf("file blob baru hilang: %v", err)
		}
	}
	after := collectMerge(t, fs, v1)
	if !bytes.Equal(after["hot"], latest) || !bytes.Equal(after["cold"], before["cold"]) {
		t.Fatal("nilai setelah GC berubah")
	}
	if n2, err := e.GCBlobs(); err != nil || n2 != 0 {
		t.Fatalf("GC kedua = %d, %v", n2, err)
	}
}

func TestBlob_GC_snapshotPinnedVersionRetainsOldBlob(t *testing.T) {
	fs, vs, oldID, latest := makeLowLiveBlob(t)
	pinned := vs.Acquire()
	e := &Engine{fs: fs, vs: vs, opts: Options{InsecureNoEncryption: true, BlobThresholdBytes: 64}}
	if _, err := e.GCBlobs(); err != nil {
		t.Fatal(err)
	}
	if _, ok := vs.Current().Blobs[oldID]; ok {
		t.Fatal("blob lama harus keluar dari versi current")
	}
	if _, err := fs.Stat(blobName(oldID)); err != nil {
		t.Fatalf("file blob lama harus dipertahankan selama versi dipin: %v", err)
	}
	got := collectMerge(t, fs, pinned)
	if !bytes.Equal(got["hot"], latest) || len(got["cold"]) == 0 {
		t.Fatal("versi pinned tidak bisa membaca blob lama")
	}
	vs.Release(pinned)
	if _, err := fs.Stat(blobName(oldID)); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("file blob lama harus dihapus setelah Release: %v", err)
	}
}

type blobFaultFS struct {
	vfs.FS
	mu          sync.Mutex
	failCreate  bool
	failSync    bool
	failWriteAt int
	writes      int
}

func (f *blobFaultFS) Create(name string) (vfs.File, error) {
	if strings.HasPrefix(name, "blob/") && f.failCreate {
		return nil, errs.New("IC1004", "injeksi create blob", nil)
	}
	file, err := f.FS.Create(name)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(name, "blob/") {
		return &blobFaultFile{File: file, fs: f}, nil
	}
	return file, nil
}

type blobFaultFile struct {
	vfs.File
	fs *blobFaultFS
}

func (f *blobFaultFile) WriteAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	f.fs.writes++
	n := f.fs.writes
	fail := f.fs.failWriteAt > 0 && n == f.fs.failWriteAt
	f.fs.mu.Unlock()
	if fail {
		return 0, errs.New("IC1004", "injeksi tulis blob", nil)
	}
	return f.File.WriteAt(p, off)
}

func (f *blobFaultFile) Sync() error {
	if f.fs.failSync {
		return errs.New("IC1004", "injeksi sync blob", nil)
	}
	return f.File.Sync()
}

func TestFlush_blobFaultCleansUpFilesAndKeepsVersion(t *testing.T) {
	cases := []struct {
		name string
		cfg  *blobFaultFS
	}{
		{"create", &blobFaultFS{failCreate: true}},
		{"write-header", &blobFaultFS{failWriteAt: 1}},
		{"write-record", &blobFaultFS{failWriteAt: 2}},
		{"sync", &blobFaultFS{failSync: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fsBase := vfs.NewMem()
			log, _, err := manifest.Open(fsBase, manifest.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = log.Close() }()
			vs := NewVersionSet(fsBase, log)
			fs := &blobFaultFS{FS: fsBase, failCreate: tc.cfg.failCreate, failSync: tc.cfg.failSync, failWriteAt: tc.cfg.failWriteAt}
			vs.fs = fs
			mt := memtable.New(nil)
			if err := mt.Add([]byte("k"), ^uint64(1), bytes.Repeat([]byte("v"), 200)); err != nil {
				t.Fatal(err)
			}
			if _, err := FlushSSTable(mt, vs, FlushOptions{BlobThresholdBytes: 64}); err == nil {
				t.Fatal("flush harus gagal akibat fault blob")
			}
			if len(vs.Current().Files) != 0 && len(vs.Current().Files[0]) != 0 {
				t.Fatalf("versi berubah padahal flush gagal: %+v", vs.Current().Files)
			}
			if len(vs.Current().Blobs) != 0 {
				t.Fatalf("metadata blob bertambah: %+v", vs.Current().Blobs)
			}
			for _, dir := range []string{"sst", "blob"} {
				names, _ := fsBase.List(dir)
				if len(names) != 0 {
					t.Fatalf("file yatim di %s setelah fault: %v", dir, names)
				}
			}
		})
	}
}

func TestFlush_blobAppendManifestFailCleanup(t *testing.T) {
	fs := vfs.NewMem()
	log, _, err := manifest.Open(fs, manifest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	vs := NewVersionSet(fs, log)
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	mt := memtable.New(nil)
	if err := mt.Add([]byte("k"), ^uint64(1), bytes.Repeat([]byte("v"), 200)); err != nil {
		t.Fatal(err)
	}
	if _, err := FlushSSTable(mt, vs, FlushOptions{BlobThresholdBytes: 64}); err == nil {
		t.Fatal("Append manifest harus gagal")
	}
	for _, dir := range []string{"sst", "blob"} {
		names, _ := fs.List(dir)
		if len(names) != 0 {
			t.Fatalf("file yatim di %s setelah append gagal: %v", dir, names)
		}
	}
	if len(vs.Current().Blobs) != 0 {
		t.Fatal("metadata blob bocor")
	}
}

func TestFlush_blobAmbiguousManifestRetainsFilesForReopen(t *testing.T) {
	base := vfs.NewMem()
	fs := &flushFaultFS{
		FS:      base,
		point:   "manifest-sync",
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	fs.releaseFlush()
	log, _, err := manifest.Open(fs, manifest.Options{SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	vs := NewVersionSet(fs, log)
	val := bytes.Repeat([]byte("secret-value"), 30)
	mt := memtable.New(nil)
	if err := mt.Add([]byte("k"), ^uint64(1), val); err != nil {
		t.Fatal(err)
	}
	fs.arm()
	_, err = FlushSSTable(mt, vs, FlushOptions{BlobThresholdBytes: 64})
	if !errors.Is(err, manifest.ErrAppendAmbiguous) {
		t.Fatalf("error harus ambigu, dapat %v", err)
	}
	// File SST + blob harus tetap ada untuk reopen.
	blobs, _ := base.List("blob")
	ssts, _ := base.List("sst")
	if len(blobs) != 1 || len(ssts) != 1 {
		t.Fatalf("file pasca-ambigu: blob=%v sst=%v", blobs, ssts)
	}
	log2, version, err := manifest.Open(base, manifest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log2.Close() }()
	if len(version.Blobs) != 1 || len(version.Files[0]) != 1 {
		t.Fatalf("versi recovered: blobs=%d sst=%d", len(version.Blobs), len(version.Files[0]))
	}
	got := collectMerge(t, base, version)
	if !bytes.Equal(got["k"], val) {
		t.Fatalf("nilai recovered len=%d", len(got["k"]))
	}
}

func TestBlobResolver_rejectsBadPointers(t *testing.T) {
	fs := vfs.NewMem()
	w, err := blob.OpenWriter(fs, "blob/000009.blob", blob.Options{FileID: 9})
	if err != nil {
		t.Fatal(err)
	}
	p, err := w.Append([]byte("k"), []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	meta := manifest.BlobMeta{FileID: 9, Size: 10000, LiveBytes: 1000}
	r := newBlobResolver(fs, map[uint64]manifest.BlobMeta{9: meta}, nil)
	defer r.Close()
	if _, err := r.Resolve([]byte("k"), p.Encode()); err != nil {
		t.Fatalf("pointer valid gagal: %v", err)
	}
	badPtrs := [][]byte{
		nil,
		{0, 1, 1},
		(blob.Ptr{FileID: 9, Offset: 100, Length: 5000}).Encode(), // melewati metadata size
		(blob.Ptr{FileID: 10, Offset: 1, Length: 1}).Encode(),     // file tidak terdaftar
	}
	for _, bp := range badPtrs {
		if _, err := r.Resolve([]byte("k"), bp); !errs.Is(err, "IC1001") {
			t.Fatalf("pointer rusak %v harus IC1001, dapat %v", bp, err)
		}
	}
	// Key tidak cocok dengan record blob ditolak.
	if _, err := r.Resolve([]byte("other"), p.Encode()); !errs.Is(err, "IC1001") {
		t.Fatalf("key salah harus IC1001, dapat %v", err)
	}
}
