package engine

import (
	"bytes"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/memtable"
	"github.com/Olyssara/IcoriaDB/internal/sstable"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

func TestEngine_estimatedBatchBytes_matchesMemtableDelta(t *testing.T) {
	b := &wal.Batch{Ops: []wal.Op{
		wal.OpPut(1, []byte("same"), []byte("large value")),
		wal.OpDelete(1, []byte("same")),
		wal.OpPut(1, []byte("other"), []byte("v")),
	}}
	mt := memtable.New(nil)
	applyBatch(mt, b)
	if got, want := estimatedBatchBytes(b), mt.Size(); got != want {
		t.Fatalf("estimatedBatchBytes=%d, memtable delta=%d", got, want)
	}
}

func TestEngine_blockCacheUsedByGetAndIterator(t *testing.T) {
	fs := vfs.NewMem()
	e, err := Open(fs, Options{InsecureNoEncryption: true, MemTableSize: 1, BlockCacheBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }()
	value := bytes.Repeat([]byte("cache-me-"), 32)
	if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("cache-key"), value)}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		got, found, err := e.Get([]byte("cache-key"))
		if err != nil || !found || !bytes.Equal(got, value) {
			t.Fatalf("Get = (%d bytes, %v, %v)", len(got), found, err)
		}
	}
	if e.blockCache == nil || e.blockCache.Hits() == 0 {
		t.Fatalf("engine cache not used: %#v", e.blockCache)
	}
	snapshot, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	beforeIteratorHits, _, _ := e.BlockCacheStats()
	iter, err := snapshot.NewIterator(nil, nil)
	if err != nil {
		snapshot.Release()
		t.Fatal(err)
	}
	iter.First()
	iter.Close()
	snapshot.Release()
	afterIteratorHits, _, _ := e.BlockCacheStats()
	if afterIteratorHits <= beforeIteratorHits {
		t.Fatal("iterator path did not reuse cached blocks")
	}
}

func TestEngine_compressionByLevel_appliesToFlush(t *testing.T) {
	makeSSTSize := func(t *testing.T, compression byte) int64 {
		t.Helper()
		fs := vfs.NewMem()
		e, err := Open(fs, Options{InsecureNoEncryption: true, CompressionByLevel: [NumLevels]byte{compression}})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("key"), bytes.Repeat([]byte("compressible-value-"), 1024))}}); err != nil {
			t.Fatal(err)
		}
		if err := e.Close(); err != nil {
			t.Fatal(err)
		}
		info, err := fs.Stat("sst/000001.sst")
		if err != nil {
			t.Fatal(err)
		}
		return info.Size
	}

	plain := makeSSTSize(t, sstable.CompressionNone)
	lz4 := makeSSTSize(t, sstable.CompressionLZ4)
	zstd := makeSSTSize(t, sstable.CompressionZSTD)
	if lz4 >= plain {
		t.Fatalf("lz4 SST size %d, expected smaller than plain %d", lz4, plain)
	}
	if zstd >= plain {
		t.Fatalf("zstd SST size %d, expected smaller than plain %d", zstd, plain)
	}
}

func TestEngine_compressionByLevel_rejectsUnknown(t *testing.T) {
	if _, err := Open(vfs.NewMem(), Options{InsecureNoEncryption: true, CompressionByLevel: [NumLevels]byte{99}}); err == nil {
		t.Fatal("expected invalid compression error")
	}
}

func setup(t *testing.T) (*vfs.MemFS, *VersionSet) {
	t.Helper()
	fs := vfs.NewMem()
	log, _, err := manifest.Open(fs, manifest.Options{Comparator: "icoria"})
	if err != nil {
		t.Fatal(err)
	}
	return fs, NewVersionSet(fs, log)
}

// fillMem mengisi memtable sesuai operasi referensi (model).
func fillMem(mt *memtable.Memtable, ops []op) {
	for _, o := range ops {
		if o.del {
			_ = mt.Add([]byte(o.key), ^o.ts, nil)
		} else {
			_ = mt.Add([]byte(o.key), ^o.ts, []byte(o.val))
		}
	}
}

type op struct {
	key, val string
	ts       uint64
	del      bool
}

type histEntry struct {
	ts  uint64
	val string
	del bool
}

