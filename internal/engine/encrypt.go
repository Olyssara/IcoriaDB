package engine

import (
	"errors"
	"sort"
	"strings"

	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// EncryptAtRest memigrasikan database plaintext lama ke format terenkripsi:
// manifest sudah dirotasi terenkripsi saat Open (AllowPlaintextMigration),
// memtable aktif di-flush, seluruh SST/blob ditulis ulang lewat compaction
// dengan Keyring, lalu segmen WAL lama dihapus setelah manifest mencakup
// seq-nya. Aman dijalankan berulang (idempoten).
//
// Prasyarat: engine dibuka dengan Keyring != nil dan
// AllowPlaintextMigration true, tanpa snapshot aktif.
func (e *Engine) EncryptAtRest() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errs.New("IC4002", "engine sudah ditutup", nil)
	}
	if e.opts.Keyring == nil {
		return errs.New("IC7002", "migrasi enkripsi memerlukan keyring", nil)
	}
	if !e.opts.AllowPlaintextMigration {
		return errs.New("IC2004", "migrasi enkripsi memerlukan AllowPlaintextMigration", nil)
	}
	if e.compactWorker != nil {
		return errs.New("IC2004", "migrasi enkripsi tidak mendukung BackgroundCompaction", nil)
	}
	// Tuang memtable aktif (termasuk replay WAL plaintext) ke SST terenkripsi.
	if err := e.rotateAndFlush(); err != nil {
		return err
	}
	if e.vs.HasReaders() {
		return errs.New("IC2004", "migrasi enkripsi memerlukan tanpa snapshot aktif", nil)
	}

	// Tulis ulang setiap SST: pindahkan berjenjang sampai level terdalam.
	for lvl := 0; lvl < maxLevel; lvl++ {
		for {
			v := e.vs.Current()
			files := v.Files[lvl]
			if len(files) == 0 {
				break
			}
			var job *compactionJob
			if lvl == 0 {
				lo, hi := files[0].Smallest, files[0].Largest
				for i := 1; i < len(files); i++ {
					if string(files[i].Smallest) < string(lo) {
						lo = files[i].Smallest
					}
					if string(files[i].Largest) > string(hi) {
						hi = files[i].Largest
					}
				}
				inputs := append([]manifest.FileMeta{}, files...)
				for _, g := range v.Files[1] {
					if overlaps(g, lo, hi) {
						inputs = append(inputs, g)
					}
				}
				job = &compactionJob{inputs: inputs, outLvl: 1, largest: append([]byte(nil), hi...)}
			} else {
				f := files[0]
				inputs := []manifest.FileMeta{f}
				for _, g := range v.Files[lvl+1] {
					if overlaps(g, f.Smallest, f.Largest) {
						inputs = append(inputs, g)
					}
				}
				job = &compactionJob{
					inputs:  inputs,
					outLvl:  lvl + 1,
					largest: append([]byte(nil), f.Largest...),
				}
			}
			if err := e.runCompaction(job); err != nil {
				return err
			}
		}
	}
	// Level terdalam ditulis ulang di tempat (inPlace). Catat ID awal
	// agar output baru (sudah terenkripsi) tidak ditulis ulang berulang.
	var deepest []uint64
	for _, f := range e.vs.Current().Files[maxLevel] {
		deepest = append(deepest, f.FileID)
	}
	for _, id := range deepest {
		v := e.vs.Current()
		var found *manifest.FileMeta
		for i := range v.Files[maxLevel] {
			if v.Files[maxLevel][i].FileID == id {
				f := v.Files[maxLevel][i]
				found = &f
				break
			}
		}
		if found == nil {
			continue
		}
		job := &compactionJob{
			inputs:  []manifest.FileMeta{*found},
			outLvl:  maxLevel,
			inPlace: true,
		}
		if err := e.runCompaction(job); err != nil {
			return err
		}
	}

	// Pengaman: pastikan tidak ada blob plaintext tersisa yang dirujuk.
	if err := e.rewritePlaintextBlobs(); err != nil {
		return err
	}

	// Hapus segmen WAL lama (plaintext) setelah manifest mencakup seq WAL.
	version := e.vs.Current()
	if version.LastSeq < e.seq {
		return errs.New("IC1002", "manifest belum mencakup seq WAL; segmen lama tidak dihapus", nil)
	}
	active := e.wal.SegmentName()
	walNames, err := listDir(e.fs, "wal")
	if err != nil {
		return err
	}
	for _, name := range walNames {
		if !strings.HasSuffix(name, ".wal") || name == active {
			continue
		}
		if err := e.fs.Remove("wal/" + name); err != nil && !errors.Is(err, vfs.ErrNotExist) {
			return errs.Wrap(err, "IC1004", "hapus segmen WAL lama "+name)
		}
	}
	if err := e.fs.SyncDir("wal"); err != nil {
		return errs.Wrap(err, "IC1004", "fsync dir wal")
	}
	return e.vs.CleanObsolete()
}

// rewritePlaintextBlobs menulis ulang SST yang masih merujuk blob
// plaintext dan menghapus metadata blob plaintext yatim. Blob hasil
// compaction baru sudah terenkripsi sehingga tidak disentuh.
func (e *Engine) rewritePlaintextBlobs() error {
	for {
		v := e.vs.Current()
		var plain []uint64
		for id := range v.Blobs {
			name := blobName(id)
			enc, ok, err := headerEncrypted(e.fs, name, crypto.FileTypeBlob)
			if err != nil {
				return err
			}
			if !ok {
				return errs.New("IC1001", "blob rusak/tanpa header: "+name, nil)
			}
			if !enc {
				plain = append(plain, id)
			}
		}
		if len(plain) == 0 {
			return nil
		}
		sort.Slice(plain, func(i, j int) bool { return plain[i] < plain[j] })
		refs, err := e.allBlobRefs(v)
		if err != nil {
			return err
		}
		targets := map[uint64]manifest.FileMeta{}
		for _, id := range plain {
			for _, f := range refs[id] {
				targets[f.FileID] = f
			}
		}
		if len(targets) == 0 {
			edit := &manifest.Edit{
				NextFileNum:  e.vs.LastFileNum() + 1,
				DeletedBlobs: plain,
			}
			if err := e.vs.Append(edit); err != nil {
				return err
			}
			if err := e.vs.CleanObsolete(); err != nil {
				return err
			}
			continue
		}
		ids := make([]uint64, 0, len(targets))
		for id := range targets {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		for _, id := range ids {
			f := targets[id]
			if f.Level == 0 {
				// Seharusnya tidak terjadi setelah pass SST; aman kan
				// dengan compaction L0 penuh standar.
				cur := e.vs.Current()
				files := cur.Files[0]
				if len(files) == 0 {
					continue
				}
				lo, hi := files[0].Smallest, files[0].Largest
				for i := 1; i < len(files); i++ {
					if string(files[i].Smallest) < string(lo) {
						lo = files[i].Smallest
					}
					if string(files[i].Largest) > string(hi) {
						hi = files[i].Largest
					}
				}
				inputs := append([]manifest.FileMeta{}, files...)
				for _, g := range cur.Files[1] {
					if overlaps(g, lo, hi) {
						inputs = append(inputs, g)
					}
				}
				if err := e.runCompaction(&compactionJob{inputs: inputs, outLvl: 1, largest: append([]byte(nil), hi...)}); err != nil {
					return err
				}
				continue
			}
			job := &compactionJob{
				inputs:  []manifest.FileMeta{f},
				outLvl:  f.Level,
				inPlace: true,
			}
			if err := e.runCompaction(job); err != nil {
				return err
			}
		}
	}
}
