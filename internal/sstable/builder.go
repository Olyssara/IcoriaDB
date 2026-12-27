package sstable

import (
	"encoding/binary"
	"errors"
	"io"

	"github.com/Olyssara/IcoriaDB/internal/crc32c"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// headerPad offset data pertama: header + wrapped_dek dipad ke 4 KB
// (ON_DISK_FORMAT §3 "padding ke 4 KB").
const headerPad = 4096

// Options pembangunan file SST.
type Options struct {
	// BlockSize target ukuran payload data block (default 4 KB).
	BlockSize int
	// FileID identifier unik file (dari VersionSet).
	FileID uint64
	// DBUUID 16 byte identitas database (dicocokkan saat buka).
	DBUUID [16]byte
	// HLC created_hlc untuk header.
	HLC uint64
	// Rnd untuk nonce_prefix (deterministik pada simulasi); nil = default.
	Rnd env.Rand
	// BitsPerKey bloom filter; 0 = default 10, negatif = tanpa filter.
	BitsPerKey int
	// Keyring tidak nil = file terenkripsi (suite 1, DEK acak terbungkus).
	Keyring *crypto.Keyring
	// Compression jenis kompresi data block (default CompressionNone;
	// CompressionZSTD mengompresi sebelum enkripsi).
	Compression byte
}

// Builder menulis satu file SST dari entri terurut (internal key naik
// ketat). Satu pemilik; sekuens: Add()* → Finish/Abort.
//
// Internal key format: user_key ‖ ts_inv(8, big-endian) ‖ kind(1)
// dengan ts_inv = ^commit_ts — versi terbaru terurut pertama pada user
// key yang sama.
type Builder struct {
	f    vfs.File
	opts Options

	// enkripsi
	enc     bool
	dek     crypto.DEK
	pfx     uint64
	wrapped []byte
	hdr     [headerSize]byte

	data     blockBuilder
	index    blockBuilder
	lastKey  []byte // kunci internal terakhir (lintas blok)
	blockOff uint64 // offset file blok data saat ini
	fileOff  uint64 // offset tulis berikutnya
	entries  int
	filter   *FilterBuilder

	finished bool
	failed   bool // gagal setelah nonce/offset dipakai; hanya Abort yang aman
}

// OpenBuilder membuat file SST baru (nama diberikan pemanggil, biasanya
// sst/NNNNNN.sst) dan menulis header 64 byte.
func OpenBuilder(fs vfs.FS, name string, opts Options) (*Builder, error) {
	if opts.Keyring != nil && opts.Rnd == nil {
		var err error
		opts.Rnd, err = env.NewCryptoRand()
		if err != nil {
			return nil, errs.Wrap(err, "IC7002", "buat sumber acak enkripsi")
		}
	}
	if opts.BlockSize <= 0 {
		opts.BlockSize = 4096
	}
	if opts.BitsPerKey == 0 {
		opts.BitsPerKey = defaultBitsPerKey
	}
	if !validCompression(opts.Compression) {
		return nil, errs.New("IC1001", "kompresi tidak dikenal", nil)
	}
	if err := fs.MkdirAll(parentDir(name)); err != nil {
		return nil, errs.Wrap(err, "IC1001", "mkdir sst")
	}
	f, err := fs.Create(name)
	if err != nil {
		return nil, errs.Wrap(err, "IC1001", "buat file sst")
	}
	b := &Builder{f: f, opts: opts}
	b.data.internalKeys, b.index.internalKeys = true, true
	if opts.BitsPerKey > 0 {
		b.filter = NewFilterBuilder(opts.BitsPerKey)
	}
	if opts.Keyring != nil {
		if err := b.initCrypto(); err != nil {
			_ = f.Close()
			b.dek.Zero()
			_ = fs.Remove(name)
			if errs.Is(err, "IC1004") {
				return nil, err
			}
			return nil, errs.Wrap(err, "IC7002", "inisialisasi enkripsi sst")
		}
	}
	hdr := b.buildHeader()
	// Format plaintext v1 tetap mulai di offset 64. File terenkripsi
	// menulis header+wrapped DEK dipad sampai 4 KB sebelum blok pertama.
	b.hdr = hdr
	buf := make([]byte, headerSize)
	copy(buf, hdr[:])
	if b.enc {
		buf = make([]byte, headerPad)
		copy(buf, hdr[:])
		copy(buf[headerSize:], b.wrapped)
	}
	if _, err := f.WriteAt(buf, 0); err != nil {
		_ = f.Close()
		b.dek.Zero()
		_ = fs.Remove(name)
		return nil, errs.Wrap(err, "IC1001", "tulis header sst")
	}
	b.fileOff = uint64(len(buf))
	b.blockOff = b.fileOff
	return b, nil
}

// initCrypto menyiapkan DEK acak + blob terbungkus + nonce_prefix.
// Harus dipanggil sebelum buildHeader.
func (b *Builder) initCrypto() error {
	pfx, err := crypto.NewNoncePrefix(b.opts.Rnd)
	if err != nil {
		return err
	}
	b.pfx = pfx
	dek, err := crypto.NewDEK(b.opts.Rnd)
	if err != nil {
		return err
	}
	blob, err := b.opts.Keyring.WrapDEK(&dek, b.opts.FileID)
	if err != nil {
		dek.Zero()
		return err
	}
	b.enc, b.dek, b.wrapped = true, dek, blob
	return nil
}

func parentDir(name string) string {
	for i := len(name) - 1; i >= 0; i-- {
		if name[i] == '/' {
			return name[:i]
		}
	}
	return "."
}

// buildHeader menyusun 64 byte header umum (ON_DISK_FORMAT §3).
func (b *Builder) buildHeader() [headerSize]byte {
	var h [headerSize]byte
	copy(h[0:4], magicHeader)
	h[4] = FileTypeSST
	binary.LittleEndian.PutUint16(h[6:8], FormatVersion)
	if b.enc {
		h[5] = 1 // flags bit0 = terenkripsi
		binary.LittleEndian.PutUint16(h[8:10], crypto.SuiteAESGCM)
		binary.LittleEndian.PutUint32(h[12:16], b.opts.Keyring.KekVer())
		binary.LittleEndian.PutUint64(h[32:40], b.pfx)
		binary.LittleEndian.PutUint32(h[40:44], uint32(len(b.wrapped)))
	} else {
		h[5] = 0 // flags
		// suite_id=0, kek_ver=0, nonce_prefix harus nol tanpa enkripsi.
	}
	binary.LittleEndian.PutUint64(h[16:24], b.opts.FileID)
	binary.LittleEndian.PutUint64(h[24:32], b.opts.HLC)
	copy(h[44:60], b.opts.DBUUID[:])
	binary.LittleEndian.PutUint32(h[60:64], crc32c.Checksum(h[:60]))
	b.hdr = h
	return h
}

// seal mengenkripsi payload; compression diikat sebagai AAD;
// nonce = prefix‖off — file IcoriaDB tidak pernah menimpa offset.
func (b *Builder) seal(plain []byte, off uint64) ([]byte, error) {
	if !b.enc {
		return plain, nil
	}
	if off >= 1<<32 || uint64(len(plain))+12 > (1<<32)-off {
		return nil, errs.New("IC1004", "file terenkripsi melewati 4 GiB", nil)
	}
	if len(plain) < blockTrailerSize {
		return nil, errs.New("IC1001", "blok terlalu pendek untuk dienkripsi", nil)
	}
	body := plain[:len(plain)-blockTrailerSize]
	comp := plain[len(plain)-blockTrailerSize]
	sealed, err := crypto.Encrypt(&b.dek, b.pfx, uint32(off), crypto.AAD(b.hdr[:], b.opts.FileID, off, comp), body)
	if err != nil {
		b.failed = true
		if errs.Is(err, "IC1004") {
			return nil, err
		}
		return nil, errs.Wrap(err, "IC7001", "enkripsi blok sst")
	}
	out := make([]byte, 0, len(sealed)+blockTrailerSize)
	out = append(out, sealed[:len(body)]...)
	out = append(out, comp)
	crc := crc32c.Sum(crc32c.Checksum(out[:len(out)-1]), out[len(out)-1:])
	out = append(out, byte(crc), byte(crc>>8), byte(crc>>16), byte(crc>>24))
	out = append(out, sealed[len(body):]...)
	return out, nil
}

// Add menambahkan entri. key adalah kunci internal penuh; harus naik
// ketat menurut compareInternal dibanding semua Add sebelumnya. value nil = tombstone (kind
// sudah tersandikan di key oleh pemanggil; value ditulis apa adanya —
// tombstone ditandai kind byte, value kosong).
func (b *Builder) Add(key, value []byte) error {
	if b.finished {
		return errs.New("IC1001", "builder sudah selesai", nil)
	}
	if b.failed {
		return errs.New("IC1001", "builder gagal; wajib Abort", nil)
	}
	if b.f == nil {
		return errs.New("IC1001", "builder sudah ditutup", nil)
	}
	if len(key) < 9 {
		return errs.New("IC1001", "kunci internal terpendek 9 byte", nil)
	}
	if b.entries > 0 && compareInternal(key, b.lastKey) <= 0 {
		return errs.New("IC1001", "kunci internal tidak naik", nil)
	}
	if err := b.data.add(key, value); err != nil {
		return err
	}
	b.lastKey = append(b.lastKey[:0], key...)
	b.entries++
	if b.filter != nil {
		b.filter.Add(key[:len(key)-9]) // user_key tanpa suffix 9 B
	}
	// flush bila blok mencapai target (perkiraan termasuk tail)
	if b.data.currentEstimate() >= b.opts.BlockSize {
		if err := b.flushDataBlock(); err != nil {
			b.failed = true
			return err
		}
	}
	return nil
}

// currentEstimate ukuran payload + tail restart + trailer.
func (b *blockBuilder) currentEstimate() int {
	return len(b.buf) + 4*(len(b.restarts)+1) + 4 + blockTrailerSize
}

// flushDataBlock menulis blok data aktif + entri index-nya.
func (b *Builder) flushDataBlock() error {
	if b.data.entryCount == 0 {
		return nil
	}
	payload := b.data.finish()
	full, err := appendBlockWith(payload, b.opts.Compression)
	if err != nil {
		b.failed = true
		return err
	}
	full, err = b.seal(full, b.blockOff)
	if err != nil {
		return errs.Wrap(err, "IC7001", "enkripsi blok data sst")
	}
	if _, err := b.f.WriteAt(full, int64(b.blockOff)); err != nil {
		b.failed = true
		return errs.Wrap(err, "IC1001", "tulis blok data")
	}
	// entri index: lastKey blok → handle. Semantik LevelDB: kunci index
	// >= lastKey blok, < firstKey blok berikutnya; Seek mencari entri
	// index pertama dengan kunci >= target.
	var hbuf [20]byte
	n := binary.PutUvarint(hbuf[:], b.blockOff)
	n += binary.PutUvarint(hbuf[n:], uint64(len(full)))
	if err := b.index.add(b.lastKey, hbuf[:n]); err != nil {
		b.failed = true
		return err
	}
	b.fileOff = b.blockOff + uint64(len(full))
	b.blockOff = b.fileOff
	return nil
}

// PropertiesBlock menulis blok properti minimal (kunci terurut).
func (b *Builder) writeProperties() (BlockHandle, error) {
	var p blockBuilder
	var v [8]byte
	binary.PutUvarint(v[:], uint64(b.entries))
	if err := p.add([]byte("icoria.entries"), v[:nVarint(uint64(b.entries))]); err != nil {
		return BlockHandle{}, err
	}
	var v2 [8]byte
	binary.PutUvarint(v2[:], b.fileOff)
	if err := p.add([]byte("icoria.raw_size"), v2[:nVarint(b.fileOff)]); err != nil {
		return BlockHandle{}, err
	}
	payload := p.finish()
	full := appendBlock(payload)
	off := b.fileOff
	var err error
	full, err = b.seal(full, off)
	if err != nil {
		return BlockHandle{}, errs.Wrap(err, "IC7001", "enkripsi properties sst")
	}
	if _, err := b.f.WriteAt(full, int64(off)); err != nil {
		b.failed = true
		return BlockHandle{}, errs.Wrap(err, "IC1001", "tulis properties")
	}
	b.fileOff += uint64(len(full))
	return BlockHandle{Offset: off, Size: uint64(len(full))}, nil
}

func nVarint(v uint64) int {
	n := 1
	for v >= 0x80 {
		v >>= 7
		n++
	}
	return n
}

// Finish menyelesaikan file: blok data terakhir, index, metaindex,
// properties, footer. Mengembalikan ukuran file.
func (b *Builder) Finish() (uint64, error) {
	if b.finished {
		return 0, errs.New("IC1001", "builder sudah selesai", nil)
	}
	if b.failed {
		return 0, errs.New("IC1001", "builder gagal; wajib Abort", nil)
	}
	if err := b.flushDataBlock(); err != nil {
		b.failed = true
		return 0, err
	}
	if b.entries == 0 {
		_ = b.f.Close()
		b.f = nil
		b.dek.Zero()
		return 0, errs.New("IC1001", "sst tanpa entri", nil)
	}
	b.failed = true // finalisasi gagal tidak boleh dicoba ulang pada nonce sama
	defer b.dek.Zero()

	// index block
	indexPayload := b.index.finish()
	indexOff := b.fileOff
	indexFull := appendBlock(indexPayload)
	var err error
	indexFull, err = b.seal(indexFull, indexOff)
	if err != nil {
		b.failed = true
		return 0, errs.Wrap(err, "IC7001", "enkripsi index sst")
	}
	if _, err := b.f.WriteAt(indexFull, int64(indexOff)); err != nil {
		b.failed = true
		return 0, errs.Wrap(err, "IC1001", "tulis index")
	}
	b.fileOff += uint64(len(indexFull))
	indexH := BlockHandle{Offset: indexOff, Size: uint64(len(indexFull))}

	// properties (urutan file: index → properties → filter → metaindex → footer)
	propsH, err := b.writeProperties()
	if err != nil {
		b.failed = true
		return 0, err
	}

	// metaindex: memetakan nama properti → handle (urut naik, wajib)
	var meta blockBuilder
	var hbuf [20]byte
	// filter block: payload bloom atas user key seluruh file
	if b.filter != nil {
		fpayload := b.filter.Finish()
		if fpayload != nil {
			fOff := b.fileOff
			ffull := appendBlock(fpayload)
			ffull, err = b.seal(ffull, fOff)
			if err != nil {
				b.failed = true
				return 0, errs.Wrap(err, "IC7001", "enkripsi filter sst")
			}
			if _, err := b.f.WriteAt(ffull, int64(fOff)); err != nil {
				b.failed = true
				return 0, errs.Wrap(err, "IC1001", "tulis filter")
			}
			b.fileOff += uint64(len(ffull))
			n := binary.PutUvarint(hbuf[:], fOff)
			n += binary.PutUvarint(hbuf[n:], uint64(len(ffull)))
			if err := meta.add([]byte("icoria.filter"), hbuf[:n]); err != nil {
				b.failed = true
				return 0, err
			}
		}
	}
	n := binary.PutUvarint(hbuf[:], propsH.Offset)
	n += binary.PutUvarint(hbuf[n:], propsH.Size)
	if err := meta.add([]byte("icoria.props"), hbuf[:n]); err != nil {
		b.failed = true
		return 0, err
	}
	metaPayload := meta.finish()
	metaOff := b.fileOff
	metaFull := appendBlock(metaPayload)
	metaFull, err = b.seal(metaFull, metaOff)
	if err != nil {
		b.failed = true
		return 0, errs.Wrap(err, "IC7001", "enkripsi metaindex sst")
	}
	if _, err := b.f.WriteAt(metaFull, int64(metaOff)); err != nil {
		b.failed = true
		return 0, errs.Wrap(err, "IC1001", "tulis metaindex")
	}
	b.fileOff += uint64(len(metaFull))
	metaH := BlockHandle{Offset: metaOff, Size: uint64(len(metaFull))}

	// file CRC: seluruh byte sebelum footer
	crc, err := b.crcSoFar()
	if err != nil {
		b.failed = true
		return 0, err
	}

	// footer
	footer := make([]byte, 0, footerSize)
	footer = EncodeFooter(footer, metaH, indexH, crc)
	if _, err := b.f.WriteAt(footer, int64(b.fileOff)); err != nil {
		b.failed = true
		return 0, errs.Wrap(err, "IC1001", "tulis footer")
	}
	b.fileOff += footerSize
	b.finished = true
	if err := b.f.Sync(); err != nil {
		b.failed = true
		return 0, errs.Wrap(err, "IC1001", "fsync sst")
	}
	if err := b.f.Close(); err != nil {
		b.failed = true
		return 0, errs.Wrap(err, "IC1001", "tutup sst")
	}
	b.f = nil
	b.failed = false
	return b.fileOff, nil
}

// crcSoFar menghitung CRC file 0..fileOff dengan membaca balik.
func (b *Builder) crcSoFar() (uint32, error) {
	buf := make([]byte, 64<<10)
	var crc uint32
	for off := int64(0); off < int64(b.fileOff); {
		n, err := b.f.ReadAt(buf, off)
		crc = crc32c.Sum(crc, buf[:n])
		off += int64(n)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, errs.Wrap(err, "IC1001", "baca balik sst utk crc")
		}
	}
	return crc, nil
}

// Abort membuang builder dan menghapus file.
func (b *Builder) Abort(fs vfs.FS, name string) {
	if b.f != nil {
		_ = b.f.Close()
		b.f = nil
	}
	b.dek.Zero()
	_ = fs.Remove(name)
}
