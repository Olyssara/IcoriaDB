// Package engine menautkan lapisan storage menjadi LSM utuh:
// version set ber-refcount di atas manifest, flush memtable → SSTable
// L0, dan kelak iterator gabungan (docs/STORAGE_ENGINE.md).
package engine

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// VersionSet pembuka versi manifest (rank 2, docs/CONCURRENCY_MODEL.md):
// memegang manifest log, versi mutakhir, dan refcount versi lama yang
// masih dipakai pembaca. Version immutable — copy-on-write lewat
// manifest.Version.Apply.
type VersionSet struct {
	fs  vfs.FS
	log *manifest.Log

	mu      sync.Mutex
	current *manifest.Version
	live    map[*manifest.Version]int // versi yang sedang dipinjam pembaca
	// pending file_id yang sudah dipesan/ditulis tetapi belum tercatat di
	// manifest. Sweep obsolete tidak boleh menghapus file in-flight ini.
	pending map[uint64]struct{}
}

// NewVersionSet membungkus log manifest yang sudah dibuka.
func NewVersionSet(fs vfs.FS, log *manifest.Log) *VersionSet {
	return &VersionSet{
		fs:      fs,
		log:     log,
		current: log.Version(),
		live:    map[*manifest.Version]int{},
		pending: map[uint64]struct{}{},
	}
}

// Current versi mutakhir tanpa meminjam — hanya untuk membaca medan
// yang dijamin stabil (daftar file bisa segera usang).
func (vs *VersionSet) Current() *manifest.Version {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	return vs.current
}

// Acquire meminjam versi mutakhir; panggil Release saat selesai agar
// file lama boleh dihapus.
func (vs *VersionSet) Acquire() *manifest.Version {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	vs.live[vs.current]++
	return vs.current
}

// Release mengembalikan pinjaman versi. Refcount nol pada versi lama → file
// yang tidak lagi dirujuk versi mana pun dihapus dari disk. Pelepasan pin
// pada versi current tidak memicu sweep karena current tetap merujuk semua
// filenya (menghindari scan direktori di setiap Get).
func (vs *VersionSet) Release(v *manifest.Version) {
	vs.mu.Lock()
	n := vs.live[v] - 1
	if n <= 0 {
		delete(vs.live, v)
	} else {
		vs.live[v] = n
	}
	old := n <= 0 && v != vs.current
	vs.mu.Unlock()
	if old {
		vs.collectObsolete()
	}
}

// collectObsolete membuang file yang tidak lagi dirujuk versi mana pun.
// mu dipegang sepanjang sweep agar file in-flight yang baru dipesan tidak
// lolos dari snapshot liveFileIDs lalu terhapus setelah dibuat.
// Kegagalan I/O dibiarkan: file yatim dibersihkan lagi sweep saat buka.
func (vs *VersionSet) collectObsolete() {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	_ = removeUnreferenced(vs.fs, vs.liveFileIDs())
}

// Append memasang edit atomik: validasi + tulis manifest + ganti versi
// current. Gagal penulisan = versi lama tetap current. Frontier
// NextFileNum (reservasi NextFileID) selalu disertakan agar tidak
// mundur saat versi diganti dari log.
func (vs *VersionSet) Append(e *manifest.Edit) error {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	if e.NextFileNum < vs.current.NextFileNum {
		e.NextFileNum = vs.current.NextFileNum
	}
	if err := vs.log.Append(e); err != nil {
		return err
	}
	vs.current = vs.log.Version()
	return nil
}

// NextFileID memesan identifier file SST/blob (monoton). ID tertahan
// yang belum tercatat manifest hilang saat crash — tidak berbahaya:
// file yatimnya dibersihkan sweep, nomor boleh terpakai ulang.
func (vs *VersionSet) NextFileID() uint64 {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	id := vs.current.NextFileNum
	vs.current = bumpNext(vs.current, 1)
	return id
}

