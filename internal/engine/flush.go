package engine

import (
	"bytes"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"io"

	"github.com/Olyssara/IcoriaDB/internal/blob"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/memtable"
	"github.com/Olyssara/IcoriaDB/internal/sstable"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// FlushOptions parameter penuangan satu memtable menjadi SSTable L0.
type FlushOptions struct {
	// DBUUID identitas database untuk header file SST.
	DBUUID [16]byte
	// HLC created_hlc header file.
	HLC uint64
	// Rnd nonce_prefix header (deterministik pada simulasi); nil = default.
	Rnd env.Rand
	// BitsPerKey bloom filter (0 = default 10, negatif = tanpa filter).
	BitsPerKey int
	// Compression jenis kompresi data block SST.
	Compression byte
	// WALNumber segmen WAL tertua yang masih diperlukan setelah flush
	// ini (dicatat ke edit; penghapusan segmen diputuskan pemanggil).
	WALNumber uint64
	// LastSeq seq commit tertulis memtable ini (dicatat ke edit).
	LastSeq uint64
	// Keyring mengenkripsi output SST dan blob bila aktif.
	Keyring *crypto.Keyring
	// BlobThresholdBytes > 0 memisahkan nilai dengan len >= ambang ke blob log.
	BlobThresholdBytes int
	writeLimiter       *flushWriteLimiter
}

type flushLimitedFS struct {
	vfs.FS
	limiter *flushWriteLimiter
}

func (fs flushLimitedFS) Create(name string) (vfs.File, error) {
	f, err := fs.FS.Create(name)
	if err != nil {
		return nil, err
	}
	return flushLimitedFile{File: f, limiter: fs.limiter}, nil
}

type flushLimitedFile struct {
	vfs.File
	limiter *flushWriteLimiter
}

func (f flushLimitedFile) WriteAt(p []byte, off int64) (int, error) {
	written := 0
	for written < len(p) {
		chunk := len(p) - written
		if int64(chunk) > f.limiter.maxWriteChunk {
			chunk = int(f.limiter.maxWriteChunk)
		}
		if err := f.limiter.wait(int64(chunk)); err != nil {
			return written, err
		}
		n, err := f.File.WriteAt(p[written:written+chunk], off+int64(written))
		written += n
		if err != nil {
			return written, err
		}
		if n != chunk {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

// FlushSSTable menuang memtable yang sudah beku menjadi satu SSTable L0
// dan memasangnya ke version set secara atomik (satu edit manifest:
// NEW_FILE + NEXT_FILE_NUMBER + LOG_NUMBER + LAST_SEQUENCE).
//
// Pemanggil menjamin tidak ada tulis baru ke mt (memtable immutable).
// Memtable kosong = no-op tanpa edit. Entri dipetakan ke kunci internal
// SST: user_key ‖ ^ts (8 byte big-endian) ‖ kind; tombstone (value nil)
// memakai kind 2. smallest/largest di FileMeta memakai user key.
func FlushSSTable(mt *memtable.Memtable, vs *VersionSet, opts FlushOptions) (*manifest.FileMeta, error) {
	if mt.Empty() {
		return nil, nil // no-op: tidak ada file, tidak ada edit
	}
	if opts.BlobThresholdBytes < 0 {
		return nil, errs.New("IC2004", "BlobThresholdBytes negatif", nil)
	}
	id := vs.ReserveFileID()
	name := sstName(id)
	sink := newBlobSink(vs.fs, vs, blob.Options{
		DBUUID: opts.DBUUID, HLC: opts.HLC, Rnd: opts.Rnd, Keyring: opts.Keyring,
	})

	meta, err := writeSST(mt, vs, name, id, opts, sink)
	if err != nil {
		// bersihkan file sebagian agar tidak jadi yatim
		_ = vs.fs.Remove(name)
		vs.UnreserveFileID(id)
		sink.Abort()
		return nil, err
	}
	if meta == nil { // tak terjangkau bila kontrak immutable dipatuhi
		sink.Abort()
		return nil, nil
	}
	blobMeta, used, err := sink.Finish()
	if err != nil {
		_ = vs.fs.Remove(name)
		vs.UnreserveFileID(id)
		sink.Abort()
		return nil, err
	}
	edit := &manifest.Edit{NewFiles: []manifest.FileMeta{*meta},
		NextFileNum: vs.LastFileNum() + 1,
		LogNumber:   opts.WALNumber,
		LastSeq:     opts.LastSeq,
	}
	if used {
		edit.NewBlobs = []manifest.BlobMeta{blobMeta}
	}

	err = vs.Append(edit)
	if err != nil {
		// Edit gagal sebelum mungkin tertulis = versi lama tetap current;
		// buang SST/blob agar tidak yatim. Bila kegagalan ambigu (fsync/rotasi
		// manifest setelah record ditulis), SST/blob wajib dipertahankan karena
		// reopen bisa saja melihat edit yang merujuknya; bila edit tidak
		// tersimpan, sweep saat Open yang membersihkannya.
		if !errors.Is(err, manifest.ErrAppendAmbiguous) {
			_ = vs.fs.Remove(name)
			vs.UnreserveFileID(id)
			sink.Abort()
		}
		return nil, err
	}
	vs.UnreserveFileID(id)
	sink.Commit()
	return meta, nil
}

// writeSST menulis isi memtable ke file SST dan menghitung metadata.
func writeSST(mt *memtable.Memtable, vs *VersionSet, name string, id uint64, opts FlushOptions, sink *blobSink) (*manifest.FileMeta, error) {
	fs := vs.fs
	if opts.writeLimiter != nil {
		fs = flushLimitedFS{FS: fs, limiter: opts.writeLimiter}
	}
	b, err := sstable.OpenBuilder(fs, name, sstable.Options{
		BlockSize:   4096,
		FileID:      id,
		DBUUID:      opts.DBUUID,
		HLC:         opts.HLC,
		Rnd:         opts.Rnd,
		BitsPerKey:  opts.BitsPerKey,
		Compression: opts.Compression,
		Keyring:     opts.Keyring,
	})
	if err != nil {
		return nil, err
	}

	meta := &manifest.FileMeta{
		Level:  0,
		FileID: id,
	}
	first := true
	var lastKey []byte
	for it := mt.Iter(); it.Valid(); it.Next() {
		trailer := it.Trailer()
		ts := ^trailer // trailer = ^commit_ts (DATA_ENCODING §1)
		kind := byte(sstable.KindValue)
		value := it.Value()
		userKey := it.Key()
		latestForKey := lastKey == nil || !bytes.Equal(userKey, lastKey)
		if value == nil {
			kind = sstable.KindTombstone
		} else if opts.BlobThresholdBytes > 0 && len(value) >= opts.BlobThresholdBytes {
			ptr, err := sink.Append(userKey, value, latestForKey)
			if err != nil {
				b.Abort(fs, name)
				return nil, err
			}
			kind = sstable.KindBlobPtr
			value = ptr
		}
		lastKey = append(lastKey[:0], userKey...)
		key := append(userKey, 0, 0, 0, 0, 0, 0, 0, 0, 0)
		binary.BigEndian.PutUint64(key[len(key)-9:len(key)-1], trailer)
		key[len(key)-1] = kind
		if err := b.Add(key, value); err != nil {
			b.Abort(fs, name)
			return nil, err
		}
		if first {
			meta.MinTS, meta.MaxTS = ts, ts
			meta.Smallest = append([]byte(nil), userKey...)
			first = false
		} else {
			if ts < meta.MinTS {
				meta.MinTS = ts
			}
			if ts > meta.MaxTS {
				meta.MaxTS = ts
			}
		}
		meta.Largest = append(meta.Largest[:0], userKey...)
	}
	if first {
		b.Abort(fs, name)
		return nil, nil // memtable kosong: pemanggil melewati edit
	}

	size, err := b.Finish()
	if err != nil {
		b.Abort(fs, name)
		return nil, err
	}
	meta.Size = int64(size)
	meta.SHA384, err = hashFile(vs.fs, name)
	if err != nil {
		_ = vs.fs.Remove(name)
		return nil, err
	}
	return meta, nil
}

// hashFile SHA-384 seluruh isi file (file immutable pasca-Finish).
func hashFile(fs vfs.FS, name string) ([48]byte, error) {
	var out [48]byte
	f, err := fs.Open(name)
	if err != nil {
		return out, errs.Wrap(err, "IC1003", "buka "+name+" untuk hash")
	}
	defer func() { _ = f.Close() }()
	h := sha512.New384()
	buf := make([]byte, 64<<10)
	for off := int64(0); ; off += int64(len(buf)) {
		n, err := f.ReadAt(buf, off)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if err != nil {
			break // EOF = selesai
		}
	}
	copy(out[:], h.Sum(nil))
	return out, nil
}
