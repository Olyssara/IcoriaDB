// Framing record fisik (blok 32 KB, ON_DISK_FORMAT §4) yang dipakai
// bersama oleh WAL dan manifest: writer memecah record logis menjadi
// record fisik FULL/FIRST/MIDDLE/LAST yang tidak pernah melintasi batas
// blok, reader menyusunnya kembali dengan kebijakan ekor-rusak =
// crash biasa (berhenti) dan korupsi-tengah = error fatal.
package wal

import (
	"errors"
	"fmt"
	"io"

	"github.com/Olyssara/IcoriaDB/internal/crc32c"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// Crypt parameter enkripsi framing record (suite 1 AES-256-GCM):
// nonce = prefix‖uint32(offset record di file), AAD = header‖file_id‖offset.
// Offset record selalu unik karena file hanya ditambah (append-only), jadi
// counter tidak pernah berulang selama offset < 4 GiB.
type Crypt struct {
	Header [crypto.HeaderSize]byte
	FileID uint64
	Prefix uint64
	DEK    crypto.DEK
}

// RecordWriter menulis record logis ke satu file dengan framing blok
// 32 KB. Bukan concurrency-safe: satu pemilik (pemanggil yang
// menyediakan serialisasi).
type RecordWriter struct {
	f        vfs.File
	fileOff  int64 // offset tulis berikutnya (ukuran logis file)
	blockOff int   // offset dalam blok saat ini
	crypt    *Crypt
}

// NewRecordWriter memulai writer pada posisi 0 file (file baru).
func NewRecordWriter(f vfs.File) *RecordWriter { return NewRecordWriterAt(f, 0) }

// NewRecordWriterAt memulai writer pada offset tertentu — dipakai file
// yang diawali header umum 64 byte (manifest).
func NewRecordWriterAt(f vfs.File, off int64) *RecordWriter {
	return &RecordWriter{f: f, fileOff: off}
}

// EnableEncryption mengaktifkan enkripsi payload record fisik.
func (w *RecordWriter) EnableEncryption(c Crypt) {
	cp := c
	w.crypt = &cp
}

// ClearEncryption menghapus material kunci writer.
func (w *RecordWriter) ClearEncryption() {
	if w.crypt != nil {
		w.crypt.DEK.Zero()
		w.crypt = nil
	}
}

func (w *RecordWriter) tagOverhead() int {
	if w.crypt != nil {
		return 16 // tag GCM
	}
	return 0
}

// Offset posisi tulis berikutnya.
func (w *RecordWriter) Offset() int64 { return w.fileOff }

// Append menulis satu record logis. payload kosong = no-op.
func (w *RecordWriter) Append(payload []byte) error {
	continuing := false // record logis ini mulai di blok sebelumnya?
	for len(payload) > 0 {
		over := w.tagOverhead()
		minRecord := HeaderSize + over + 1 // header + minimal 1 byte payload + tag
		room := BlockSize - w.blockOff
		if room < minRecord {
			if w.blockOff > 0 && room >= HeaderSize+over {
				// isi sisa blok dengan PADDING (tanpa data pengguna)
				if err := w.writePadding(); err != nil {
					return err
				}
				continue
			}
			// celah terlalu kecil untuk header+tag: lewati ke blok berikutnya
			// (byte dibiarkan nol, reader memperlakukannya sebagai gap)
			w.fileOff += int64(room)
			w.blockOff = 0
			continue
		}
		chunk := BlockSize - w.blockOff - HeaderSize - over
		if chunk > len(payload) {
			chunk = len(payload)
		}
		last := chunk == len(payload)

		var typ byte
		switch {
		case continuing && last:
			typ = recLast
		case continuing:
			typ = recMiddle
		case last:
			typ = recFull
		default:
			typ = recFirst
		}
		if err := w.writePhysical(typ, payload[:chunk]); err != nil {
			return err
		}
		payload = payload[chunk:]
		continuing = !last
	}
	return nil
}

// writePhysical menulis satu record fisik pada posisi blok saat ini.
func (w *RecordWriter) writePhysical(typ byte, payload []byte) error {
	if w.crypt != nil {
		off := uint64(w.fileOff)
		if off >= 1<<32 || uint64(len(payload))+16 > (1<<32)-off {
			return errs.New("IC1004", "file terenkripsi melewati 4 GiB", nil)
		}
		ct, err := crypto.Encrypt(&w.crypt.DEK, w.crypt.Prefix, uint32(off),
			crypto.AAD(w.crypt.Header[:], w.crypt.FileID, off, 0), payload)
		if err != nil {
			return errs.Wrap(err, "IC7001", "enkripsi record")
		}
		payload = ct
	}
	hdr := make([]byte, HeaderSize)
	binaryLE16Put(hdr[4:], uint16(len(payload)))
	hdr[6] = typ
	// CRC atas length‖type‖payload (tanpa kolom crc itu sendiri)
	crc := crc32c.Checksum(hdr[4:])
	crc = crc32c.Sum(crc, payload)
	binaryLE32Put(hdr, crc)

	buf := make([]byte, 0, HeaderSize+len(payload))
	buf = append(buf, hdr...)
	buf = append(buf, payload...)
	if _, err := w.f.WriteAt(buf, w.fileOff); err != nil {
		return errs.Wrap(err, "IC1004", "menulis record")
	}
	w.fileOff += int64(len(buf))
	w.blockOff += len(buf)
	if w.blockOff == BlockSize {
		w.blockOff = 0 // blok berikutnya dimulai di offset kelipatan 32 KB
	}
	return nil
}

// writePadding mengisi sisa blok dengan record PADDING agar blok tidak
// diakhiri celah yang tidak bisa diuraikan.
func (w *RecordWriter) writePadding() error {
	room := BlockSize - w.blockOff
	over := w.tagOverhead()
	if room < HeaderSize+over {
		w.fileOff += int64(room)
		w.blockOff = 0
		return nil
	}
	payload := make([]byte, room-HeaderSize-over)
	return w.writePhysical(recPadding, payload)
}

// RecordReader membaca kembali record logis dari satu file ber-framing
// blok 32 KB. Kebijakan ekor (ON_DISK_FORMAT §4): area belum ditulis,
// record terpotong, atau CRC salah disusul nol = crash biasa → berhenti
// (Torn=true); CRC salah disusul data non-nol = korupsi tengah → error
// IC1001, tidak pernah dipotong diam-diam.
type RecordReader struct {
	f          vfs.File
	path       string
	block      []byte // blok saat ini (dipotong sepanjang yang terbaca)
	blockStart int64  // offset absolut awal blok saat ini
	off        int    // kursor di dalam blok
	inFrag     bool   // sedang mengumpulkan FIRST..LAST
	frag       []byte // akumulasi payload terfragmentasi
	started    bool   // blok pertama sudah dimuat
	crypt      *Crypt

	// Torn berarti pembacaan berhenti di ekor rusak (crash biasa).
	Torn bool
	// TornBytes jumlah byte ekor file yang terkotori (untuk dipotong
	// pemanggil; 0 berarti tidak ada yang perlu dipotong).
	TornBytes int
}

// NewRecordReader membuka pembaca pada file utuh dari posisi 0.
func NewRecordReader(f vfs.File, path string) *RecordReader {
	return NewRecordReaderAt(f, path, 0)
}

// NewRecordReaderAt membuka pembaca dari offset tertentu — dipakai file
// yang diawali header umum 64 byte (manifest): batas blok dihitung dari
// offset awal record, bukan awal file.
func NewRecordReaderAt(f vfs.File, path string, off int64) *RecordReader {
	return &RecordReader{
		f:          f,
		path:       path,
		block:      make([]byte, BlockSize),
		blockStart: off,
	}
}

// EnableEncryption mengaktifkan dekripsi payload record fisik.
func (r *RecordReader) EnableEncryption(c Crypt) {
	cp := c
	r.crypt = &cp
}

// ClearEncryption menghapus material kunci pembaca.
func (r *RecordReader) ClearEncryption() {
	if r.crypt != nil {
		r.crypt.DEK.Zero()
		r.crypt = nil
	}
}

// Next mengembalikan payload record logis berikutnya. io.EOF berarti
// logis habis: ekor bersih, atau ekor rusak (cek Torn). Error lain
// (termasuk IC1001) = korupsi tengah yang fatal. Payload hanya sah
// sampai panggilan Next berikutnya — pemanggil harus menyalin data
// yang mau disimpan.
func (r *RecordReader) Next() ([]byte, error) {
	if !r.started {
		r.started = true
		ok, err := r.load()
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, io.EOF
		}
	}
	for {
		for r.off+HeaderSize <= len(r.block) {
			crc := binaryLE32(r.block[r.off:])
			length := int(binaryLE16(r.block[r.off+4:]))
			typ := r.block[r.off+6]

			if crc == 0 && length == 0 && typ == 0 {
				// Area belum pernah ditulis. Bila sisa blok penuh nol dan
				// masih ada blok berikutnya (gap kecil sebelum batas blok
				// pada file terenkripsi), lanjutkan ke blok berikutnya.
				if allZero(r.block[r.off:]) && len(r.block) == BlockSize {
					r.blockStart += BlockSize
					ok, err := r.load()
					if err != nil {
						return nil, err
					}
					if !ok {
						if r.inFrag {
							r.Torn = true
						}
						return nil, io.EOF
					}
					continue
				}
				// area belum pernah ditulis: ekor logis file
				if r.inFrag {
					r.Torn = true // fragmentasi tak pernah selesai
				}
				return nil, io.EOF
			}
			if length > MaxPayloadInBlock || r.off+HeaderSize+length > BlockSize ||
				r.off+HeaderSize+length > len(r.block) {
				// header tak masuk akal / payload melewati batas: ekor
				// terkotori bila disusul nol sampai EOF, korupsi bila ada
				// data sesudahnya
				if r.zerosToEOF(r.off + HeaderSize + length) {
					r.noteTorn(len(r.block) - r.off)
					return nil, io.EOF
				}
				return nil, r.corrupt("header record tak masuk akal")
			}
			payload := r.block[r.off+HeaderSize : r.off+HeaderSize+length]
			want := crc32c.Checksum(r.block[r.off+4 : r.off+HeaderSize+length])
			if crc != want {
				// CRC salah: disusul nol sampai EOF = ekor crash biasa;
				// ada data sesudahnya = korupsi tengah, jangan dipotong
				// diam-diam. Pemeriksaan file-luas (bukan per blok) karena
				// record terfragmentasi bisa mengisi blok sampai penuh.
				if r.zerosToEOF(r.off + HeaderSize + length) {
					r.noteTorn(len(r.block) - r.off)
					return nil, io.EOF
				}
				if r.crypt != nil {
					return nil, errs.New("IC7001",
						fmt.Sprintf("verifikasi AEAD/CRC record WAL gagal %s offset %d", r.path, r.blockStart+int64(r.off)), nil)
				}
				return nil, r.corrupt("CRC record tidak cocok")
			}
			if r.crypt != nil {
				off := uint64(r.blockStart + int64(r.off))
				if off >= 1<<32 {
					return nil, errs.New("IC7001", "offset record melewati batas nonce", nil)
				}
				plain, derr := crypto.Decrypt(&r.crypt.DEK, r.crypt.Prefix, uint32(off),
					crypto.AAD(r.crypt.Header[:], r.crypt.FileID, off, 0), payload)
				if derr != nil {
					return nil, derr
				}
				payload = plain
			}

			switch typ {
			case recFull:
				if r.inFrag {
					return nil, r.corrupt("FULL menimpa fragmentasi")
				}
				r.off += HeaderSize + length
				return payload, nil
			case recFirst:
				if r.inFrag {
					return nil, r.corrupt("FIRST menimpa fragmentasi")
				}
				r.inFrag = true
				r.frag = append(r.frag[:0], payload...)
				r.off += HeaderSize + length
			case recMiddle:
				if !r.inFrag {
					return nil, r.corrupt("MIDDLE tanpa FIRST")
				}
				r.frag = append(r.frag, payload...)
				r.off += HeaderSize + length
			case recLast:
				if !r.inFrag {
					return nil, r.corrupt("LAST tanpa FIRST")
				}
				r.frag = append(r.frag, payload...)
				r.off += HeaderSize + length
				r.inFrag = false
				return r.frag, nil
			case recPadding:
				// pengisi sisa blok; off maju natural ke batas blok
				r.off += HeaderSize + length
			default:
				return nil, r.corrupt(fmt.Sprintf("tipe record %d tidak dikenal", typ))
			}
		}
		// sisa blok < HeaderSize
		if rest := r.block[r.off:]; len(rest) > 0 && !allZero(rest) {
			// byte nyasar bukan nol: ekor terkotori bila disusul nol
			// sampai EOF, korupsi bila ada data sesudahnya
			if r.zerosToEOF(len(r.block)) {
				r.noteTorn(len(rest))
				return nil, io.EOF
			}
			return nil, r.corrupt("byte nyasar di tengah record")
		}
		// celah nol (writer melewati ruang < header): bukan kerusakan
		r.blockStart += BlockSize
		ok, err := r.load()
		if err != nil {
			return nil, err
		}
		if !ok {
			if r.inFrag {
				r.Torn = true // fragmentasi tak pernah selesai
			}
			return nil, io.EOF
		}
	}
}

