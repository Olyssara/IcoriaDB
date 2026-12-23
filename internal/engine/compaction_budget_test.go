package engine

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/memtable"
	"github.com/Olyssara/IcoriaDB/internal/sstable"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

func flushBudgetBatch(t *testing.T, vs *VersionSet, seq uint64, lvl int, kvs map[string][]byte, opts FlushOptions) manifest.FileMeta {
	t.Helper()
	mt := memtable.New(nil)
	for k, v := range kvs {
		if err := mt.Add([]byte(k), ^seq, v); err != nil {
			t.Fatal(err)
		}
	}
	meta, err := FlushSSTable(mt, vs, opts)
	if err != nil {
		t.Fatal(err)
	}
	if lvl == 0 {
		return *meta
	}
	demoted := *meta
	demoted.Level = lvl
	if err := vs.Append(&manifest.Edit{
		DeletedFiles: []manifest.FileMeta{{Level: 0, FileID: meta.FileID}},
		NewFiles:     []manifest.FileMeta{demoted},
	}); err != nil {
		t.Fatal(err)
	}
	return demoted
}

func applyBudgetModel(model map[string][]byte, kvs map[string][]byte) {
	for k, v := range kvs {
		if v == nil {
			delete(model, k)
			continue
		}
		model[k] = append([]byte(nil), v...)
	}
}