func TestFlush_memtableKeSST_roundtrip_model(t *testing.T) {
	fs, vs := setup(t)
	mt := memtable.New(nil)

	// model referensi: riwayat lengkap per kunci (memtable menyimpan
	// semua versi — SST juga harus memuat semuanya)
	hist := map[string][]histEntry{}
	ops := []op{}
	for i := 0; i < 300; i++ {
		k := fmt.Sprintf("k%03d", i%80)
		ts := uint64(i + 1)
		if i%7 == 3 { // hapus sebagian
			ops = append(ops, op{key: k, ts: ts, del: true})
			hist[k] = append(hist[k], histEntry{ts: ts, del: true})
		} else {
			ops = append(ops, op{key: k, val: fmt.Sprintf("v%d", i), ts: ts})
			hist[k] = append(hist[k], histEntry{ts: ts, val: fmt.Sprintf("v%d", i)})
		}
	}
	fillMem(mt, ops)

	meta, err := FlushSSTable(mt, vs, FlushOptions{WALNumber: 1, LastSeq: 300})
	if err != nil {
		t.Fatal(err)
	}
	if meta == nil || meta.Level != 0 || meta.FileID != 1 {
		t.Fatalf("meta salah: %+v", meta)
	}
	if meta.MinTS != 1 || meta.MaxTS != 300 {
		t.Fatalf("rentang ts salah: %d..%d", meta.MinTS, meta.MaxTS)
	}
	if meta.Smallest[0] != 'k' || string(meta.Largest)[:1] != "k" {
		t.Fatalf("key range salah: %q..%q", meta.Smallest, meta.Largest)
	}

	// versi pasca-flush berisi file
	cur := vs.Current()
	if len(cur.Files[0]) != 1 || cur.Files[0][0].FileID != 1 {
		t.Fatalf("versi: %+v", cur.Files[0])
	}

	// baca SST langsung: tiap kunci = riwayat model urut terbaru dulu
	rev := map[string][]histEntry{}
	for k, hs := range hist {
		for i := len(hs) - 1; i >= 0; i-- {
			rev[k] = append(rev[k], hs[i])
		}
	}
	r, err := sstable.OpenReader(fs, fmt.Sprintf("sst/%06d.sst", meta.FileID))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	it, err := r.Iter()
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, hs := range hist {
		total += len(hs)
	}
	n := 0
	idx := map[string]int{}
	for ; it.Valid(); it.Next() {
		ik := it.Key()
		if len(ik) < 9 {
			t.Fatalf("kunci internal pendek: %x", ik)
		}
		user := ik[:len(ik)-9]
		ts := ^binary.BigEndian.Uint64(ik[len(ik)-9 : len(ik)-1])
		kind := ik[len(ik)-1]
		pos := idx[string(user)]
		hs := rev[string(user)]
		if pos >= len(hs) {
			t.Fatalf("kunci %q ts %d melebihi riwayat", user, ts)
		}
		h := hs[pos]
		idx[string(user)]++
		if h.ts != ts {
			t.Fatalf("kunci %q: ts %d mau %d", user, ts, h.ts)
		}
		if h.del {
			if kind != 2 || len(it.Value()) != 0 {
				t.Fatalf("kunci %q ts %d harus tombstone", user, ts)
			}
		} else if kind != 1 || string(it.Value()) != h.val {
			t.Fatalf("kunci %q ts %d: nilai %q mau %q", user, ts, it.Value(), h.val)
		}
		n++
	}
	if n != total {
		t.Fatalf("entri = %d, mau %d", n, total)
	}
}

func TestFlush_memtableKosong_noEdit(t *testing.T) {
	fs, vs := setup(t)
	mt := memtable.New(nil)
	meta, err := FlushSSTable(mt, vs, FlushOptions{})
	if err != nil || meta != nil {
		t.Fatalf("memtable kosong harus no-op: meta=%v err=%v", meta, err)
	}
	names, _ := fs.List("sst")
	if len(names) != 0 {
		t.Fatalf("tak boleh ada file: %v", names)
	}
}

