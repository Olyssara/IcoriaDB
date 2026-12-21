// Package manifest mengimplementasikan log version set sesuai
// docs/ON_DISK_FORMAT.md §6: log gaya WAL (framing blok 32 KB dari
// internal/wal) berisi VersionEdit; checkpoint penuh (SNAPSHOT_CHECKPOINT)
// saat rotasi dan saat start; file CURRENT diganti atomik.
//
// Wire format VersionEdit — urutan tetap, tag varint lalu field:
//
//	12 SNAPSHOT        marker tanpa field (edit memuat seluruh versi)
//	 1 COMPARATOR_NAME len(varint) | bytes
//	 2 LOG_NUMBER      varint
//	 3 NEXT_FILE_NUMBER varint
//	 4 LAST_SEQUENCE   varint
//	 5 NEW_FILE        level,file_id,size,min_ts,max_ts (varint) |
//	                   len|smallest, len|largest, sha384 (48 byte tetap)
//	 6 DELETED_FILE    level,file_id (varint)
//	 7 NEW_BLOB        file_id,size,live_bytes (varint)
//	 8 DELETED_BLOB    file_id (varint)
//	 9 COMPACT_POINTER level (varint) | len | key
//	10 GC_WATERMARK    varint
//	11 FORMAT_UPGRADE  varint
//
// Field skalar dengan nilai nol tidak ditulis (tidak hadir = tidak berubah);
// GC_WATERMARK/FORMAT_UPGRADE memakai flag eksplisit karena 0 adalah nilai
// sah. Tag tak dikenal = IC1003.
package manifest

