package manifest

import (
	"bytes"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// Version snapshot state version set: daftar file SST per level, blob
// log, dan penanda pemulihan. Immutable setelah dibangun — Apply
// mengembalikan versi baru (copy-on-write) sehingga pembaca boleh
// memegang referensi versi lama selagi compaction memasang yang baru.
type Version struct {
	Comparator    string
	LogNumber     uint64
	NextFileNum   uint64
	LastSeq       uint64
	GCWatermark   uint64
	FormatUpgrade uint64

	// CompactPointers posisi pemindaian compaction terakhir per level.
	CompactPointers map[int][]byte
	// Files daftar file per level, dalam urutan pendaftaran.
	Files map[int][]FileMeta
	// Blobs file blob log aktif.
	Blobs map[uint64]BlobMeta
}

// NewVersion versi kosong siap dipakai.
func NewVersion() *Version {
	return &Version{
		CompactPointers: map[int][]byte{},
		Files:           map[int][]FileMeta{},
		Blobs:           map[uint64]BlobMeta{},
	}
}

// Apply mengembalikan versi baru hasil edit; v tidak diubah.
//
// Validasi: file_id 0, size negatif, smallest > largest, level di luar
// batas, dan id duplikat = error (tanda manifest tidak konsisten).
// Penghapusan file/blob yang tidak ada = no-op — replay manifest harus
// idempoten terhadap crash di tengah rotasi.
//
// ponytail: seluruh peta diklon per Apply (O jumlah file per edit);
// copy-on-write per-level lebih hemat, pasang saat compaction menuntut.
func (v *Version) Apply(e *Edit) (*Version, error) {
	if e == nil {
		return v, nil
	}
	nv := *v
	touchFiles := len(e.NewFiles) > 0 || len(e.DeletedFiles) > 0
	touchBlobs := len(e.NewBlobs) > 0 || len(e.DeletedBlobs) > 0
	touchPtrs := len(e.CompactPtrs) > 0
	if touchFiles {
		nv.Files = cloneFiles(v.Files)
	}
	if touchBlobs {
		nv.Blobs = cloneBlobs(v.Blobs)
	}
	if touchPtrs {
		nv.CompactPointers = clonePointers(v.CompactPointers)
	}

	// hapus dulu: edit atomik boleh mengganti id yang sama (compaction
	// memindahkan file antar level), validasi duplikat menyusul
	for i := range e.DeletedFiles {
		d := e.DeletedFiles[i]
		lvl := nv.Files[d.Level]
		for j := range lvl {
			if lvl[j].FileID == d.FileID {
				nv.Files[d.Level] = append(lvl[:j], lvl[j+1:]...)
				break
			}
		}
	}
	for i := range e.NewFiles {
		f := e.NewFiles[i]
		if f.FileID == 0 {
			return nil, errs.New("IC1003", "file_id 0 tidak sah", nil)
		}
		if f.Level < 0 || f.Level > maxLevelSanity {
			return nil, errs.New("IC1003", "level tak masuk akal", nil)
		}
		if f.Size < 0 {
			return nil, errs.New("IC1003", "size file negatif", nil)
		}
		if bytes.Compare(f.Smallest, f.Largest) > 0 {
			return nil, errs.New("IC1003", "smallest > largest", nil)
		}
		if _, ok := nv.Blobs[f.FileID]; ok {
			return nil, errs.New("IC1003", "file_id bentrok dengan blob", nil)
		}
		if hasFileID(nv.Files, f.FileID) {
			return nil, errs.New("IC1003", "file_id duplikat", nil)
		}
		nv.Files[f.Level] = append(nv.Files[f.Level], f)
	}
	for i := range e.NewBlobs {
		b := e.NewBlobs[i]
		if b.FileID == 0 {
			return nil, errs.New("IC1003", "file_id blob 0 tidak sah", nil)
		}
		if hasFileID(nv.Files, b.FileID) {
			return nil, errs.New("IC1003", "file_id blob bentrok dengan SST", nil)
		}
		if _, ok := nv.Blobs[b.FileID]; ok {
			return nil, errs.New("IC1003", "file_id blob duplikat", nil)
		}
		nv.Blobs[b.FileID] = b
	}
	for _, id := range e.DeletedBlobs {
		delete(nv.Blobs, id)
	}
	for i := range e.CompactPtrs {
		c := e.CompactPtrs[i]
		nv.CompactPointers[c.Level] = append([]byte(nil), c.Key...)
	}
	if e.Comparator != "" {
		nv.Comparator = e.Comparator
	}
	if e.LogNumber != 0 {
		nv.LogNumber = e.LogNumber
	}
	if e.NextFileNum != 0 {
		nv.NextFileNum = e.NextFileNum
	}
	if e.LastSeq != 0 {
		nv.LastSeq = e.LastSeq
	}
	if e.HasGCWatermark {
		nv.GCWatermark = e.GCWatermark
	}
	if e.HasFormatUpgrade {
		nv.FormatUpgrade = e.FormatUpgrade
	}
	return &nv, nil
}

// CheckpointEdit mengembalikan edit SNAPSHOT_CHECKPOINT yang memuat
// seluruh versi: dipakai saat membuat manifest baru.
func (v *Version) CheckpointEdit() *Edit {
	e := &Edit{
		Snapshot:    true,
		Comparator:  v.Comparator,
		LogNumber:   v.LogNumber,
		NextFileNum: v.NextFileNum,
		LastSeq:     v.LastSeq,
	}
	if v.GCWatermark != 0 {
		e.GCWatermark, e.HasGCWatermark = v.GCWatermark, true
	}
	if v.FormatUpgrade != 0 {
		e.FormatUpgrade, e.HasFormatUpgrade = v.FormatUpgrade, true
	}
	for lvl := range v.Files {
		e.NewFiles = append(e.NewFiles, v.Files[lvl]...)
	}
	for _, b := range v.Blobs {
		e.NewBlobs = append(e.NewBlobs, b)
	}
	for lvl, key := range v.CompactPointers {
		if len(key) > 0 {
			e.CompactPtrs = append(e.CompactPtrs, CompactPointer{Level: lvl, Key: key})
		}
	}
	return e
}

func hasFileID(files map[int][]FileMeta, id uint64) bool {
	for _, lvl := range files {
		for i := range lvl {
			if lvl[i].FileID == id {
				return true
			}
		}
	}
	return false
}

func cloneFiles(src map[int][]FileMeta) map[int][]FileMeta {
	dst := make(map[int][]FileMeta, len(src))
	for lvl, files := range src {
		dst[lvl] = append([]FileMeta(nil), files...)
	}
	return dst
}

func cloneBlobs(src map[uint64]BlobMeta) map[uint64]BlobMeta {
	dst := make(map[uint64]BlobMeta, len(src))
	for id, b := range src {
		dst[id] = b
	}
	return dst
}

func clonePointers(src map[int][]byte) map[int][]byte {
	dst := make(map[int][]byte, len(src))
	for lvl, key := range src {
		dst[lvl] = append([]byte(nil), key...)
	}
	return dst
}
