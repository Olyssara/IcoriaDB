package engine

import (
	"bytes"

	"github.com/Olyssara/IcoriaDB/internal/blob"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/sstable"
)

// blobNeedsGC true bila live_bytes / size < 50% (dihitung tanpa overflow).
func blobNeedsGC(b manifest.BlobMeta) bool {
	return b.Size > 0 && b.LiveBytes <= (b.Size-1)/2
}

// sstBlobRefs memindai satu SST dan mengembalikan kumpulan file_id blob
// yang dirujuk entri pointer.
func (e *Engine) sstBlobRefs(meta manifest.FileMeta) (map[uint64]struct{}, error) {
	s, err := openSSTSource(e.fs, meta, e.opts.Keyring, e.blockCache)
	if err != nil {
		return nil, errs.Wrap(err, "IC1001", "buka sst untuk rujukan blob")
	}
	defer s.Close()
	refs := map[uint64]struct{}{}
	for s.Valid() {
		ik, val := s.Entry()
		if ik.Kind == 0 {
			return nil, errs.New("IC1001", "kunci internal SST tidak sah", nil)
		}
		if ik.Kind == sstable.KindBlobPtr {
			p, err := blob.DecodePtr(val)
			if err != nil {
				return nil, err
			}
			refs[p.FileID] = struct{}{}
		}
		s.Next()
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	return refs, nil
}

// allBlobRefs memetakan file_id blob ke daftar SST yang merujuknya.
func (e *Engine) allBlobRefs(v *manifest.Version) (map[uint64][]manifest.FileMeta, error) {
	refs := map[uint64][]manifest.FileMeta{}
	for lvl := 0; lvl <= maxLevel; lvl++ {
		for _, f := range v.Files[lvl] {
			r, err := e.sstBlobRefs(f)
			if err != nil {
				return nil, err
			}
			for id := range r {
				refs[id] = append(refs[id], f)
			}
		}
	}
	return refs, nil
}

// pickBlobGCJob memilih blob dengan rasio hidup < 50% dan menyusun job
// penulisan ulang record hidup. Blob yang dirujuk file L0 memicu
// compaction L0 penuh (termasuk file L1 tumpang tindih); file level
// bawah ditulis ulang di level yang sama (inPlace).
func (e *Engine) pickBlobGCJob(v *manifest.Version, refs map[uint64][]manifest.FileMeta) (*compactionJob, uint64, bool) {
	var cand uint64
	found := false
	for id, b := range v.Blobs {
		if !blobNeedsGC(b) {
			continue
		}
		if !found || id < cand {
			cand, found = id, true
		}
	}
	if !found {
		return nil, 0, false
	}
	files := refs[cand]
	if len(files) == 0 {
		return &compactionJob{inputs: nil, outLvl: 0, inPlace: true}, cand, true
	}
	for _, f := range files {
		if f.Level == 0 {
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
			for _, g := range v.Files[1] {
				if overlaps(g, lo, hi) {
					inputs = append(inputs, g)
				}
			}
			// Pastikan seluruh file perujuk ikut diganti; jika tidak,
			// lewati GC daripada menghapus blob yang masih dirujuk.
			inputIDs := map[uint64]bool{}
			for _, in := range inputs {
				inputIDs[in.FileID] = true
			}
			for _, rf := range files {
				if !inputIDs[rf.FileID] {
					return nil, 0, false
				}
			}
			return &compactionJob{inputs: inputs, outLvl: 1, largest: hi}, cand, true
		}
	}
	lvl := files[0].Level
	for _, f := range files {
		if f.Level != lvl {
			// Invarian engine: satu blob dimiliki satu SST. Dataset asing
			// dengan rujukan lintas level ditolak aman, bukan dihapus salah.
			return nil, 0, false
		}
	}
	return &compactionJob{inputs: append([]manifest.FileMeta{}, files...), outLvl: lvl, inPlace: true}, cand, true
}

// gcOneBlob menjalankan satu langkah GC blob. Mengembalikan true bila ada
// pekerjaan yang dilakukan.
func (e *Engine) gcOneBlob() (bool, error) {
	v := e.vs.Current()
	hasCand := false
	for _, b := range v.Blobs {
		if blobNeedsGC(b) {
			hasCand = true
			break
		}
	}
	if !hasCand {
		return false, nil
	}
	refs, err := e.allBlobRefs(v)
	if err != nil {
		return false, err
	}
	job, cand, ok := e.pickBlobGCJob(v, refs)
	if !ok {
		return false, nil
	}
	if len(job.inputs) == 0 {
		edit := &manifest.Edit{NextFileNum: e.vs.LastFileNum() + 1, DeletedBlobs: []uint64{cand}}
		if err := e.vs.Append(edit); err != nil {
			return false, err
		}
		return true, e.vs.CleanObsolete()
	}
	if err := e.runCompaction(job); err != nil {
		return false, err
	}
	return true, nil
}

// GCBlobs menjalankan garbage collection blob: menulis ulang record hidup
// dari file blob dengan live_bytes/size < 50% ke file baru, mengganti
// pointer SST, lalu menghapus metadata blob lama secara atomik. File lama
// baru dihapus setelah tidak ada versi/snapshot yang meminjamnya.
func (e *Engine) GCBlobs() (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return 0, errs.New("IC4002", "engine sudah ditutup", nil)
	}
	n := 0
	for {
		done, err := e.gcOneBlob()
		if err != nil {
			return n, err
		}
		if !done {
			return n, nil
		}
		n++
	}
}