import (
	"encoding/binary"
	"math"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// Tag VersionEdit (ON_DISK_FORMAT §6).
const (
	tagComparator     = 1
	tagLogNumber      = 2
	tagNextFileNum    = 3
	tagLastSeq        = 4
	tagNewFile        = 5
	tagDeletedFile    = 6
	tagNewBlob        = 7
	tagDeletedBlob    = 8
	tagCompactPointer = 9
	tagGCWatermark    = 10
	tagFormatUpgrade  = 11
	tagSnapshot       = 12
)

// SHA384Size panjang hash integritas file SST dalam NEW_FILE.
const SHA384Size = 48

// FileMeta metadata satu file SST dalam version set.
type FileMeta struct {
	Level    int
	FileID   uint64
	Size     int64
	Smallest []byte
	Largest  []byte
	MinTS    uint64 // HLC terkecil di file
	MaxTS    uint64 // HLC terbesar di file
	SHA384   [SHA384Size]byte
}

// BlobMeta metadata satu file blob log (value separation).
type BlobMeta struct {
	FileID    uint64
	Size      uint64
	LiveBytes uint64
}

// CompactPointer posisi pemindaian compaction terakhir per level.
type CompactPointer struct {
	Level int
	Key   []byte
}

// Edit satu transaksi version set: kumpulan perubahan atomik.
// Edit kosong (semua field nol) tidak menulis apa-apa.
type Edit struct {
	Comparator       string
	LogNumber        uint64
	NextFileNum      uint64
	LastSeq          uint64
	NewFiles         []FileMeta
	DeletedFiles     []FileMeta // hanya Level dan FileID yang dipakai
	NewBlobs         []BlobMeta
	DeletedBlobs     []uint64
	CompactPtrs      []CompactPointer
	GCWatermark      uint64
	HasGCWatermark   bool
	FormatUpgrade    uint64
	HasFormatUpgrade bool
	Snapshot         bool // SNAPSHOT_CHECKPOINT: memuat seluruh versi
}

// encodeEdit menyusun payload record logis manifest.
func encodeEdit(e *Edit) []byte {
	var out []byte
	if e.Snapshot {
		out = binary.AppendUvarint(out, tagSnapshot)
	}
	if e.Comparator != "" {
		out = binary.AppendUvarint(out, tagComparator)
		out = binary.AppendUvarint(out, uint64(len(e.Comparator)))
		out = append(out, e.Comparator...)
	}
	if e.LogNumber != 0 {
		out = binary.AppendUvarint(out, tagLogNumber)
		out = binary.AppendUvarint(out, e.LogNumber)
	}
	if e.NextFileNum != 0 {
		out = binary.AppendUvarint(out, tagNextFileNum)
		out = binary.AppendUvarint(out, e.NextFileNum)
	}
	if e.LastSeq != 0 {
		out = binary.AppendUvarint(out, tagLastSeq)
		out = binary.AppendUvarint(out, e.LastSeq)
	}
	for i := range e.NewFiles {
		f := &e.NewFiles[i]
		out = binary.AppendUvarint(out, tagNewFile)
		out = binary.AppendUvarint(out, uint64(f.Level))
		out = binary.AppendUvarint(out, f.FileID)
		out = binary.AppendUvarint(out, uint64(f.Size))
		out = binary.AppendUvarint(out, f.MinTS)
		out = binary.AppendUvarint(out, f.MaxTS)
		out = binary.AppendUvarint(out, uint64(len(f.Smallest)))
		out = append(out, f.Smallest...)
		out = binary.AppendUvarint(out, uint64(len(f.Largest)))
		out = append(out, f.Largest...)
		out = append(out, f.SHA384[:]...)
	}
	for i := range e.DeletedFiles {
		f := &e.DeletedFiles[i]
		out = binary.AppendUvarint(out, tagDeletedFile)
		out = binary.AppendUvarint(out, uint64(f.Level))
		out = binary.AppendUvarint(out, f.FileID)
	}
	for i := range e.NewBlobs {
		b := &e.NewBlobs[i]
		out = binary.AppendUvarint(out, tagNewBlob)
		out = binary.AppendUvarint(out, b.FileID)
		out = binary.AppendUvarint(out, b.Size)
		out = binary.AppendUvarint(out, b.LiveBytes)
	}
	for _, id := range e.DeletedBlobs {
		out = binary.AppendUvarint(out, tagDeletedBlob)
		out = binary.AppendUvarint(out, id)
	}
	for i := range e.CompactPtrs {
		c := &e.CompactPtrs[i]
		out = binary.AppendUvarint(out, tagCompactPointer)
		out = binary.AppendUvarint(out, uint64(c.Level))
		out = binary.AppendUvarint(out, uint64(len(c.Key)))
		out = append(out, c.Key...)
	}
	if e.HasGCWatermark {
		out = binary.AppendUvarint(out, tagGCWatermark)
		out = binary.AppendUvarint(out, e.GCWatermark)
	}
	if e.HasFormatUpgrade {
		out = binary.AppendUvarint(out, tagFormatUpgrade)
		out = binary.AppendUvarint(out, e.FormatUpgrade)
	}
	return out
}

// decodeEdit membalik encodeEdit. Payload terpotong / tag asing /
// ukuran tak masuk akal = IC1003.
func decodeEdit(b []byte) (*Edit, error) {
	e := &Edit{}
	for len(b) > 0 {
		tag, rest, err := uvarint(b)
		if err != nil {
			return nil, err
		}
		b = rest
		switch tag {
		case tagSnapshot:
			e.Snapshot = true
		case tagComparator:
			n, rest2, err := uvarint(b)
			if err != nil || uint64(len(rest2)) < n {
				return nil, errs.New("IC1003", "comparator terpotong", nil)
			}
			e.Comparator = string(rest2[:n])
			b = rest2[n:]
		case tagLogNumber:
			e.LogNumber, b, err = uvarint(b)
			if err != nil {
				return nil, err
			}
		case tagNextFileNum:
			e.NextFileNum, b, err = uvarint(b)
			if err != nil {
				return nil, err
			}
		case tagLastSeq:
			e.LastSeq, b, err = uvarint(b)
			if err != nil {
				return nil, err
			}
		case tagNewFile:
			f, rest2, err := decodeFileMeta(b)
			if err != nil {
				return nil, err
			}
			e.NewFiles = append(e.NewFiles, f)
			b = rest2
		case tagDeletedFile:
			f := FileMeta{}
			var lvl uint64
			lvl, b, err = uvarint(b)
			if err != nil {
				return nil, err
			}
			f.FileID, b, err = uvarint(b)
			if err != nil {
				return nil, err
			}
			f.Level, err = levelFrom(lvl)
			if err != nil {
				return nil, err
			}
			e.DeletedFiles = append(e.DeletedFiles, f)
		case tagNewBlob:
			bm := BlobMeta{}
			bm.FileID, b, err = uvarint(b)
			if err != nil {
				return nil, err
			}
			bm.Size, b, err = uvarint(b)
			if err != nil {
				return nil, err
			}
			bm.LiveBytes, b, err = uvarint(b)
			if err != nil {
				return nil, err
			}
			e.NewBlobs = append(e.NewBlobs, bm)
		case tagDeletedBlob:
			var id uint64
			id, b, err = uvarint(b)
			if err != nil {
				return nil, err
			}
			e.DeletedBlobs = append(e.DeletedBlobs, id)
		case tagCompactPointer:
			var lvl, n uint64
			lvl, b, err = uvarint(b)
			if err != nil {
				return nil, err
			}
			n, b, err = uvarint(b)
			if err != nil {
				return nil, err
			}
			if uint64(len(b)) < n {
				return nil, errs.New("IC1003", "compact pointer terpotong", nil)
			}
			lvlInt, err := levelFrom(lvl)
			if err != nil {
				return nil, err
			}
			e.CompactPtrs = append(e.CompactPtrs,
				CompactPointer{Level: lvlInt, Key: append([]byte(nil), b[:n]...)})
			b = b[n:]
		case tagGCWatermark:
			e.GCWatermark, b, err = uvarint(b)
			if err != nil {
				return nil, err
			}
			e.HasGCWatermark = true
		case tagFormatUpgrade:
			e.FormatUpgrade, b, err = uvarint(b)
			if err != nil {
				return nil, err
			}
			e.HasFormatUpgrade = true
		default:
			return nil, errs.New("IC1003", "tag edit tidak dikenal", nil)
		}
	}
	return e, nil
}

// decodeFileMeta mengurai field tag 5 dari b, mengembalikan sisa.
func decodeFileMeta(b []byte) (FileMeta, []byte, error) {
	var f FileMeta
	var err error
	var lvl uint64
	lvl, b, err = uvarint(b)
	if err != nil {
		return f, nil, err
	}
	f.Level, err = levelFrom(lvl)
	if err != nil {
		return f, nil, err
	}
	f.FileID, b, err = uvarint(b)
	if err != nil {
		return f, nil, err
	}
	var size uint64
	size, b, err = uvarint(b)
	if err != nil {
		return f, nil, err
	}
	if size > math.MaxInt64 {
		return f, nil, errs.New("IC1003", "size file tak masuk akal", nil)
	}
	f.Size = int64(size)
	f.MinTS, b, err = uvarint(b)
	if err != nil {
		return f, nil, err
	}
	f.MaxTS, b, err = uvarint(b)
	if err != nil {
		return f, nil, err
	}
	var klen uint64
	klen, b, err = uvarint(b)
	if err != nil || uint64(len(b)) < klen {
		return f, nil, errs.New("IC1003", "smallest key terpotong", nil)
	}
	f.Smallest = append([]byte(nil), b[:klen]...)
	b = b[klen:]
	klen, b, err = uvarint(b)
	if err != nil || uint64(len(b)) < klen {
		return f, nil, errs.New("IC1003", "largest key terpotong", nil)
	}
	f.Largest = append([]byte(nil), b[:klen]...)
	b = b[klen:]
	if len(b) < SHA384Size {
		return f, nil, errs.New("IC1003", "sha384 terpotong", nil)
	}
	copy(f.SHA384[:], b[:SHA384Size])
	return f, b[SHA384Size:], nil
}

func uvarint(b []byte) (uint64, []byte, error) {
	v, n := binary.Uvarint(b)
	if n <= 0 {
		return 0, nil, errs.New("IC1003", "varint rusak", nil)
	}
	return v, b[n:], nil
}

// maxLevelSanity batas level agar key peta tetap waras; batas level
// sesungguhnya ditetapkan konfigurasi engine.
const maxLevelSanity = 63

func levelFrom(v uint64) (int, error) {
	if v > maxLevelSanity {
		return 0, errs.New("IC1003", "level tak masuk akal", nil)
	}
	return int(v), nil
}