func TestFlush_duaFlush_idNaik_versiDuaFile(t *testing.T) {
	_, vs := setup(t)
	for i := 1; i <= 2; i++ {
		mt := memtable.New(nil)
		_ = mt.Add([]byte(fmt.Sprintf("k%d", i)), ^uint64(i), []byte("v"))
		meta, err := FlushSSTable(mt, vs, FlushOptions{WALNumber: uint64(i), LastSeq: uint64(i)})
		if err != nil {
			t.Fatal(err)
		}
		if meta.FileID != uint64(i) {
			t.Fatalf("fileID = %d, mau %d", meta.FileID, i)
		}
	}
	cur := vs.Current()
	if len(cur.Files[0]) != 2 || cur.NextFileNum != 3 {
		t.Fatalf("versi salah: %+v next=%d", cur.Files[0], cur.NextFileNum)
	}
	if cur.LastSeq != 2 || cur.LogNumber != 2 {
		t.Fatalf("skalar edit hilang: %+v", cur)
	}
}

func TestVersionSet_refcount_fileHidupSampaiRelease(t *testing.T) {
	fs, vs := setup(t)
	mt := memtable.New(nil)
	_ = mt.Add([]byte("a"), ^uint64(1), []byte("1"))
	meta, err := FlushSSTable(mt, vs, FlushOptions{})
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("sst/%06d.sst", meta.FileID)

	// pinjam versi, hapus file lewat edit
	v := vs.Acquire()
	if err := vs.Append(&manifest.Edit{DeletedFiles: []manifest.FileMeta{{Level: 0, FileID: meta.FileID}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Stat(name); err != nil {
		t.Fatal("file harus hidup selama dipinjam:", err)
	}
	vs.Release(v)

	if _, err := fs.Stat(name); err == nil {
		t.Fatal("file harus terhapus setelah release")
	}
	if _, err := fs.Stat(name); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("stat = %v, mau ErrNotExist", err)
	}
}

func TestVersionSet_cleanObsolete_fileYatim(t *testing.T) {
	fs, vs := setup(t)
	// file yatim: ditulis tapi tidak pernah masuk manifest
	f, err := fs.Create("sst/000999.sst")
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if err := vs.CleanObsolete(); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Stat("sst/000999.sst"); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("yatim harus terhapus: %v", err)
	}
}

func TestFlush_sha384_cocokDenganIsiFile(t *testing.T) {
	fs, vs := setup(t)
	mt := memtable.New(nil)
	_ = mt.Add([]byte("a"), ^uint64(5), []byte("nilai"))
	meta, err := FlushSSTable(mt, vs, FlushOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// hash ulang manual
	f, err := fs.Open(fmt.Sprintf("sst/%06d.sst", meta.FileID))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	st, _ := f.Stat()
	buf := make([]byte, st.Size)
	if _, err := f.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if want := sha512.Sum384(buf); want != meta.SHA384 {
		t.Fatal("SHA-384 tidak cocok dengan isi file")
	}
}

type manifestSyncCountFS struct {
	vfs.FS
	syncs int
}

type manifestSyncCountFile struct {
	vfs.File
	fs       *manifestSyncCountFS
	manifest bool
}

func (f manifestSyncCountFile) Sync() error {
	if f.manifest {
		f.fs.syncs++
	}
	return f.File.Sync()
}

func (fs *manifestSyncCountFS) Create(name string) (vfs.File, error) {
	f, err := fs.FS.Create(name)
	if err != nil {
		return nil, err
	}
	return manifestSyncCountFile{File: f, fs: fs, manifest: strings.HasPrefix(name, "MANIFEST-")}, nil
}

func TestEngine_flushOldest_singleManifestSync(t *testing.T) {
	fs := &manifestSyncCountFS{FS: vfs.NewMem()}
	e, err := Open(fs, Options{InsecureNoEncryption: true, MemTableSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close() }()

	before := fs.syncs
	if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("k"), []byte("v"))}}); err != nil {
		t.Fatal(err)
	}
	if got := fs.syncs - before; got != 1 {
		t.Fatalf("manifest sync count = %d, want 1", got)
	}
	if cur := e.vs.Current(); cur.LogNumber != e.wal.SegmentNum() {
		t.Fatalf("LogNumber = %d, want %d", cur.LogNumber, e.wal.SegmentNum())
	}
}
