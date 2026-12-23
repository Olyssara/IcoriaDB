package engine

import (
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/Olyssara/IcoriaDB/internal/blob"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/sstable"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

// EncryptionHeaderReport ringkasan status header file data tanpa membuka
// kunci (nama file, jumlah file, dan daftar file yang tampak plaintext).
type EncryptionHeaderReport struct {
	ManifestName      string
	ManifestEncrypted bool
	WALTotal          int
	WALEncrypted      int
	SSTTotal          int
	SSTEncrypted      int
	BlobTotal         int
	BlobEncrypted     int
	Plaintext         []string
}

// AllEncrypted true bila tidak ada file data yang terdeteksi plaintext.
func (r EncryptionHeaderReport) AllEncrypted() bool { return len(r.Plaintext) == 0 }

// InspectEncryption memindai header manifest aktif, seluruh segmen WAL,
// file SST, blob, dan file sementara di tmp tanpa menulis atau membuka
// kunci. File plaintext dicatat di Plaintext.
func InspectEncryption(fs vfs.FS) (EncryptionHeaderReport, error) {
	var rep EncryptionHeaderReport
	addPlain := func(name string) {
		rep.Plaintext = append(rep.Plaintext, name)
	}
	active, err := readCurrentName(fs)
	if err != nil && !errors.Is(err, vfs.ErrNotExist) {
		return rep, err
	}
	root, err := listDir(fs, "")
	if err != nil {
		return rep, err
	}
	var manifestNames []string
	for _, n := range root {
		if strings.HasPrefix(n, "MANIFEST-") {
			manifestNames = append(manifestNames, n)
		}
	}
	sort.Strings(manifestNames)
	for _, n := range manifestNames {
		enc, ok, herr := headerEncrypted(fs, n, crypto.FileTypeMan)
		if herr != nil {
			return rep, herr
		}
		if !ok {
			addPlain(n)
			continue
		}
		if n == active {
			rep.ManifestName = n
			rep.ManifestEncrypted = enc
		}
		if !enc {
			addPlain(n)
		}
	}
	if active != "" && rep.ManifestName == "" {
		// CURRENT menunjuk manifest yang belum terdaftar (mungkin rusak).
		enc, ok, herr := headerEncrypted(fs, active, crypto.FileTypeMan)
		if herr != nil {
			return rep, herr
		}
		rep.ManifestName = active
		if ok && enc {
			rep.ManifestEncrypted = true
		} else {
			addPlain(active)
		}
	}

	scan := func(dir, suffix string, expect byte) (total, encrypted int, err error) {
		names, lerr := listDir(fs, dir)
		if lerr != nil {
			return 0, 0, lerr
		}
		for _, n := range names {
			if suffix != "" && !strings.HasSuffix(n, suffix) {
				continue
			}
			total++
			path := dir + "/" + n
			enc, ok, herr := headerEncrypted(fs, path, expect)
			if herr != nil {
				return total, encrypted, herr
			}
			if enc && ok {
				encrypted++
			} else {
				addPlain(path)
			}
		}
		return total, encrypted, nil
	}
	if rep.WALTotal, rep.WALEncrypted, err = scan("wal", ".wal", crypto.FileTypeWAL); err != nil {
		return rep, err
	}
	if rep.SSTTotal, rep.SSTEncrypted, err = scan("sst", ".sst", crypto.FileTypeSST); err != nil {
		return rep, err
	}
	if rep.BlobTotal, rep.BlobEncrypted, err = scan("blob", ".blob", crypto.FileTypeBlob); err != nil {
		return rep, err
	}
	// File sementara di tmp (mis. spill) juga wajib terenkripsi bila ada.
	tmpNames, err := listDir(fs, "tmp")
	if err != nil {
		return rep, err
	}
	for _, n := range tmpNames {
		path := "tmp/" + n
		enc, ok, herr := headerEncrypted(fs, path, 0)
		if herr != nil {
			return rep, herr
		}
		if !enc || !ok {
			addPlain(path)
		}
	}
	sort.Strings(rep.Plaintext)
	return rep, nil
}

// VerifyOptions parameter verifikasi integritas/enkripsi database.
type VerifyOptions struct {
	// Keyring diperlukan untuk file terenkripsi.
	Keyring *crypto.Keyring
	// RequireEncryption menolak file data plaintext dan mewajibkan tag
	// AEAD valid pada semua file.
	RequireEncryption bool
}

// VerifyReport ringkasan hasil verifikasi.
type VerifyReport struct {
	Manifest          string
	ManifestEncrypted bool
	WALSegments       int
	SSTFiles          int
	BlobFiles         int
}

// Verify memeriksa database secara read-only: manifest (replay penuh),
// semua segmen WAL, seluruh file SST dan blob di disk (termasuk yang tidak
// dirujuk manifest), SHA-384 file SST terhadap manifest, serta tag AEAD
// setiap blok/record bila terenkripsi.
func Verify(fs vfs.FS, opts VerifyOptions) (*VerifyReport, error) {
	hdrRep, err := InspectEncryption(fs)
	if err != nil {
		return nil, err
	}
	if opts.RequireEncryption {
		if len(hdrRep.Plaintext) > 0 {
			return nil, errs.New("IC7002",
				"file data plaintext terdeteksi pada mode wajib-enkripsi: "+strings.Join(hdrRep.Plaintext, ", "), nil)
		}
		if opts.Keyring == nil && (hdrRep.ManifestName != "" || hdrRep.WALTotal > 0 || hdrRep.SSTTotal > 0 || hdrRep.BlobTotal > 0) {
			return nil, errs.New("IC7002", "verifikasi enkripsi memerlukan master key/keyring", nil)
		}
	}
	info, err := manifest.Verify(fs, manifest.Options{
		Keyring:        opts.Keyring,
		AllowPlaintext: !opts.RequireEncryption,
	})
	if err != nil {
		return nil, err
	}
	if opts.RequireEncryption && info.Name != "" && !info.Encrypted {
		return nil, errs.New("IC7002", "manifest plaintext ditolak: "+info.Name, nil)
	}
	rep := &VerifyReport{
		Manifest:          info.Name,
		ManifestEncrypted: info.Encrypted,
	}

	// WAL: validasi header + seluruh record/tag AEAD.
	walNames, err := listDir(fs, "wal")
	if err != nil {
		return nil, err
	}
	var segs []string
	for _, n := range walNames {
		if strings.HasSuffix(n, ".wal") {
			segs = append(segs, n)
		}
	}
	rep.WALSegments = len(segs)
	if len(segs) > 0 {
		if _, err := wal.OpenReaderWithOptions("", fs, wal.ReaderOptions{
			Keyring:           opts.Keyring,
			DBUUID:            info.DBUUID,
			RequireEncryption: opts.RequireEncryption,
			RejectTorn:        true,
		}).Recover(); err != nil {
			return nil, err
		}
	}

	// SST: indeks metadata manifest untuk verifikasi ukuran + SHA-384.
	metaByID := map[uint64]manifest.FileMeta{}
	for _, files := range info.Version.Files {
		for _, f := range files {
			metaByID[f.FileID] = f
		}
	}
	sstNames, err := listDir(fs, "sst")
	if err != nil {
		return nil, err
	}
	seenSST := map[uint64]bool{}
	for _, n := range sstNames {
		if !strings.HasSuffix(n, ".sst") {
			continue
		}
		path := "sst/" + n
		enc, ok, herr := headerEncrypted(fs, path, crypto.FileTypeSST)
		if herr != nil {
			return nil, herr
		}
		if opts.RequireEncryption && (!ok || !enc) {
			return nil, errs.New("IC7002", "SST plaintext ditolak: "+path, nil)
		}
		r, err := sstable.OpenReader(fs, path, opts.Keyring)
		if err != nil {
			return nil, err
		}
		if opts.RequireEncryption && !r.Encrypted() {
			_ = r.Close()
			return nil, errs.New("IC7002", "SST plaintext ditolak: "+path, nil)
		}
		it, ierr := r.Iter()
		if ierr != nil {
			_ = r.Close()
			return nil, ierr
		}
		var entries uint64
		for it.Valid() {
			key := it.Key()
			if len(key) < 9 {
				it.Close()
				_ = r.Close()
				return nil, errs.New("IC1001", "kunci internal SST tidak sah: "+path, nil)
			}
			kind := key[len(key)-1]
			if kind < sstable.KindValue || kind > sstable.KindBlobPtr {
				it.Close()
				_ = r.Close()
				return nil, errs.New("IC1001", "kind kunci internal SST tidak sah: "+path, nil)
			}
			entries++
			it.Next()
		}
		iterErr := it.Err()
		it.Close()
		if iterErr != nil {
			_ = r.Close()
			return nil, iterErr
		}
		if want := r.Entries(); want != 0 && want != entries {
			_ = r.Close()
			return nil, errs.New("IC1001", fmt.Sprintf("jumlah entri SST %s=%d, properties=%d", path, entries, want), nil)
		}
		_ = r.Close()
		id, perr := parseFileID(n, ".sst")
		if perr == nil {
			seenSST[id] = true
			if meta, ok := metaByID[id]; ok {
				st, serr := fs.Stat(path)
				if serr != nil {
					return nil, serr
				}
				if st.Size != meta.Size {
					return nil, errs.New("IC1001", fmt.Sprintf("ukuran SST %s=%d, manifest=%d", path, st.Size, meta.Size), nil)
				}
				sum, herr := sha384File(fs, path)
				if herr != nil {
					return nil, herr
				}
				if sum != meta.SHA384 {
					return nil, errs.New("IC1001", "SHA-384 SST tidak cocok manifest: "+path, nil)
				}
			}
		}
		rep.SSTFiles++
	}
	for id := range metaByID {
		if !seenSST[id] {
			return nil, errs.New("IC1001", fmt.Sprintf("file SST manifest %d tidak ada di disk", id), nil)
		}
	}

	// Blob: validasi header + seluruh record/tag AEAD + ukuran manifest.
	blobNames, err := listDir(fs, "blob")
	if err != nil {
		return nil, err
	}
	seenBlob := map[uint64]bool{}
	for _, n := range blobNames {
		if !strings.HasSuffix(n, ".blob") {
			continue
		}
		path := "blob/" + n
		enc, ok, herr := headerEncrypted(fs, path, crypto.FileTypeBlob)
		if herr != nil {
			return nil, herr
		}
		if opts.RequireEncryption && (!ok || !enc) {
			return nil, errs.New("IC7002", "blob plaintext ditolak: "+path, nil)
		}
		r, err := blob.OpenReader(fs, path, opts.Keyring)
		if err != nil {
			return nil, err
		}
		if opts.RequireEncryption && !r.Encrypted() {
			_ = r.Close()
			return nil, errs.New("IC7002", "blob plaintext ditolak: "+path, nil)
		}
		if _, err := r.VerifyAll(); err != nil {
			_ = r.Close()
			return nil, err
		}
		id, perr := parseFileID(n, ".blob")
		if perr == nil {
			seenBlob[id] = true
			if meta, ok := info.Version.Blobs[id]; ok && r.Size() != meta.Size {
				_ = r.Close()
				return nil, errs.New("IC1001", fmt.Sprintf("ukuran blob %s=%d, manifest=%d", path, r.Size(), meta.Size), nil)
			}
		}
		_ = r.Close()
		rep.BlobFiles++
	}
	for id := range info.Version.Blobs {
		if !seenBlob[id] {
			return nil, errs.New("IC1001", fmt.Sprintf("file blob manifest %d tidak ada di disk", id), nil)
		}
	}
	return rep, nil
}

func listDir(fs vfs.FS, dir string) ([]string, error) {
	names, err := fs.List(dir)
	if err != nil {
		if errors.Is(err, vfs.ErrNotExist) {
			return nil, nil
		}
		return nil, errs.Wrap(err, "IC1004", "list "+dir)
	}
	return names, nil
}

func readCurrentName(fs vfs.FS) (string, error) {
	f, err := fs.Open("CURRENT")
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if st.Size > 4096 {
		return "", errs.New("IC1003", "CURRENT terlalu besar", nil)
	}
	buf := make([]byte, st.Size)
	if _, err := f.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	name := strings.TrimSpace(string(buf))
	if name == "" {
		return "", errs.New("IC1003", "CURRENT kosong", nil)
	}
	return name, nil
}

// headerEncrypted membaca header umum 64 byte file data. expectType 0 =
// abaikan pemeriksaan tipe. ok=false berarti file tidak berheader ICDB
// (mis. WAL plaintext legacy).
func headerEncrypted(fs vfs.FS, name string, expectType byte) (encrypted, ok bool, err error) {
	f, err := fs.Open(name)
	if err != nil {
		if errors.Is(err, vfs.ErrNotExist) {
			return false, false, nil
		}
		return false, false, errs.Wrap(err, "IC1004", "buka "+name)
	}
	defer func() { _ = f.Close() }()
	var raw [crypto.HeaderSize]byte
	n, rerr := f.ReadAt(raw[:], 0)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return false, false, errs.Wrap(rerr, "IC1004", "baca header "+name)
	}
	if n < 4 || string(raw[:4]) != "ICDB" {
		return false, false, nil
	}
	if n < crypto.HeaderSize {
		return false, false, errs.New("IC1001", "header file terpendek 64 byte: "+name, nil)
	}
	fh, err := crypto.ParseHeader(raw[:], "IC1001")
	if err != nil {
		return false, false, err
	}
	if expectType != 0 && fh.FileType != expectType {
		return false, false, errs.New("IC1001", fmt.Sprintf("file_type %d tidak cocok untuk %s", fh.FileType, name), nil)
	}
	return fh.Encrypted(), true, nil
}

func parseFileID(name, suffix string) (uint64, error) {
	if !strings.HasSuffix(name, suffix) {
		return 0, errs.New("IC1001", "suffix file tidak dikenal", nil)
	}
	id, err := strconv.ParseUint(strings.TrimSuffix(name, suffix), 10, 64)
	if err != nil {
		return 0, errs.New("IC1001", "nama file tidak valid: "+name, nil)
	}
	return id, nil
}

func sha384File(fs vfs.FS, name string) ([48]byte, error) {
	var out [48]byte
	f, err := fs.Open(name)
	if err != nil {
		return out, errs.Wrap(err, "IC1001", "buka "+name+" untuk hash")
	}
	defer func() { _ = f.Close() }()
	h := sha512.New384()
	buf := make([]byte, 64<<10)
	for off := int64(0); ; off += int64(len(buf)) {
		n, err := f.ReadAt(buf, off)
		if n > 0 {
			if _, werr := h.Write(buf[:n]); werr != nil {
				return out, errs.Wrap(werr, "IC1001", "hash "+name)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return out, errs.Wrap(err, "IC1001", "baca "+name+" untuk hash")
		}
	}
	copy(out[:], h.Sum(nil))
	return out, nil
}