func TestCompactionBudget_negativeRejectedAndZeroLegacy(t *testing.T) {
	if _, err := Open(vfs.NewMem(), Options{InsecureNoEncryption: true, CompactionMemoryBytes: -1}); !errs.Is(err, "IC2004") {
		t.Fatalf("Open harus menolak CompactionMemoryBytes negatif dengan IC2004, dapat %v", err)
	}

	fs := vfs.NewMem()
	vs, _ := buildFlushed(t, fs, 5, 0, func(i int) map[string][]byte {
		return map[string][]byte{fmt.Sprintf("k%d", i): []byte("v")}
	})
	defer func() { _ = vs.log.Close() }()

	legacy := pickCompaction(vs.Current(), 4, 1<<20)
	budgeted, err := pickCompactionBudgeted(vs.Current(), 4, 1<<20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if legacy == nil || budgeted == nil {
		t.Fatal("job L0 harus terpilih pada budget 0")
	}
	if legacy.outLvl != budgeted.outLvl || len(legacy.inputs) != len(budgeted.inputs) {
		t.Fatalf("budget 0 mengubah selector: legacy=%+v budgeted=%+v", legacy, budgeted)
	}
	for i := range legacy.inputs {
		if legacy.inputs[i].FileID != budgeted.inputs[i].FileID {
			t.Fatalf("input %d beda: %d vs %d", i, legacy.inputs[i].FileID, budgeted.inputs[i].FileID)
		}
	}
}

func TestCompactionBudget_estimateSaturatingAndAccountsOutputs(t *testing.T) {
	input := manifest.FileMeta{Size: 128, Smallest: []byte("a"), Largest: []byte("z")}
	base := estimateCompactionJobBytes([]manifest.FileMeta{input}, 1<<20)
	minBase := int64(compactionBuilderReserveBytes+compactionManifestBaseBytes) + compactionInputBytes(input)
	if base <= minBase {
		t.Fatalf("estimasi %d harus menyertakan cadangan metadata output di atas %d", base, minBase)
	}
	larger := estimateCompactionJobBytes([]manifest.FileMeta{
		input,
		{Size: 64, Smallest: []byte("b"), Largest: []byte("y")},
	}, 1<<20)
	if larger <= base {
		t.Fatalf("estimasi tidak monoton: 2 input=%d, 1 input=%d", larger, base)
	}

	maxMeta := manifest.FileMeta{Size: math.MaxInt64, Smallest: []byte("a"), Largest: []byte("z")}
	if got := estimateCompactionJobBytes([]manifest.FileMeta{maxMeta}, 1024); got != math.MaxInt64 {
		t.Fatalf("estimasi overflow tidak dijenuhkan: %d", got)
	}
	neg := manifest.FileMeta{Size: -1, Smallest: []byte("a"), Largest: []byte("z")}
	if got := estimateCompactionJobBytes([]manifest.FileMeta{neg}, 1024); got != math.MaxInt64 {
		t.Fatalf("Size negatif harus dianggap tak terhingga, dapat %d", got)
	}
	if got := compactionOutputMetaBytes([]byte("abc"), []byte("wxyz")); got > compactionOutputMetaReserve(4) {
		t.Fatalf("metadata aktual %d melampaui reserve %d", got, compactionOutputMetaReserve(4))
	}
}

func TestCompactionBudget_tinyL0PrefixMakesProgress(t *testing.T) {
	fs := vfs.NewMem()
	const batches = 8
	vs, model := buildFlushed(t, fs, batches, 0, func(i int) map[string][]byte {
		m := make(map[string][]byte, 8)
		for j := 0; j < 8; j++ {
			m[fmt.Sprintf("k%02d-%02d", i, j)] = bytes.Repeat([]byte{byte('a' + i)}, 32)
		}
		return m
	})
	defer func() { _ = vs.log.Close() }()

	const target = int64(4096)
	trigger := 4
	v := vs.Current()
	prefix2 := append([]manifest.FileMeta{}, v.Files[0][:2]...)
	budget := estimateCompactionJobBytes(prefix2, target)
	prefix3 := append([]manifest.FileMeta{}, v.Files[0][:3]...)
	if estimateCompactionJobBytes(prefix3, target) <= budget {
		t.Fatal("fixture harus memaksa prefix maksimal 2 file L0")
	}
	e := &Engine{fs: fs, vs: vs, opts: Options{InsecureNoEncryption: true, TargetFileSize: target, CompactionMemoryBytes: budget}}

	steps := 0
	for len(vs.Current().Files[0]) >= trigger {
		if steps > batches {
			t.Fatal("compaction tidak membuat progres")
		}
		job, err := pickCompactionBudgeted(vs.Current(), trigger, target, budget)
		if err != nil {
			t.Fatal(err)
		}
		if job == nil {
			t.Fatal("job harus terpilih saat L0 mencapai ambang")
		}
		if len(job.inputs) != 2 {
			t.Fatalf("job memilih %d input, mau prefix 2 file L0", len(job.inputs))
		}
		if est := estimateCompactionJobBytes(job.inputs, target); est > budget {
			t.Fatalf("job estimate %d melampaui budget %d", est, budget)
		}
		before := len(vs.Current().Files[0])
		if err := e.maybeCompact(); err != nil {
			t.Fatalf("maybeCompact langkah %d: %v", steps, err)
		}
		if after := len(vs.Current().Files[0]); after != before-2 {
			t.Fatalf("L0 %d -> %d, mau turun 2", before, after)
		}
		assertModel(t, fs, vs.Current(), model)
		steps++
	}
	if steps != 3 {
		t.Fatalf("langkah compaction=%d, mau 3", steps)
	}
	cur := vs.Current()
	if len(cur.Files[1]) == 0 {
		t.Fatal("tidak ada output compaction di L1")
	}
	if cur.Files[0][0].FileID != v.Files[0][6].FileID || cur.Files[0][1].FileID != v.Files[0][7].FileID {
		t.Fatal("file L0 terbaru harus tetap tersisa setelah partial compaction")
	}
	names, _ := fs.List("sst")
	total := 0
	for lvl := range cur.Files {
		total += len(cur.Files[lvl])
	}
	if len(names) != total {
		t.Fatalf("disk %d SST, versi merujuk %d", len(names), total)
	}
}

func TestCompactionBudget_L0OverlapSnapshotTombstoneAndShadowing(t *testing.T) {
	fs := vfs.NewMem()
	log, _, err := manifest.Open(fs, manifest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	vs := NewVersionSet(fs, log)
	model := map[string][]byte{}
	base := map[string][]byte{
		"a": []byte("l1"), "b": []byte("l1"), "c": []byte("l1"),
		"d": []byte("l1"), "e": []byte("l1"), "f": []byte("l1"),
		"g": []byte("l1"), "h": []byte("l1-old"), "x": []byte("l1-x"),
	}
	flushBudgetBatch(t, vs, 1, 1, base, FlushOptions{})
	applyBudgetModel(model, base)
	l0Batches := []map[string][]byte{
		{"a": []byte("l0-0"), "b": []byte("l0-0"), "c": []byte("l0-0"), "u0": []byte("0")},
		{"a": []byte("l0-1"), "b": []byte("l0-1"), "d": []byte("l0-1"), "u1": []byte("1")},
		{"a": []byte("l0-2"), "c": nil, "g": nil, "e": []byte("l0-2"), "u2": []byte("2")},
		{"a": []byte("l0-3"), "b": nil, "f": []byte("l0-3"), "u3": []byte("3")},
		{"a": []byte("l0-4"), "b": []byte("l0-4"), "c": []byte("l0-4"), "h": []byte("l0-new"), "u4": []byte("4")},
	}
	for i, kvs := range l0Batches {
		flushBudgetBatch(t, vs, uint64(i+2), 0, kvs, FlushOptions{})
		applyBudgetModel(model, kvs)
	}

	const target = int64(4096)
	cur := vs.Current()
	if len(cur.Files[0]) != 5 || len(cur.Files[1]) != 1 {
		t.Fatalf("fixture salah: L0=%d L1=%d", len(cur.Files[0]), len(cur.Files[1]))
	}
	prefix2 := append([]manifest.FileMeta{}, cur.Files[0][:2]...)
	prefix2 = append(prefix2, cur.Files[1]...)
	budget := estimateCompactionJobBytes(prefix2, target)
	prefix3 := append([]manifest.FileMeta{}, cur.Files[0][:3]...)
	prefix3 = append(prefix3, cur.Files[1]...)
	if estimateCompactionJobBytes(prefix3, target) <= budget {
		t.Fatal("fixture harus memaksa prefix maksimal 2 file L0 + L1 overlap")
	}
	e := &Engine{
		fs: fs, vs: vs, active: memtable.New(nil),
		opts: Options{InsecureNoEncryption: true, TargetFileSize: target, CompactionMemoryBytes: budget},
	}

	pinned := vs.Acquire()
	if err := e.maybeCompact(); err != nil {
		t.Fatal(err)
	}
	if len(vs.Current().Files[0]) != 5 {
		t.Fatal("snapshot aktif harus menunda compaction berbudget")
	}
	vs.Release(pinned)

	job, err := pickCompactionBudgeted(vs.Current(), 4, target, budget)
	if err != nil || job == nil {
		t.Fatalf("job budget tidak terpilih: job=%v err=%v", job, err)
	}
	if len(job.inputs) != 3 {
		t.Fatalf("input job=%d, mau 2 L0 + 1 L1", len(job.inputs))
	}
	if err := e.maybeCompact(); err != nil {
		t.Fatal(err)
	}
	cur = vs.Current()
	if len(cur.Files[0]) != 3 || len(cur.Files[1]) == 0 {
		t.Fatalf("setelah partial compaction: L0=%d L1=%d", len(cur.Files[0]), len(cur.Files[1]))
	}
	assertModel(t, fs, cur, model)
	for k, want := range model {
		got, found, err := e.Get([]byte(k))
		if err != nil || !found || string(got) != string(want) {
			t.Fatalf("Get(%q)=%q found=%v err=%v, mau %q", k, got, found, err, want)
		}
	}
	if _, found, err := e.Get([]byte("g")); err != nil || found {
		t.Fatalf("tombstone g harus menutup nilai lama: found=%v err=%v", found, err)
	}
}

func TestCompactionBudget_tombstoneBottomDroppedAndNonBottomKept(t *testing.T) {
	fs := vfs.NewMem()
	vs, _ := buildFlushed(t, fs, 1, 1, func(i int) map[string][]byte {
		return map[string][]byte{"a": []byte("lama")}
	})
	mt := memtable.New(nil)
	if err := mt.Add([]byte("a"), ^uint64(99), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := FlushSSTable(mt, vs, FlushOptions{}); err != nil {
		t.Fatal(err)
	}
	const target = int64(4096)
	v := vs.Current()
	// Non-bottom: tombstone harus dipertahankan di L1.
	nonBottom := append(append([]manifest.FileMeta{}, v.Files[0]...), v.Files[1]...)
	budget := estimateCompactionJobBytes(nonBottom, target)
	e := &Engine{fs: fs, vs: vs, opts: Options{InsecureNoEncryption: true, TargetFileSize: target, CompactionMemoryBytes: budget}}
	if err := e.runCompaction(&compactionJob{inputs: nonBottom, outLvl: 1}); err != nil {
		t.Fatal(err)
	}
	cur := vs.Current()
	if len(cur.Files[0]) != 0 || len(cur.Files[1]) == 0 {
		t.Fatalf("compaction non-bottom tidak sesuai: L0=%d L1=%d", len(cur.Files[0]), len(cur.Files[1]))
	}
	foundTomb := false
	for _, f := range cur.Files[1] {
		it, err := Merge(fs, &manifest.Version{Files: map[int][]manifest.FileMeta{0: {f}}}, nil, SnapAll, false)
		if err != nil {
			t.Fatal(err)
		}
		for it.First(); it.Valid(); it.Next() {
			if string(it.Key().User) == "a" && it.Key().Kind == 2 {
				foundTomb = true
			}
		}
		it.Close()
	}
	if !foundTomb {
		t.Fatal("tombstone non-bottom hilang")
	}
	assertModel(t, fs, cur, map[string][]byte{})

	// Bottom: tombstone dibuang dan nilai lama tidak tersisa.
	mt2 := memtable.New(nil)
	if err := mt2.Add([]byte("a"), ^uint64(100), nil); err != nil {
		t.Fatal(err)
	}
	meta2, err := FlushSSTable(mt2, vs, FlushOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cur = vs.Current()
	bottomInputs := []manifest.FileMeta{*meta2}
	for lvl := 1; lvl <= maxLevel; lvl++ {
		bottomInputs = append(bottomInputs, cur.Files[lvl]...)
	}
	budget = estimateCompactionJobBytes(bottomInputs, target)
	e.opts.CompactionMemoryBytes = budget
	if err := e.runCompaction(&compactionJob{inputs: bottomInputs, outLvl: maxLevel}); err != nil {
		t.Fatal(err)
	}
	cur = vs.Current()
	for lvl := range cur.Files {
		for _, f := range cur.Files[lvl] {
			it, err := Merge(fs, &manifest.Version{Files: map[int][]manifest.FileMeta{0: {f}}}, nil, SnapAll, false)
			if err != nil {
				t.Fatal(err)
			}
			for it.First(); it.Valid(); it.Next() {
				if string(it.Key().User) == "a" {
					t.Fatalf("tombstone/nilai %q bocor di level %d", "a", lvl)
				}
			}
			it.Close()
		}
	}
	assertModel(t, fs, cur, map[string][]byte{})
}

func TestCompactionBudget_oversizeDueJob_returnsIC6002WithoutMutation(t *testing.T) {
	fs := vfs.NewMem()
	vs, model := buildFlushed(t, fs, 4, 0, func(i int) map[string][]byte {
		return map[string][]byte{fmt.Sprintf("k%d", i): []byte("v")}
	})
	defer func() { _ = vs.log.Close() }()

	const target = int64(4096)
	v := vs.Current()
	want := estimateCompactionJobBytes(v.Files[0][:1], target)
	if want <= 1 {
		t.Fatalf("estimasi terlalu kecil: %d", want)
	}
	budget := want - 1
	e := &Engine{fs: fs, vs: vs, opts: Options{InsecureNoEncryption: true, TargetFileSize: target, CompactionMemoryBytes: budget}}
	for attempt := 0; attempt < 2; attempt++ {
		err := e.maybeCompact()
		if !errs.Is(err, "IC6002") {
			t.Fatalf("percobaan %d: error=%v, mau IC6002", attempt, err)
		}
		if !strings.Contains(err.Error(), fmt.Sprintf("butuh %d byte", want)) {
			t.Fatalf("detail error tidak memuat kebutuhan terukur: %v", err)
		}
		cur := vs.Current()
		if len(cur.Files[0]) != 4 || len(cur.Files[1]) != 0 {
			t.Fatalf("versi berubah walau oversize: L0=%d L1=%d", len(cur.Files[0]), len(cur.Files[1]))
		}
		names, _ := fs.List("sst")
		if len(names) != 4 {
			t.Fatalf("disk %d SST, mau 4 input saja", len(names))
		}
	}
	assertModel(t, fs, vs.Current(), model)
}

func TestCompactionBudget_leveled_choosesFittingAndRejectsAllOversize(t *testing.T) {
	const target = int64(4096)
	f1 := manifest.FileMeta{Level: 1, FileID: 1, Size: maxBytesLevel[1], Smallest: []byte("a"), Largest: []byte("a")}
	g1 := manifest.FileMeta{Level: 2, FileID: 2, Size: maxBytesLevel[1], Smallest: []byte("a"), Largest: []byte("a")}
	f2 := manifest.FileMeta{Level: 1, FileID: 3, Size: 1 << 10, Smallest: []byte("z"), Largest: []byte("z")}
	budget := estimateCompactionJobBytes([]manifest.FileMeta{f2}, target)
	if estimateCompactionJobBytes([]manifest.FileMeta{f1, g1}, target) <= budget {
		t.Fatal("fixture leveled harus membuat f1+g1 oversize")
	}

	v := &manifest.Version{Files: map[int][]manifest.FileMeta{1: {f1, f2}, 2: {g1}}}
	job, err := pickCompactionBudgeted(v, 4, target, budget)
	if err != nil {
		t.Fatal(err)
	}
	if job == nil || job.outLvl != 2 || len(job.inputs) != 1 || job.inputs[0].FileID != f2.FileID {
		t.Fatalf("selector harus melewati kandidat oversize dan memilih f2: %+v", job)
	}

	onlyOversize := &manifest.Version{Files: map[int][]manifest.FileMeta{1: {f1}, 2: {g1}}}
	job, err = pickCompactionBudgeted(onlyOversize, 4, target, budget)
	if job != nil || !errs.Is(err, "IC6002") {
		t.Fatalf("semua kandidat oversize harus error IC6002: job=%v err=%v", job, err)
	}
}

func TestCompactionBudget_runtimeOutputMeta_oversizeCleansOutputs(t *testing.T) {
	fs := vfs.NewMem()
	log, _, err := manifest.Open(fs, manifest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	vs := NewVersionSet(fs, log)
	model := map[string][]byte{}
	val := bytes.Repeat([]byte("x"), 4096)
	for i := 0; i < 2; i++ {
		kvs := map[string][]byte{}
		for j := 0; j < 24; j++ {
			kvs[fmt.Sprintf("k%02d-%02d", i, j)] = val
		}
		flushBudgetBatch(t, vs, uint64(i+1), 0, kvs, FlushOptions{Compression: sstable.CompressionZSTD})
		applyBudgetModel(model, kvs)
	}
	const target = int64(1024)
	job := pickCompaction(vs.Current(), 2, target)
	if job == nil {
		t.Fatal("job L0 tidak terpilih")
	}
	budget := estimateCompactionJobBytes(job.inputs, target)
	e := &Engine{fs: fs, vs: vs, opts: Options{InsecureNoEncryption: true, TargetFileSize: target, CompactionMemoryBytes: budget}}
	err = e.runCompaction(job)
	if !errs.Is(err, "IC6002") {
		t.Fatalf("output aktual melebihi estimate harus IC6002, dapat %v", err)
	}
	cur := vs.Current()
	if len(cur.Files[0]) != 2 || len(cur.Files[1]) != 0 {
		t.Fatalf("versi berubah saat output metadata oversize: L0=%d L1=%d", len(cur.Files[0]), len(cur.Files[1]))
	}
	names, _ := fs.List("sst")
	if len(names) != 2 {
		t.Fatalf("output parsial yatim: disk %d SST, mau 2 input", len(names))
	}
	assertModel(t, fs, cur, model)
}

func TestCompactionBudget_appendFailure_cleansOutputsAndReopenModel(t *testing.T) {
	fs := vfs.NewMem()
	vs, model := buildFlushed(t, fs, 5, 0, func(i int) map[string][]byte {
		return map[string][]byte{fmt.Sprintf("k%d", i): bytes.Repeat([]byte("v"), 128)}
	})
	const target = int64(4096)
	v := vs.Current()
	budget := estimateCompactionJobBytes(v.Files[0][:2], target)
	job, err := pickCompactionBudgeted(v, 4, target, budget)
	if err != nil || job == nil {
		t.Fatalf("job budget tidak terpilih: job=%v err=%v", job, err)
	}
	if err := vs.log.Close(); err != nil {
		t.Fatal(err)
	}
	e := &Engine{fs: fs, vs: vs, opts: Options{InsecureNoEncryption: true, TargetFileSize: target, CompactionMemoryBytes: budget}}
	if err := e.runCompaction(job); err == nil {
		t.Fatal("append manifest yang sudah ditutup harus gagal")
	}
	cur := vs.Current()
	if len(cur.Files[0]) != 5 || len(cur.Files[1]) != 0 {
		t.Fatalf("versi memori berubah saat append gagal: L0=%d L1=%d", len(cur.Files[0]), len(cur.Files[1]))
	}
	names, _ := fs.List("sst")
	if len(names) != 5 {
		t.Fatalf("disk %d SST, mau 5 input setelah output dibersihkan", len(names))
	}
	assertModel(t, fs, cur, model)

	log2, version, err := manifest.Open(fs, manifest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log2.Close() }()
	if len(version.Files[0]) != 5 || len(version.Files[1]) != 0 {
		t.Fatalf("reopen setelah append gagal melihat versi salah: L0=%d L1=%d", len(version.Files[0]), len(version.Files[1]))
	}
	assertModel(t, fs, version, model)
}

func TestCompactionBudget_outputSyncFailure_cleansOutputsAndReopenModel(t *testing.T) {
	base := vfs.NewMem()
	log, _, err := manifest.Open(base, manifest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	vs := NewVersionSet(base, log)
	model := map[string][]byte{}
	for i := 0; i < 2; i++ {
		kvs := map[string][]byte{}
		for j := 0; j < 100; j++ {
			kvs[fmt.Sprintf("k%02d-%02d", i, j)] = bytes.Repeat([]byte("x"), 512)
		}
		flushBudgetBatch(t, vs, uint64(i+1), 0, kvs, FlushOptions{})
		applyBudgetModel(model, kvs)
	}
	const target = int64(4096)
	job := pickCompaction(vs.Current(), 2, target)
	if job == nil {
		t.Fatal("job L0 tidak terpilih")
	}
	budget := estimateCompactionJobBytes(job.inputs, target)
	faulty := vfs.NewFaulty(base, vfs.Config{FsyncFail: 0.5}, &syncFaultRand{values: []float64{0.9, 0.1}})
	e := &Engine{fs: faulty, vs: vs, opts: Options{InsecureNoEncryption: true, TargetFileSize: target, CompactionMemoryBytes: budget}}
	err = e.runCompaction(job)
	if err == nil {
		t.Fatal("fsync output kedua harus gagal")
	}
	if errs.Is(err, "IC6002") {
		t.Fatalf("error harus berasal dari fsync output, bukan budget: %v", err)
	}
	cur := vs.Current()
	if len(cur.Files[0]) != 2 || len(cur.Files[1]) != 0 {
		t.Fatalf("versi berubah saat output sync gagal: L0=%d L1=%d", len(cur.Files[0]), len(cur.Files[1]))
	}
	names, _ := base.List("sst")
	if len(names) != 2 {
		t.Fatalf("output gagal meninggalkan yatim: disk %d SST, mau 2", len(names))
	}
	assertModel(t, base, cur, model)

	log2, version, err := manifest.Open(base, manifest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log2.Close() }()
	assertModel(t, base, version, model)
}

func TestCompactionBudget_manifestSyncAmbiguous_retainsOutputForReopen(t *testing.T) {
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
	model := map[string][]byte{}
	for i := 0; i < 5; i++ {
		kvs := map[string][]byte{fmt.Sprintf("k%d", i): []byte(fmt.Sprintf("v%d", i))}
		flushBudgetBatch(t, vs, uint64(i+1), 0, kvs, FlushOptions{})
		applyBudgetModel(model, kvs)
	}
	const target = int64(4096)
	budget := estimateCompactionJobBytes(vs.Current().Files[0][:2], target)
	e := &Engine{fs: fs, vs: vs, opts: Options{InsecureNoEncryption: true, TargetFileSize: target, CompactionMemoryBytes: budget}}
	job, err := pickCompactionBudgeted(vs.Current(), 4, target, budget)
	if err != nil || job == nil {
		t.Fatalf("job budget tidak terpilih: job=%v err=%v", job, err)
	}
	fs.arm()
	err = e.runCompaction(job)
	if !errors.Is(err, manifest.ErrAppendAmbiguous) {
		t.Fatalf("error append ambigu diharapkan, dapat %v", err)
	}
	if len(vs.Current().Files[0]) != 5 {
		t.Fatalf("versi memori berubah saat append ambigu: L0=%d", len(vs.Current().Files[0]))
	}

	log2, version, err := manifest.Open(base, manifest.Options{})
	if err != nil {
		t.Fatalf("reopen setelah manifest sync ambigu: %v", err)
	}
	defer func() { _ = log2.Close() }()
	if len(version.Files[0]) != 3 || len(version.Files[1]) == 0 {
		t.Fatalf("reopen harus melihat edit parsial yang mungkin durable: L0=%d L1=%d", len(version.Files[0]), len(version.Files[1]))
	}
	assertModel(t, base, version, model)
}

func TestCompactionBudget_pendingOutputProtectedFromObsoleteSweep(t *testing.T) {
	fs := vfs.NewMem()
	log, _, err := manifest.Open(fs, manifest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	vs := NewVersionSet(fs, log)
	id := vs.ReserveFileID()
	name := sstName(id)
	f, err := fs.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("in-flight"), 0); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if err := vs.CleanObsolete(); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Stat(name); err != nil {
		t.Fatalf("sweep menghapus output in-flight: %v", err)
	}
	vs.UnreserveFileID(id)
	if err := vs.CleanObsolete(); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Stat(name); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("sweep harus menghapus output yang sudah dilepas: %v", err)
	}
}

func TestCompactionBudget_engineTinyBudgetReopenModel(t *testing.T) {
	fs := vfs.NewMem()
	e, err := Open(fs, Options{InsecureNoEncryption: true,
		MemTableSize: 128, L0Trigger: 2, TargetFileSize: 1024,
		CompactionMemoryBytes: 256 << 10, SyncAlways: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	model := map[string]string{}
	for i := 0; i < 150; i++ {
		k := fmt.Sprintf("k%02d", i%17)
		v := []byte(fmt.Sprintf("v%d", i))
		var op wal.Op
		if i%23 == 0 {
			op = wal.OpDelete(1, []byte(k))
			delete(model, k)
		} else {
			op = wal.OpPut(1, []byte(k), v)
			model[k] = string(v)
		}
		if err := e.Commit(&wal.Batch{Ops: []wal.Op{op}}); err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(fs, Options{InsecureNoEncryption: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	for k, want := range model {
		got, found, err := reopened.Get([]byte(k))
		if err != nil || !found || string(got) != want {
			t.Fatalf("Get(%q)=%q found=%v err=%v, mau %q", k, got, found, err, want)
		}
	}
	cur := reopened.vs.Current()
	total := 0
	for lvl := range cur.Files {
		total += len(cur.Files[lvl])
	}
	if total == 0 || len(cur.Files[1])+len(cur.Files[2])+len(cur.Files[3]) == 0 {
		t.Fatalf("compaction tidak menghasilkan file level bawah: %+v", cur.Files)
	}
	names, _ := fs.List("sst")
	if len(names) != total {
		t.Fatalf("disk %d SST, versi merujuk %d", len(names), total)
	}
}

func TestCompactionBudget_engineOversizeRejectsWritesUntilReopen(t *testing.T) {
	fs := vfs.NewMem()
	e, err := Open(fs, Options{InsecureNoEncryption: true,
		MemTableSize: 1, L0Trigger: 2, SyncAlways: true,
		CompactionMemoryBytes: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	put := func(key string) error {
		return e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte(key), []byte("v"))}})
	}
	if err := put("k1"); err != nil {
		t.Fatalf("commit pertama: %v", err)
	}
	if err := put("k2"); !errs.Is(err, "IC6002") {
		t.Fatalf("compaction oversize harus IC6002, dapat %v", err)
	}
	if err := put("k3"); !errs.Is(err, "IC6002") {
		t.Fatalf("commit lanjutan harus ditolak IC6002, dapat %v", err)
	}
	if _, found, err := e.Get([]byte("k3")); err != nil || found {
		t.Fatalf("commit yang ditolak tidak boleh terlihat: found=%v err=%v", found, err)
	}
	if err := e.Close(); !errs.Is(err, "IC6002") {
		t.Fatalf("Close harus melaporkan IC6002 yang tertunda, dapat %v", err)
	}

	reopened, err := Open(fs, Options{InsecureNoEncryption: true,
		MemTableSize: 1, L0Trigger: 2, CompactionMemoryBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	for _, k := range []string{"k1", "k2"} {
		got, found, err := reopened.Get([]byte(k))
		if err != nil || !found || string(got) != "v" {
			t.Fatalf("Get(%q)=%q found=%v err=%v", k, got, found, err)
		}
	}
	if _, found, err := reopened.Get([]byte("k3")); err != nil || found {
		t.Fatalf("k3 tidak boleh pulih: found=%v err=%v", found, err)
	}
	if err := reopened.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte("k4"), []byte("v"))}}); err != nil {
		t.Fatalf("commit setelah reopen dengan budget cukup: %v", err)
	}
	if len(reopened.vs.Current().Files[1]) == 0 {
		t.Fatal("compaction tidak berjalan setelah reopen dengan budget cukup")
	}
}

type gateSSTOpenFS struct {
	vfs.FS
	mu      sync.Mutex
	armed   bool
	blocked bool
	entered chan struct{}
	release chan struct{}
}

func (fs *gateSSTOpenFS) Open(name string) (vfs.File, error) {
	if len(name) >= 4 && name[:4] == "sst/" {
		fs.mu.Lock()
		block := fs.armed && !fs.blocked
		if block {
			fs.blocked = true
			close(fs.entered)
		}
		fs.mu.Unlock()
		if block {
			<-fs.release
		}
	}
	return fs.FS.Open(name)
}

func TestCompactionBudget_getPinsVersionAgainstCompactionCleanup(t *testing.T) {
	base := vfs.NewMem()
	vs, model := buildFlushed(t, base, 4, 0, func(i int) map[string][]byte {
		return map[string][]byte{fmt.Sprintf("k%d", i): []byte(fmt.Sprintf("v%d", i))}
	})
	defer func() { _ = vs.log.Close() }()
	fs := &gateSSTOpenFS{FS: base, entered: make(chan struct{}), release: make(chan struct{})}
	fs.armed = true
	e := &Engine{fs: fs, vs: vs, active: memtable.New(nil), opts: Options{InsecureNoEncryption: true, TargetFileSize: 4096}}
	type getResult struct {
		val   []byte
		found bool
		err   error
	}
	done := make(chan getResult, 1)
	go func() {
		val, found, err := e.Get([]byte("k3"))
		done <- getResult{val, found, err}
	}()
	<-fs.entered
	if err := e.maybeCompact(); err != nil {
		t.Fatal(err)
	}
	if len(vs.Current().Files[0]) != 4 {
		t.Fatal("Get yang meminjam versi harus menunda compaction pembersih file")
	}
	close(fs.release)
	res := <-done
	if res.err != nil || !res.found || string(res.val) != "v3" {
		t.Fatalf("Get=%q found=%v err=%v, mau v3", res.val, res.found, res.err)
	}
	if err := e.maybeCompact(); err != nil {
		t.Fatal(err)
	}
	if len(vs.Current().Files[0]) != 0 {
		t.Fatalf("compaction tidak jalan setelah Get selesai: L0=%d", len(vs.Current().Files[0]))
	}
	assertModel(t, base, vs.Current(), model)
}

func TestCompactionBudget_concurrentCommitsSnapshotsAndReads(t *testing.T) {
	fs := vfs.NewMem()
	e, err := Open(fs, Options{InsecureNoEncryption: true,
		MemTableSize: 96, L0Trigger: 2, TargetFileSize: 1024,
		CompactionMemoryBytes: 256 << 10, SyncAlways: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 3; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				k := fmt.Sprintf("g%d-k%d", g, i%4)
				if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte(k), []byte(k))}}); err != nil {
					errCh <- err
					return
				}
				if _, _, err := e.Get([]byte(k)); err != nil {
					errCh <- err
					return
				}
				s, err := e.Snapshot()
				if err != nil {
					errCh <- err
					return
				}
				it, err := s.NewIterator(nil, nil)
				if err != nil {
					s.Release()
					errCh <- err
					return
				}
				it.First()
				it.Close()
				s.Release()
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
}
