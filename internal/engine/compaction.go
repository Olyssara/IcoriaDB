package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/Olyssara/IcoriaDB/internal/blob"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/sstable"
)

// Batas leveled default (konfigurasi menyusul bersama auto-tuning).
const (
	defaultL0Trigger      = 4
	defaultTargetFileSize = 2 << 20 // 2 MB per file output compaction
	// maxLevel level terbawah (tombstone boleh dibuang di sini).
	maxLevel = 3
	// NumLevels jumlah level SST yang dapat dikonfigurasi.
	NumLevels = maxLevel + 1
)

// maxBytesLevel anggaran ukuran level n (indeks 1..maxLevel-1).
var maxBytesLevel = [...]int64{0, 10 << 20, 100 << 20, 1 << 30}

// Konstanta akuntansi anggaran memori kerja compaction. Nilai ini adalah
// estimasi konservatif byte logis yang dikelola engine per job (bukan RSS
// proses): overhead reader/cursor per input, cadangan buffer builder/filter/
// kompresi/manifest, serta metadata output dan edit manifest. Ukuran file
// input dipakai sebagai batas atas kasar buffer blok/filter/index yang dapat
// dimuat reader; overhead allocator/GC tidak diklaim sebagai batas keras RSS.
const (
	compactionSourceOverheadBytes = 4 << 10
	compactionBuilderReserveBytes = 32 << 10
	compactionManifestBaseBytes   = 2 << 10
	compactionOutputMetaBaseBytes = 512
)

func addBytesSat(a, b int64) int64 {
	if a < 0 || b < 0 || b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}

