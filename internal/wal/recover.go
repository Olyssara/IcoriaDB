package wal

import (
	"errors"
	"io"
	"sort"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// Recovery hasil pembacaan ulang WAL.
type Recovery struct {
	// Batches semua batch utuh dalam urutan seq naik.
	Batches []Batch
	// TornBytes jumlah byte di ekor TornSegment yang harus dipotong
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

// recoverSegment memproses satu segmen: framing record fisik diurai
// RecordReader (blok 32 KB, fragmentasi FIRST/MIDDLE/LAST disusun ulang),
// payload tiap record logis didekode jadi Batch.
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

	rr := NewRecordReader(f, path)
	for {
		payload, err := rr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		b, err := decodeRecord(payload)
		if err != nil {
			return err
		}
		rec.Batches = append(rec.Batches, b)
	}
	if rr.Torn {
		// TornBytes milik segmen tempat ekornya rusak: pemanggil memotong
		// ekor segmen itu, bukan segmen lain.
		rec.TornBytes = rr.TornBytes
		rec.TornSegment = name
	}
	return nil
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
