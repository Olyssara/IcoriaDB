package engine

import (
	"github.com/Olyssara/IcoriaDB/internal/blob"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// blobResolver membaca nilai blob berdasarkan pointer dan kunci user.
// Satu resolver memiliki cache handle file blob sampai Close; dipakai
// selama satu Get atau satu MergeIter.
type blobResolver struct {
	fs      vfs.FS
	blobs   map[uint64]manifest.BlobMeta
	keyring *crypto.Keyring
	readers map[uint64]*blob.Reader
}

func newBlobResolver(fs vfs.FS, blobs map[uint64]manifest.BlobMeta, keyring *crypto.Keyring) *blobResolver {
	return &blobResolver{fs: fs, blobs: blobs, keyring: keyring, readers: map[uint64]*blob.Reader{}}
}

func (r *blobResolver) Resolve(key, ptrBytes []byte) ([]byte, error) {
	p, err := blob.DecodePtr(ptrBytes)
	if err != nil {
		return nil, err
	}
	meta, ok := r.blobs[p.FileID]
	if !ok {
		return nil, errs.New("IC1001", "pointer blob merujuk file tidak terdaftar", nil)
	}
	if meta.Size != 0 && (p.Offset >= meta.Size || p.Length > meta.Size-p.Offset) {
		return nil, errs.New("IC1001", "pointer blob di luar ukuran metadata", nil)
	}
	br := r.readers[p.FileID]
	if br == nil {
		br, err = blob.OpenReader(r.fs, blobName(p.FileID), r.keyring)
		if err != nil {
			return nil, err
		}
		r.readers[p.FileID] = br
	}
	return br.ReadValue(p, key)
}

func (r *blobResolver) Close() {
	for _, br := range r.readers {
		_ = br.Close()
	}
	r.readers = nil
}

// blobSink menulis nilai besar ke satu file blob baru secara malas.
// ID file dipesan dari VersionSet saat record pertama ditulis dan tetap
// terlindungi sweep sampai Commit (edit manifest durable) atau Abort.
type blobSink struct {
	fs   vfs.FS
	vs   *VersionSet
	opts blob.Options

	id        uint64
	name      string
	w         *blob.Writer
	reserved  bool
	finished  bool
	liveBytes uint64
}

func newBlobSink(fs vfs.FS, vs *VersionSet, opts blob.Options) *blobSink {
	return &blobSink{fs: fs, vs: vs, opts: opts}
}

func (s *blobSink) Append(key, value []byte, live bool) ([]byte, error) {
	if !s.reserved {
		id := s.vs.ReserveFileID()
		name := blobName(id)
		opts := s.opts
		opts.FileID = id
		w, err := blob.OpenWriter(s.fs, name, opts)
		if err != nil {
			s.vs.UnreserveFileID(id)
			return nil, err
		}
		s.id, s.name, s.w, s.reserved = id, name, w, true
	}
	ptr, err := s.w.Append(key, value)
	if err != nil {
		return nil, err
	}
	if live {
		s.liveBytes += ptr.Length
	}
	return ptr.Encode(), nil
}

// Finish men-sync blob dan mengembalikan metadata manifest. ID tetap
// dipesan sampai pemanggil Commit setelah Append manifest sukses.
func (s *blobSink) Finish() (manifest.BlobMeta, bool, error) {
	if !s.reserved {
		return manifest.BlobMeta{}, false, nil
	}
	if s.finished {
		return manifest.BlobMeta{}, false, errs.New("IC1001", "blob sink sudah selesai", nil)
	}
	size, err := s.w.Finish()
	if err != nil {
		return manifest.BlobMeta{}, false, err
	}
	s.w = nil
	s.finished = true
	return manifest.BlobMeta{FileID: s.id, Size: size, LiveBytes: s.liveBytes}, true, nil
}

// Commit melepas reservasi ID setelah edit manifest durable; file blob
// tidak boleh dihapus lagi oleh Abort.
func (s *blobSink) Commit() {
	if s.reserved {
		s.vs.UnreserveFileID(s.id)
	}
	s.reserved, s.finished = false, false
	s.id, s.name, s.w = 0, "", nil
	s.liveBytes = 0
}

// Abort menutup/menghapus file blob yang belum terpasang di manifest dan
// melepas reservasi ID. Aman dipanggil berulang.
func (s *blobSink) Abort() {
	if s.w != nil {
		s.w.Abort()
		s.w = nil
	} else if s.reserved && s.finished && s.fs != nil && s.name != "" {
		_ = s.fs.Remove(s.name)
	}
	if s.reserved {
		s.vs.UnreserveFileID(s.id)
	}
	s.reserved, s.finished = false, false
	s.id, s.name, s.w = 0, "", nil
	s.liveBytes = 0
}
