package engine

import (
	"bytes"
	"encoding/binary"
	"errors"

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

// compactionJob satu unit kerja compaction: sekumpulan file input yang
// diganti file output di outLevel dalam satu edit manifest atomik.
type compactionJob struct {
	inputs  []manifest.FileMeta
	outLvl  int
	largest []byte // ujung rentang input level utama (compact pointer)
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

// maybeCompact menjalankan satu unit compaction bila ada pekerjaan dan
// tidak ada snapshot yang meminjam versi (versi lama mungkin membutuhkan
// entri yang akan dibuang). Dipanggil dari jalur commit setelah flush —
// ponytail: sinkron, satu job per panggilan; pekerja latar + antrean
// menyusul bersama backpressure Fase 2.
func (e *Engine) maybeCompact() error {
	if e.vs.HasReaders() {
		return nil
	}
	job := pickCompaction(e.vs.Current(), e.l0Trigger(), e.opts.TargetFileSize)
	if job == nil {
		return nil
	}
	return e.runCompaction(job)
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
func (e *Engine) runCompaction(job *compactionJob) error {
	srcs := make([]mergeSource, 0, len(job.inputs))
	for _, f := range job.inputs {
		s, err := openSSTSource(e.fs, f, e.opts.Keyring, e.blockCache)
		if err != nil {
			for _, x := range srcs {
				x.Close()
			}
			return errs.Wrap(err, "IC1001", "buka sst input compaction")
		}
		srcs = append(srcs, s)
	}
	it, err := mergeFromSources(srcs, SnapAll, job.outLvl >= maxLevel)
	if err != nil {
		return err
	}
	defer it.Close()

	var metas []manifest.FileMeta
	var b *sstable.Builder
	var meta *manifest.FileMeta
	var written int64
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
		for i := range metas {
			_ = e.fs.Remove(sstName(metas[i].FileID))
		}
	}()
	id := e.vs.NextFileID()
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
		metas = append(metas, *meta)
		b, meta, written = nil, nil, 0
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
			name := sstName(id)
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
				Smallest: append([]byte(nil), ik.User...),
			}
			id = e.vs.NextFileID()
		}
		key := append(append([]byte(nil), ik.User...), 0, 0, 0, 0, 0, 0, 0, 0, 0)
		binary.BigEndian.PutUint64(key[len(key)-9:len(key)-1], ik.Trailer)
		key[len(key)-1] = ik.Kind
		val := it.Value()
		if ik.Kind == 2 {
			val = nil
		}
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
	if err := finish(); err != nil {
		return err
	}

	edit := &manifest.Edit{NextFileNum: e.vs.LastFileNum() + 1}
	for _, f := range job.inputs {
		edit.DeletedFiles = append(edit.DeletedFiles, manifest.FileMeta{Level: f.Level, FileID: f.FileID})
	}
	edit.NewFiles = metas
	if job.largest != nil {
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
	// tanpa snapshot hidup → input sudah tidak dirujuk siapa pun
	return e.vs.CleanObsolete()
}
