package wal

import (
	"errors"
	"fmt"
	"sort"

	"github.com/Olyssara/IcoriaDB/internal/crc32c"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// Recovery hasil pembacaan ulang WAL.
type Recovery struct {
	// Batches semua batch utuh dalam urutan seq naik.
	Batches []Batch
	// TornBytes jumlah byte di ekor segmen terakhir yang harus dipotong
	// (0 = ekor bersih). Truncate diputuskan pemanggil.
	TornBytes int
	// TornSegment nama segmen (di dir wal) yang ekornya rusak.
	TornSegment string
	// LastSeq seq batch terakhir yang valid (0 = kosong).
	LastSeq uint64
}

// Reader membaca semua record logis dari semua segmen di dir (urut nomor).
type Reader struct {
	fs  vfs.FS
	dir string
}

// OpenReader membuka reader recovery.
func OpenReader(dir string, fs vfs.FS) *Reader { return &Reader{fs: fs, dir: dir} }

// Recover membaca seluruh riwayat. Kebijakan (ON_DISK_FORMAT §4):
//   - ekor rusak (CRC salah dengan sisa nol / record terpotong di akhir
//     file / header tak masuk akal di akhir) = crash biasa → catat
//     TornBytes untuk dipotong, recovery sukses;
//   - CRC salah diikuti data non-nol = korupsi tengah → error IC1001,
//     tidak pernah dipotong diam-diam.
func (r *Reader) Recover() (*Recovery, error) {
	names, err := r.fs.List("wal")
	if err != nil {
		if errors.Is(err, vfs.ErrNotExist) {
			return &Recovery{}, nil
		}
		return nil, errs.Wrap(err, "IC1004", "list wal")
	}
	segs := filterSegmen(names)
	if len(segs) == 0 {
		return &Recovery{}, nil
	}

	rec := &Recovery{}
	for _, name := range segs {
		if err := r.recoverSegment(name, rec); err != nil {
			return nil, err
		}
	}
	sort.SliceStable(rec.Batches, func(i, j int) bool {
		return rec.Batches[i].Seq < rec.Batches[j].Seq
	})
	if len(rec.Batches) > 0 {
		rec.LastSeq = rec.Batches[len(rec.Batches)-1].Seq
	}
	return rec, nil
}

func filterSegmen(names []string) []string {
	var out []string
	for _, n := range names {
		if len(n) >= 5 && n[len(n)-4:] == ".wal" {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return segNum(out[i]) < segNum(out[j])
	})
	return out
}

func segNum(n string) uint64 {
	var v uint64
	for _, c := range n[:len(n)-4] {
		if c < '0' || c > '9' {
			return 0
		}
		v = v*10 + uint64(c-'0')
	}
	return v
}

// recoverSegment memproses satu segmen: baca blok 32 KB, urai record fisik,
// gabungkan fragmentasi FIRST/MIDDLE/LAST jadi record logis.
func (r *Reader) recoverSegment(name string, rec *Recovery) error {
	path := "wal/" + name
	f, err := r.fs.Open(path)
	if errors.Is(err, vfs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errs.Wrap(err, "IC1004", "buka "+path)
	}
	defer func() { _ = f.Close() }()

	var frag []byte // akumulasi payload record terfragmentasi
	inFrag := false

	for blockStart := int64(0); ; blockStart += BlockSize {
		block := make([]byte, BlockSize)
		n, err := f.ReadAt(block, blockStart)
		if n == 0 && err != nil {
			return nil // EOF bersih
		}
		stop, err := parseBlock(block[:n], name, blockStart, &inFrag, &frag, rec)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
	}
}

// parseBlock mengurai satu blok (valid = byte benar-benar terbaca).
// stop=true berarti ekor logis file tercapai di blok ini.
func parseBlock(block []byte, segName string, blockStart int64,
	inFrag *bool, frag *[]byte, rec *Recovery) (stop bool, err error) {

	valid := len(block)
	off := 0
	for off+HeaderSize <= valid {
		crc := binaryLE32(block[off:])
		length := int(binaryLE16(block[off+4:]))
		if off+6 >= valid {
			break // bendera header tidak lengkap: perlakukan sebagai ekor
		}
		typ := block[off+6]

		if crc == 0 && length == 0 && typ == 0 {
			// area belum pernah ditulis: ekor logis file
			return true, nil
		}
		if length > MaxPayloadInBlock || off+HeaderSize+length > BlockSize ||
			off+HeaderSize+length > valid {
			// header tak masuk akal / payload melewati batas: ekor terkotori
			rec.TornBytes += valid - off
			rec.TornSegment = segName
			return true, nil
		}
		payload := block[off+HeaderSize : off+HeaderSize+length]
		want := crc32c.Checksum(block[off+4 : off+HeaderSize+length])
		if crc != want {
			// CRC salah: ekor (sisa nol) → cut; diikuti data → korupsi tengah
			if tailAfter(block, off+HeaderSize+length) {
				rec.TornBytes += valid - off
				rec.TornSegment = segName
				return true, nil
			}
			return false, errs.New("IC1001",
				fmt.Sprintf("wal korup di tengah %s offset %d", segName, blockStart+int64(off)), nil)
		}

		switch typ {
		case recFull:
			if *inFrag {
				return false, errs.New("IC1001",
					fmt.Sprintf("FULL menimpa fragmentasi %s offset %d", segName, blockStart+int64(off)), nil)
			}
			b, err := decodeRecord(payload)
			if err != nil {
				return false, err
			}
			rec.Batches = append(rec.Batches, b)
		case recFirst:
			if *inFrag {
				return false, errs.New("IC1001",
					fmt.Sprintf("FIRST menimpa fragmentasi %s offset %d", segName, blockStart+int64(off)), nil)
			}
			*inFrag = true
			*frag = append((*frag)[:0], payload...)
		case recMiddle:
			if !*inFrag {
				return false, errs.New("IC1001",
					fmt.Sprintf("MIDDLE tanpa FIRST %s offset %d", segName, blockStart+int64(off)), nil)
			}
			*frag = append(*frag, payload...)
		case recLast:
			if !*inFrag {
				return false, errs.New("IC1001",
					fmt.Sprintf("LAST tanpa FIRST %s offset %d", segName, blockStart+int64(off)), nil)
			}
			*frag = append(*frag, payload...)
			b, err := decodeRecord(*frag)
			if err != nil {
				return false, err
			}
			rec.Batches = append(rec.Batches, b)
			*inFrag = false
		case recPadding:
			// pengisi blok; blok selesai di sini
			return true, nil
		default:
			return false, errs.New("IC1001",
				fmt.Sprintf("tipe record %d tidak dikenal %s offset %d", typ, segName, blockStart+int64(off)), nil)
		}
		off += HeaderSize + length
	}
	if off < valid {
		// sisa < HeaderSize di ujung: byte nyasar setelah record valid
		rec.TornBytes += valid - off
		rec.TornSegment = segName
	}
	return false, nil
}

// tailAfter melaporkan apakah semua byte setelah pos adalah nol (indikasi
// ekor belum pernah ditulis / crash saat menulis).
func tailAfter(block []byte, pos int) bool {
	for _, b := range block[pos:] {
		if b != 0 {
			return false
		}
	}
	return true
}

func binaryLE16(b []byte) uint16 {
	return uint16(b[0]) | uint16(b[1])<<8
}

func binaryLE32(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}