// ReserveFileID memesan identifier file SST/blob dan menandainya in-flight
// agar sweep obsolete tidak menghapus output yang belum masuk manifest.
// Pemanggil wajib UnreserveFileID setelah file dihapus/dibuktikan gagal,
// atau setelah Append berhasil memasangnya di versi current.
func (vs *VersionSet) ReserveFileID() uint64 {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	id := vs.current.NextFileNum
	vs.current = bumpNext(vs.current, 1)
	vs.pending[id] = struct{}{}
	return id
}

// UnreserveFileID melepas perlindungan sweep untuk file in-flight yang
// sudah selesai (terpasang di manifest, dihapus, atau gagal dibuat).
func (vs *VersionSet) UnreserveFileID(id uint64) {
	vs.mu.Lock()
	delete(vs.pending, id)
	vs.mu.Unlock()
}

// LastFileNum nomor file terakhir yang diperuntukkan — disertakan dalam
// edit agar manifest mencatat penomoran.
func (vs *VersionSet) LastFileNum() uint64 {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	return vs.current.NextFileNum - 1
}

// bumpNext mengembalikan versi baru dengan NextFileNum +n (peta tak
// disentuh — hanya skalar).
func bumpNext(v *manifest.Version, n uint64) *manifest.Version {
	nv := *v
	nv.NextFileNum = v.NextFileNum + n
	return &nv
}

// CleanObsolete menghapus file SST yang tidak dirujuk versi current
// maupun versi hidup lain — dipanggil saat buka database (yatim akibat
// crash di antara tulis file dan append manifest).
func (vs *VersionSet) CleanObsolete() error {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	return removeUnreferenced(vs.fs, vs.liveFileIDs())
}

// HasReaders true bila ada versi yang sedang dipinjam pembaca (snapshot
// atau Get). Dipakai migrasi enkripsi, yang wajib menghapus file lama.
func (vs *VersionSet) HasReaders() bool {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	return len(vs.live) > 0
}

// liveFileIDs kumpulan file_id yang masih dirujuk. Harus dipanggil
// dengan mu dipegang.
func (vs *VersionSet) liveFileIDs() map[uint64]struct{} {
	ids := map[uint64]struct{}{}
	add := func(v *manifest.Version) {
		if v == nil {
			return
		}
		for _, files := range v.Files {
			for i := range files {
				ids[files[i].FileID] = struct{}{}
			}
		}
		for id := range v.Blobs {
			ids[id] = struct{}{}
		}
	}
	add(vs.current)
	for v := range vs.live {
		add(v)
	}
	for id := range vs.pending {
		ids[id] = struct{}{}
	}
	return ids
}

// removeUnreferenced menghapus sst/*.sst yang id-nya tidak dirujuk.
func removeUnreferenced(fs vfs.FS, ids map[uint64]struct{}) error {
	for _, dir := range []struct{ name, suffix string }{{"sst", ".sst"}, {"blob", ".blob"}} {
		names, err := fs.List(dir.name)
		if err != nil {
			if errors.Is(err, vfs.ErrNotExist) {
				continue
			}
			return errs.Wrap(err, "IC1003", "list "+dir.name)
		}
		for _, n := range names {
			if !strings.HasSuffix(n, dir.suffix) {
				continue
			}
			id, err := strconv.ParseUint(strings.TrimSuffix(n, dir.suffix), 10, 64)
			if err != nil {
				continue // bukan penamaan kita
			}
			if _, ok := ids[id]; ok {
				continue
			}
			if err := fs.Remove(dir.name + "/" + n); err != nil && !errors.Is(err, vfs.ErrNotExist) {
				return errs.Wrap(err, "IC1003", "hapus "+dir.name+" yatim "+n)
			}
		}
	}
	return nil
}

// sstName nama file SST untuk file_id (pad 6 digit, ON_DISK_FORMAT §3).
func sstName(id uint64) string {
	return fmt.Sprintf("sst/%06d.sst", id)
}

// blobName nama file blob log untuk file_id (pad 6 digit, ON_DISK_FORMAT §3).
func blobName(id uint64) string {
	return fmt.Sprintf("blob/%06d.blob", id)
}