// load membaca blok berikutnya dari file; false berarti file habis.
func (r *RecordReader) load() (bool, error) {
	n, err := r.f.ReadAt(r.block, r.blockStart)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, errs.Wrap(err, "IC1001", "baca "+r.path)
	}
	if n == 0 {
		return false, nil
	}
	r.block = r.block[:n]
	r.off = 0
	return true, nil
}

func (r *RecordReader) noteTorn(n int) { r.Torn = true; r.TornBytes += n }

// zerosToEOF melaporkan apakah seluruh byte dari posisi blok `pos` sampai
// akhir file bernilai nol — tanda ekor crash biasa (record terakhir
// tertulis sebagian, sisanya tak pernah disentuh). Pemeriksaan berlanjut
// ke blok-blok berikutnya karena record terfragmentasi bisa berakhir
// tepat di batas blok. Kegagalan I/O = bukan ekor (jangan potong diam-diam).
func (r *RecordReader) zerosToEOF(pos int) bool {
	if pos < len(r.block) && !allZero(r.block[pos:]) {
		return false
	}
	buf := make([]byte, BlockSize)
	for off := r.blockStart + BlockSize; ; off += BlockSize {
		n, err := r.f.ReadAt(buf, off)
		if n > 0 && !allZero(buf[:n]) {
			return false
		}
		if err != nil {
			return errors.Is(err, io.EOF)
		}
	}
}

func (r *RecordReader) corrupt(msg string) error {
	return errs.New("IC1001",
		fmt.Sprintf("%s %s offset %d", msg, r.path, r.blockStart+int64(r.off)), nil)
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func binaryLE16Put(dst []byte, v uint16) {
	dst[0] = byte(v)
	dst[1] = byte(v >> 8)
}

func binaryLE32Put(dst []byte, v uint32) {
	dst[0] = byte(v)
	dst[1] = byte(v >> 8)
	dst[2] = byte(v >> 16)
	dst[3] = byte(v >> 24)
}

func binaryLE16(b []byte) uint16 {
	return uint16(b[0]) | uint16(b[1])<<8
}

func binaryLE32(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}