func mulBytesSat(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

func compactionInputBytes(f manifest.FileMeta) int64 {
	if f.Size < 0 {
		return math.MaxInt64
	}
	return addBytesSat(f.Size, compactionSourceOverheadBytes)
}

func compactionOutputMetaBytesForLen(smallestLen, largestLen int) int64 {
	// FileMeta + slice backing + overhead edit manifest per output.
	keys := addBytesSat(int64(smallestLen), int64(largestLen))
	return addBytesSat(compactionOutputMetaBaseBytes, mulBytesSat(2, addBytesSat(keys, 32)))
}

func compactionOutputMetaBytes(smallest, largest []byte) int64 {
	return compactionOutputMetaBytesForLen(len(smallest), len(largest))
}

func compactionOutputMetaReserve(maxKey int) int64 {
	// Batas atas compactionOutputMetaBytes untuk key output yang tidak
	// melebihi key terbesar input (output hanya memuat key dari input).
	return compactionOutputMetaBytesForLen(maxKey, maxKey)
}

func maxMetaKeyLen(inputs []manifest.FileMeta) int {
	maxLen := 0
	for _, f := range inputs {
		if len(f.Smallest) > maxLen {
			maxLen = len(f.Smallest)
		}
		if len(f.Largest) > maxLen {
			maxLen = len(f.Largest)
		}
	}
	return maxLen
}

// estimateCompactionJobBytes menghitung anggaran logis deterministik untuk
// satu job. Dipakai selector dan dijaga ulang saat eksekusi; angka ini
// sengaja tidak mengklaim batas RSS/overhead allocator Go.
func estimateCompactionJobBytes(inputs []manifest.FileMeta, targetSize int64) int64 {
	if targetSize <= 0 {
		targetSize = defaultTargetFileSize
	}
	total := addBytesSat(compactionBuilderReserveBytes, compactionManifestBaseBytes)
	var inputTotal int64
	for _, f := range inputs {
		ib := compactionInputBytes(f)
		total = addBytesSat(total, ib)
		inputTotal = addBytesSat(inputTotal, ib)
	}
	// Jumlah output dibatasi target size relatif terhadap byte input;
	// eksekusi tetap memeriksa metadata output aktual sebelum append.
	outputs := addBytesSat(inputTotal/targetSize, 2)
	metaReserve := compactionOutputMetaReserve(maxMetaKeyLen(inputs))
	total = addBytesSat(total, mulBytesSat(outputs, metaReserve))
	return total
}

func compactionBudgetError(want, budget int64) error {
	return errs.New("IC6002", fmt.Sprintf("anggaran memori compaction terlampaui: butuh %d byte > batas %d byte", want, budget), nil)
}

// pickCompactionBudgeted memilih job yang estimasi kerjanya masuk anggaran.
// Bila pekerjaan compaction sedang jatuh tempo tetapi tidak ada job yang
// muat (mis. satu file input sendiri melebihi anggaran), hasilnya error
// eksplisit IC6002 — bukan stall diam-diam.
func pickCompactionBudgeted(v *manifest.Version, l0Trigger int, targetSize, budget int64) (*compactionJob, error) {
	if budget <= 0 {
		return pickCompaction(v, l0Trigger, targetSize), nil
	}
	if len(v.Files[0]) >= l0Trigger && len(v.Files[0]) > 0 {
		// L0 diurutkan dari tertua ke terbaru. Hanya prefix tertua yang aman
		// dipindahkan ke L1: file L0 yang tersisa selalu lebih baru sehingga
		// tetap menutupi output L1 pada jalur baca dan iterasi.
		var best *compactionJob
		var firstWant int64
		for k := 1; k <= len(v.Files[0]); k++ {
			prefix := v.Files[0][:k]
			lo, hi := prefix[0].Smallest, prefix[0].Largest
			for i := 1; i < len(prefix); i++ {
				if bytes.Compare(prefix[i].Smallest, lo) < 0 {
					lo = prefix[i].Smallest
				}
				if bytes.Compare(prefix[i].Largest, hi) > 0 {
					hi = prefix[i].Largest
				}
			}
			inputs := append([]manifest.FileMeta{}, prefix...)
			for _, f := range v.Files[1] {
				if overlaps(f, lo, hi) {
					inputs = append(inputs, f)
				}
			}
			est := estimateCompactionJobBytes(inputs, targetSize)
			if firstWant == 0 {
				firstWant = est
			}
			// Prefix lebih panjang hanya menambah input/rentang overlap dan
			// metadata, sehingga estimasi monoton naik; break aman.
			if est > budget {
				break
			}
			best = &compactionJob{inputs: inputs, outLvl: 1, largest: hi}
		}
		if best != nil {
			return best, nil
		}
		return nil, compactionBudgetError(firstWant, budget)
	}
	for lvl := 1; lvl < maxLevel; lvl++ {
		files := v.Files[lvl]
		if len(files) == 0 {
			continue
		}
		var total int64
		for i := range files {
			total = addBytesSat(total, files[i].Size)
		}
		if total < maxBytesLevel[lvl] {
			continue
		}
		ptr := v.CompactPointers[lvl]
		start := 0
		for i := range files {
			if bytes.Compare(files[i].Smallest, ptr) > 0 {
				start = i
				break
			}
		}
		var firstWant int64
		for off := 0; off < len(files); off++ {
			f := files[(start+off)%len(files)]
			inputs := []manifest.FileMeta{f}
			for _, g := range v.Files[lvl+1] {
				if overlaps(g, f.Smallest, f.Largest) {
					inputs = append(inputs, g)
				}
			}
			est := estimateCompactionJobBytes(inputs, targetSize)
			if firstWant == 0 || est < firstWant {
				firstWant = est
			}
			if est <= budget {
				return &compactionJob{inputs: inputs, outLvl: lvl + 1, largest: f.Largest}, nil
			}
		}
		return nil, compactionBudgetError(firstWant, budget)
	}
	return nil, nil
}

// compactionJob satu unit kerja compaction: sekumpulan file input yang
// diganti file output di outLevel dalam satu edit manifest atomik.
type compactionJob struct {
	inputs  []manifest.FileMeta
	outLvl  int
	largest []byte // ujung rentang input level utama (compact pointer)
	inPlace bool   // GC blob: ganti file pada level yang sama tanpa compact pointer
}

// overlaps rentang [lo, hi] user key menyentuh rentang file.
func overlaps(f manifest.FileMeta, lo, hi []byte) bool {
	return bytes.Compare(f.Smallest, hi) <= 0 && bytes.Compare(f.Largest, lo) >= 0
}

// pickCompaction memilih satu unit kerja dari versi: L0 tiered bila
// jumlah file L0 mencapai ambang (semua L0 + rentang L1 yang tumpang
// tindih), lalu leveled berdasar skor ukuran dengan round-robin compact
// pointer (LevelDB-style). nil = tidak ada pekerjaan.
func pickCompaction(v *manifest.Version, l0Trigger int, targetSize int64) *compactionJob {
	if len(v.Files[0]) >= l0Trigger && len(v.Files[0]) > 0 {
		lo, hi := v.Files[0][0].Smallest, v.Files[0][0].Largest
		for i := 1; i < len(v.Files[0]); i++ {
			if bytes.Compare(v.Files[0][i].Smallest, lo) < 0 {
				lo = v.Files[0][i].Smallest
			}
			if bytes.Compare(v.Files[0][i].Largest, hi) > 0 {
				hi = v.Files[0][i].Largest
			}
		}
		inputs := append([]manifest.FileMeta{}, v.Files[0]...)
		for _, f := range v.Files[1] {
			if overlaps(f, lo, hi) {
				inputs = append(inputs, f)
			}
		}
		return &compactionJob{inputs: inputs, outLvl: 1, largest: hi}
	}
	for lvl := 1; lvl < maxLevel; lvl++ {
		files := v.Files[lvl]
		if len(files) == 0 {
			continue
		}
		var total int64
		for i := range files {
			total += files[i].Size
		}
		if total < maxBytesLevel[lvl] {
			continue
		}
		// round-robin: file pertama dengan smallest > pointer; bila
		// habis, kembali ke awal
		ptr := v.CompactPointers[lvl]
		idx := 0
		for i := range files {
			if bytes.Compare(files[i].Smallest, ptr) > 0 {
				idx = i
				break
			}
		}
		f := files[idx]
		inputs := []manifest.FileMeta{f}
		for _, g := range v.Files[lvl+1] {
			if overlaps(g, f.Smallest, f.Largest) {
				inputs = append(inputs, g)
			}
		}
		return &compactionJob{inputs: inputs, outLvl: lvl + 1, largest: f.Largest}
	}
	return nil
}

// maybeCompact menjalankan satu unit compaction bila ada pekerjaan.
// Snapshot aktif tidak menundanya: versi yang dipin menahan file input,
// dan snapshot baru selalu memakai seq terbaru, jadi output cukup memuat
// versi terbaru per kunci (ADR-0049). Dipanggil dari jalur commit setelah
// flush —
// ponytail: sinkron, satu job per panggilan; pekerja latar + antrean
// menyusul bersama backpressure Fase 2.
func (e *Engine) maybeCompact() error {
	if e.compactWorker != nil {
		return e.maybeCompactBackground()
	}
	job, err := pickCompactionBudgeted(e.vs.Current(), e.l0Trigger(), e.opts.TargetFileSize, e.opts.CompactionMemoryBytes)
	if err != nil {
		return err
	}
	if job != nil {
		return e.runCompaction(job)
	}
	_, err = e.gcOneBlob()
	return err
}

// maybeCompactBackground menjadwalkan satu job ke worker compaction tanpa
// menahan Engine.mu selama I/O. Hasil/error diambil lewat
// pollCompactionLocked pada Commit/Stats/Close berikutnya.
func (e *Engine) maybeCompactBackground() error {
	if err := e.pollCompactionLocked(); err != nil {
		return err
	}
	if e.compactWorker.isRunning() || e.compactWorker.pending() {
		return nil
	}
	job, err := pickCompactionBudgeted(e.vs.Current(), e.l0Trigger(), e.opts.TargetFileSize, e.opts.CompactionMemoryBytes)
	if err != nil {
		return err
	}
	if job == nil {
		return nil
	}
	return e.compactWorker.start(func() error {
		return e.runCompaction(job)
	})
}

// pollCompactionLocked mengambil hasil worker compaction yang sudah selesai.
// Harus memegang Engine.mu; worker tidak pernah mengambil Engine.mu.
func (e *Engine) pollCompactionLocked() error {
	if e.compactWorker == nil || e.compactErr != nil {
		return e.compactErr
	}
	done, err := e.compactWorker.takeResult()
	if !done {
		return nil
	}
	if err != nil {
		e.compactErr = err
		return err
	}
	e.compactionJobs++
	return nil
}

func (e *Engine) l0Trigger() int {
	if e.opts.L0Trigger > 0 {
		return e.opts.L0Trigger
	}
	return defaultL0Trigger
}

func (e *Engine) targetSize() int64 {
	if e.opts.TargetFileSize > 0 {
		return e.opts.TargetFileSize
	}
	return defaultTargetFileSize
}

// runCompaction mengeksekusi job: gabungkan input (versi terbaru per
// kunci menang), tulis output terbagi per target size, lalu satu edit
// manifest atomik (hapus input + pasang output + compact pointer).
// Tombstone dibuang hanya bila output di level terbawah.
//
// Bila value separation aktif, nilai besar pada output ditulis ulang ke
// file blob baru (satu file blob per SST output) dan blob lama yang
// dirujuk input dihapus dari manifest dalam edit yang sama.
func (e *Engine) runCompaction(job *compactionJob) error {
	budget := e.opts.CompactionMemoryBytes
	var used int64
	if budget > 0 {
		target := e.targetSize()
		if est := estimateCompactionJobBytes(job.inputs, target); est > budget {
			return compactionBudgetError(est, budget)
		}
		used = int64(compactionBuilderReserveBytes + compactionManifestBaseBytes)
		for _, f := range job.inputs {
			used = addBytesSat(used, compactionInputBytes(f))
		}
		if used > budget {
			return compactionBudgetError(used, budget)
		}
	}
	version := e.vs.Current()
	oldBlobs := map[uint64]struct{}{}
	var observeErr error
	srcs := make([]mergeSource, 0, len(job.inputs))
	for _, f := range job.inputs {
		s, err := openSSTSource(e.fs, f, e.opts.Keyring, e.blockCache)
		if err != nil {
			for _, x := range srcs {
				x.Close()
			}
			return errs.Wrap(err, "IC1001", "buka sst input compaction")
		}
		obs := &observedSource{mergeSource: s, onEntry: func(ik InternalKey, val []byte) {
			if ik.Kind != sstable.KindBlobPtr {
				return
			}
			p, derr := blob.DecodePtr(val)
			if derr != nil {
				if observeErr == nil {
					observeErr = derr
				}
				return
			}
			oldBlobs[p.FileID] = struct{}{}
		}}
		srcs = append(srcs, obs)
	}
	resolver := newBlobResolver(e.fs, version.Blobs, e.opts.Keyring)
	it, err := mergeFromSourcesWithBlobs(srcs, SnapAll, job.outLvl >= maxLevel, resolver)
	if err != nil {
		return err
	}
	defer it.Close()

	var metas []manifest.FileMeta
	var blobMetas []manifest.BlobMeta
	var b *sstable.Builder
	var meta *manifest.FileMeta
	var sink *blobSink
	var sinks []*blobSink
	var written int64
	// Semua output yang sempat dipesan dilindungi sweep obsolete sampai
	// edit manifest terpasang atau output dibersihkan.
	var reserved []uint64
	reserveID := func() uint64 {
		id := e.vs.ReserveFileID()
		reserved = append(reserved, id)
		return id
	}
	keepOutputs := false
	// Output yang sudah dibuat atau sedang dibangun harus hilang bila job
	// gagal non-ambigu sebelum edit manifest terpasang. Abort builder aktif
	// menutup file + menghapusnya; output yang sudah selesai dihapus
	// eksplisit agar kegagalan finish/Add/iterator tidak meninggalkan yatim.
	defer func() {
		if keepOutputs {
			return
		}
		if b != nil && meta != nil {
			b.Abort(e.fs, sstName(meta.FileID))
		}
		if sink != nil {
			sink.Abort()
		}
		for i := range metas {
			_ = e.fs.Remove(sstName(metas[i].FileID))
		}
		for _, s := range sinks {
			s.Abort()
		}
		for _, rid := range reserved {
			e.vs.UnreserveFileID(rid)
		}
	}()
	id := reserveID()
	startOutput := func(firstKey []byte) error {
		name := sstName(id)
		var err error
		b, err = sstable.OpenBuilder(e.fs, name, sstable.Options{
			BlockSize:   4096,
			FileID:      id,
			DBUUID:      e.opts.DBUUID,
			BitsPerKey:  e.opts.BitsPerKey,
			Compression: e.opts.CompressionByLevel[job.outLvl],
			Keyring:     e.opts.Keyring,
			Rnd:         e.opts.Rnd,
		})
		if err != nil {
			return err
		}
		meta = &manifest.FileMeta{
			Level:    job.outLvl,
			FileID:   id,
			Smallest: append([]byte(nil), firstKey...),
		}
		sink = newBlobSink(e.fs, e.vs, blob.Options{
			DBUUID:  e.opts.DBUUID,
			Keyring: e.opts.Keyring,
			Rnd:     e.opts.Rnd,
		})
		id = reserveID()
		return nil
	}
	finish := func() error {
		if b == nil {
			return nil
		}
		size, err := b.Finish()
		if err != nil {
			return err
		}
		meta.Size = int64(size)
		meta.Level = job.outLvl
		meta.SHA384, err = hashFile(e.fs, sstName(meta.FileID))
		if err != nil {
			return err
		}
		blobMeta, blobUsed, err := sink.Finish()
		if err != nil {
			return err
		}
		if blobUsed {
			blobMetas = append(blobMetas, blobMeta)
		}
		if budget > 0 {
			cost := compactionOutputMetaBytes(meta.Smallest, meta.Largest)
			if addBytesSat(used, cost) > budget {
				return compactionBudgetError(addBytesSat(used, cost), budget)
			}
			used = addBytesSat(used, cost)
		}
		metas = append(metas, *meta)
		sinks = append(sinks, sink)
		b, meta, sink, written = nil, nil, nil, 0
		return nil
	}

	for it.First(); it.Valid(); it.Next() {
		ik := it.Key()
		if b != nil && written >= e.targetSize() {
			if err := finish(); err != nil {
				return err
			}
		}
		if b == nil {
			if err := startOutput(ik.User); err != nil {
				return err
			}
		}
		key := append(append([]byte(nil), ik.User...), 0, 0, 0, 0, 0, 0, 0, 0, 0)
		binary.BigEndian.PutUint64(key[len(key)-9:len(key)-1], ik.Trailer)
		var kind byte
		val := it.Value()
		if ik.Kind == sstable.KindTombstone || val == nil {
			kind = sstable.KindTombstone
			val = nil
		} else if e.opts.BlobThresholdBytes > 0 && len(val) >= e.opts.BlobThresholdBytes {
			ptr, err := sink.Append(ik.User, val, true)
			if err != nil {
				return err
			}
			kind = sstable.KindBlobPtr
			val = ptr
		} else {
			kind = sstable.KindValue
		}
		key[len(key)-1] = kind
		if err := b.Add(key, val); err != nil {
			return err
		}
		written += int64(len(key) + len(val))
		ts := ^ik.Trailer
		if meta.MinTS == 0 || ts < meta.MinTS {
			meta.MinTS = ts
		}
		if ts > meta.MaxTS {
			meta.MaxTS = ts
		}
		meta.Largest = append(meta.Largest[:0], ik.User...)
	}
	if err := it.Err(); err != nil {
		return err
	}
	if observeErr != nil {
		return observeErr
	}
	if err := finish(); err != nil {
		return err
	}

	if !e.compactionInputsActive(job) {
		// Job sudah digantikan versi lebih baru (mis. compaction lain);
		// output belum dirujuk manifest sehingga defer akan membersihkannya.
		return nil
	}
	edit := &manifest.Edit{NextFileNum: e.vs.LastFileNum() + 1}
	for _, f := range job.inputs {
		edit.DeletedFiles = append(edit.DeletedFiles, manifest.FileMeta{Level: f.Level, FileID: f.FileID})
	}
	edit.NewFiles = metas
	edit.NewBlobs = blobMetas
	if len(oldBlobs) > 0 {
		ids := make([]uint64, 0, len(oldBlobs))
		for id := range oldBlobs {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		edit.DeletedBlobs = ids
	}
	if job.largest != nil && !job.inPlace {
		edit.CompactPtrs = []manifest.CompactPointer{{Level: job.outLvl - 1, Key: append([]byte(nil), job.largest...)}}
	}
	if err := e.vs.Append(edit); err != nil {
		// Edit gagal = versi lama tetap current. Bila kegagalan ambigu
		// (fsync/rotasi manifest setelah record ditulis), output wajib
		// dipertahankan karena reopen bisa saja memuat edit yang
		// merujuknya; bila tidak, sweep saat Open yang membersihkannya.
		if errors.Is(err, manifest.ErrAppendAmbiguous) {
			keepOutputs = true
		}
		return err
	}
	// Edit sudah durable: output kini dirujuk versi dan tidak boleh dihapus
	// meskipun pembersihan file obsolet berikutnya gagal.
	keepOutputs = true
	for _, rid := range reserved {
		e.vs.UnreserveFileID(rid)
	}
	for _, s := range sinks {
		s.Commit()
	}
	// Input yang masih dirujuk versi terpin bertahan sampai Release terakhir.
	return e.vs.CleanObsolete()
}

// compactionInputsActive memastikan seluruh file input masih dirujuk versi
// current sebelum edit pemasangan output ditulis.
func (e *Engine) compactionInputsActive(job *compactionJob) bool {
	cur := e.vs.Current()
	for _, in := range job.inputs {
		found := false
		for _, f := range cur.Files[in.Level] {
			if f.FileID == in.FileID {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
