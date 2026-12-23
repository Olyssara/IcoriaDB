package sstable

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"

	blockcache "github.com/Olyssara/IcoriaDB/internal/cache"
	"github.com/Olyssara/IcoriaDB/internal/crc32c"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// Reader membaca satu file SST. Thread-safe setelah konstruksi (satu
// handle file, ReadAt aman konkuren). Iterator tidak thread-safe.
type Reader struct {
	f             vfs.File
	size          int64
	meta          BlockHandle // metaindex
	index         BlockHandle // index
	props         BlockHandle // properties
	filter        *Filter     // nil bila file tanpa filter
	filterHandles []BlockHandle

	enc    bool             // file terenkripsi (flags bit0)
	dek    crypto.DEK       // kunci data file (dibungkus di header)
	pfx    uint64           // nonce_prefix header
	hdr    [headerSize]byte // salinan header (AAD setiap blok)
	cache  *blockcache.Cache
	fileID uint64
}

// SetBlockCache mengaktifkan cache blok terdekompresi yang dibagikan antar reader.
// Atur sebelum reader dipakai; jangan mengubah saat ada operasi konkuren.
func (r *Reader) SetBlockCache(cache *blockcache.Cache, fileID uint64) {
	r.cache = cache
	r.fileID = fileID
}

func (r *Reader) blockCacheKey(h BlockHandle) blockcache.Key {
	return blockcache.Key{FileID: r.fileID, Offset: h.Offset}
}

// OpenReader membuka file SST: validasi header, footer, file CRC, lalu
// baca metaindex → properties. kr nil = hanya file plaintext; file
// terenkripsi tanpa keyring ditolak IC7002.
func OpenReader(fs vfs.FS, name string, keyrings ...*crypto.Keyring) (*Reader, error) {
	if len(keyrings) > 1 {
		return nil, errs.New("IC1001", "maksimal satu keyring", nil)
	}
	var keyring *crypto.Keyring
	if len(keyrings) == 1 {
		keyring = keyrings[0]
	}
	f, err := fs.Open(name)
	if err != nil {
		return nil, errs.Wrap(err, "IC1001", "buka sst")
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, errs.Wrap(err, "IC1001", "stat sst")
	}
	r := &Reader{f: f, size: st.Size}
	if err := r.load(keyring); err != nil {
		_ = f.Close()
		r.dek.Zero()
		return nil, err
	}
	if err := r.validateIndexData(); err != nil {
		_ = f.Close()
		r.dek.Zero()
		return nil, err
	}
	return r, nil
}

// Encrypted melaporkan apakah file SST terenkripsi (flags bit0).
func (r *Reader) Encrypted() bool { return r.enc }

// Close menutup handle file.
func (r *Reader) Close() error {
	if r.f == nil {
		r.dek.Zero()
		return nil
	}
	err := r.f.Close()
	r.f = nil
	r.dek.Zero()
	return err
}

// Entries jumlah entri data (dari properties).
func (r *Reader) Entries() uint64 {
	raw, err := r.readBlock(r.props)
	if err != nil {
		return 0
	}
	it, err := newBlockIter(raw)
	if err != nil {
		return 0
	}
	defer it.release()
	if !it.seekFirst() {
		return 0
	}
	for ; it.Valid(); it.Next() {
		if string(it.Key()) == "icoria.entries" {
			v, _ := binary.Uvarint(it.Value())
			return v
		}
	}
	return 0
}

// readAt membaca n byte pada off dengan pemeriksaan batas.
func (r *Reader) readAt(off, n uint64) ([]byte, error) {
	if off > uint64(r.size) || n > uint64(r.size)-off || n > uint64(int(^uint(0)>>1)) || off > ^uint64(0)>>1 {
		return nil, errs.New("IC1001", "baca melewati akhir file", nil)
	}
	buf := make([]byte, n)
	if _, err := r.f.ReadAt(buf, int64(off)); err != nil {
		return nil, errs.Wrap(err, "IC1001", "readat sst")
	}
	return buf, nil
}

// load memvalidasi footer + CRC file + header, lalu memuat handle.
func (r *Reader) load(kr *crypto.Keyring) error {
	if r.size < headerSize+footerSize {
		return errs.New("IC1001", "sst terpendek", nil)
	}
	footerRaw, err := r.readAt(uint64(r.size)-footerSize, footerSize)
	if err != nil {
		return err
	}
	meta, index, fileCRC, err := DecodeFooter(footerRaw)
	if err != nil {
		return err
	}
	footerStart := uint64(r.size - footerSize)
	// file CRC atas seluruh byte sebelum footer
	crc := uint32(0)
	buf := make([]byte, 64<<10)
	total := r.size - footerSize
	for off := int64(0); off < total; {
		chunk := buf
		if rem := total - off; rem < int64(len(chunk)) {
			chunk = buf[:rem]
		}
		n, rerr := r.f.ReadAt(chunk, off)
		crc = crc32c.Sum(crc, chunk[:n])
		off += int64(n)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return errs.Wrap(rerr, "IC1001", "baca sst utk crc")
		}
	}
	if crc != fileCRC {
		return errs.New("IC1001", "file CRC sst gagal", nil)
	}

	// header
	hdr, err := r.readAt(0, headerSize)
	if err != nil {
		return err
	}
	if string(hdr[0:4]) != string(magicHeader) || hdr[4] != FileTypeSST {
		return errs.New("IC1001", "header sst salah", nil)
	}
	if binary.LittleEndian.Uint32(hdr[60:64]) != crc32c.Checksum(hdr[:60]) {
		return errs.New("IC1001", "CRC header sst gagal", nil)
	}
	version := binary.LittleEndian.Uint16(hdr[6:8])
	if version == 0 || version > FormatVersion {
		return errs.New("IC1001", "format sst lebih baru", nil)
	}
	if binary.LittleEndian.Uint16(footerRaw[40:42]) != version {
		return errs.New("IC1001", "versi header/footer sst berbeda", nil)
	}

	// enkripsi: flags bit0 → suite 1, buka DEK terbungkus
	copy(r.hdr[:], hdr)
	if hdr[5]&^byte(1) != 0 {
		return errs.New("IC1001", "flags header sst tidak dikenal", nil)
	}
	if binary.LittleEndian.Uint16(hdr[10:12]) != 0 {
		return errs.New("IC1001", "reserved header sst tidak nol", nil)
	}
	if hdr[5]&1 != 0 {
		suite := binary.LittleEndian.Uint16(hdr[8:10])
		if suite != crypto.SuiteAESGCM {
			return errs.New("IC7001", "suite enkripsi tidak dikenal", nil)
		}
		if binary.LittleEndian.Uint32(hdr[40:44]) != 60 { // nonce 12 + DEK 32 + tag 16
			return errs.New("IC7001", "wrapped_dek harus 60 byte untuk suite 1", nil)
		}
		if binary.LittleEndian.Uint64(hdr[32:40]) == 0 {
			return errs.New("IC7001", "nonce_prefix nol tidak sah untuk file terenkripsi", nil)
		}
		if kr == nil {
			return errs.New("IC7002", "sst terenkripsi tanpa keyring", nil)
		}
		wlen := int(binary.LittleEndian.Uint32(hdr[40:44]))
		if wlen <= 0 || wlen > headerPad-headerSize || r.size < int64(headerPad+footerSize) {
			return errs.New("IC7001", "panjang wrapped_dek tak masuk akal", nil)
		}
		pad, err := r.readAt(uint64(64+wlen), uint64(headerPad-64-wlen))
		if err != nil {
			return err
		}
		for _, b := range pad {
			if b != 0 {
				return errs.New("IC1001", "padding header sst tidak nol", nil)
			}
		}
		wrapped, err := r.readAt(headerSize, uint64(wlen))
		if err != nil {
			return err
		}
		fileID := binary.LittleEndian.Uint64(hdr[16:24])
		kekVer := binary.LittleEndian.Uint32(hdr[12:16])
		dek, err := kr.UnwrapDEK(wrapped, fileID, kekVer)
		if err != nil {
			return err
		}
		r.enc, r.dek, r.pfx = true, dek, binary.LittleEndian.Uint64(hdr[32:40])
		if meta.Offset < headerPad || index.Offset < headerPad {
			return errs.New("IC1001", "handle blok melewati header terenkripsi", nil)
		}
	} else if binary.LittleEndian.Uint16(hdr[8:10]) != 0 || binary.LittleEndian.Uint32(hdr[12:16]) != 0 || binary.LittleEndian.Uint32(hdr[40:44]) != 0 {
		return errs.New("IC1001", "metadata enkripsi ada tanpa flag terenkripsi", nil)
	} else if version >= 2 && binary.LittleEndian.Uint64(hdr[32:40]) != 0 {
		return errs.New("IC1001", "nonce prefix tanpa enkripsi harus nol", nil)
	}
	dataStart := uint64(headerSize)
	if r.enc {
		dataStart = headerPad
	}
	if meta.Size == 0 || index.Size == 0 || meta.Offset < dataStart || index.Offset < dataStart ||
		meta.Offset >= footerStart || index.Offset >= footerStart ||
		meta.Size > footerStart-meta.Offset || index.Size > footerStart-index.Offset ||
		intervalsOverlap(meta.Offset, meta.Size, index.Offset, index.Size) {
		return errs.New("IC1001", "handle footer di luar rentang", nil)
	}

	r.meta, r.index = meta, index
	r.fileID = binary.LittleEndian.Uint64(hdr[16:24])

	// metaindex → properties
	metaRaw, err := r.readBlock(r.meta)
	if err != nil {
		return err
	}
	it, err := newBlockIter(metaRaw)
	if err != nil {
		return err
	}
	defer it.release()
	if !it.seekFirst() {
		return errs.New("IC1001", "metaindex kosong", nil)
	}
	var lastMetaKey []byte
	for it.Valid() {
		if lastMetaKey != nil && string(it.Key()) <= string(lastMetaKey) {
			return errs.New("IC1001", "kunci metaindex tidak naik", nil)
		}
		switch string(it.Key()) {
		case "icoria.props":
			if r.props.Size != 0 {
				return errs.New("IC1001", "properties duplikat di metaindex", nil)
			}
			if len(it.Value()) == 0 || len(it.Value()) > 20 {
				return errs.New("IC1001", "handle properties terlalu panjang", nil)
			}
			off, n1 := binary.Uvarint(it.Value())
			if n1 <= 0 {
				return errs.New("IC1001", "handle props rusak", nil)
			}
			sz, n2 := binary.Uvarint(it.Value()[n1:])
			if n2 <= 0 || n1+n2 != len(it.Value()) {
				return errs.New("IC1001", "handle props rusak", nil)
			}
			r.props = BlockHandle{Offset: off, Size: sz}
			if sz == 0 || off < dataStart || off >= footerStart || sz > footerStart-off ||
				intervalsOverlap(off, sz, r.meta.Offset, r.meta.Size) || intervalsOverlap(off, sz, r.index.Offset, r.index.Size) {
				return errs.New("IC1001", "handle properties di luar rentang", nil)
			}
			if r.enc {
				if err := r.validateBlockNonce(r.props); err != nil {
					return err
				}
			}
			for _, prior := range r.filterHandles {
				if intervalsOverlap(off, sz, prior.Offset, prior.Size) {
					return errs.New("IC1001", "properties bertumpang tindih dengan filter", nil)
				}
			}
		case "icoria.filter":
			if len(r.filterHandles) != 0 {
				return errs.New("IC1001", "filter duplikat di metaindex", nil)
			}
			if len(it.Value()) == 0 || len(it.Value()) > 20 {
				return errs.New("IC1001", "handle filter terlalu panjang", nil)
			}
			off, n1 := binary.Uvarint(it.Value())
			if n1 <= 0 {
				return errs.New("IC1001", "handle filter rusak", nil)
			}
			sz, n2 := binary.Uvarint(it.Value()[n1:])
			if n2 <= 0 || n1+n2 != len(it.Value()) {
				return errs.New("IC1001", "handle filter rusak", nil)
			}
			filterHandle := BlockHandle{Offset: off, Size: sz}
			if filterHandle.Offset < dataStart || filterHandle.Offset >= footerStart || filterHandle.Size == 0 || filterHandle.Size > footerStart-filterHandle.Offset ||
				intervalsOverlap(filterHandle.Offset, filterHandle.Size, r.meta.Offset, r.meta.Size) ||
				intervalsOverlap(filterHandle.Offset, filterHandle.Size, r.index.Offset, r.index.Size) ||
				intervalsOverlap(filterHandle.Offset, filterHandle.Size, r.props.Offset, r.props.Size) {
				return errs.New("IC1001", "handle filter di luar rentang", nil)
			}
			if r.enc {
				if err := r.validateBlockNonce(filterHandle); err != nil {
					return err
				}
			}
			for _, existing := range r.filterHandles {
				if intervalsOverlap(filterHandle.Offset, filterHandle.Size, existing.Offset, existing.Size) {
					return errs.New("IC1001", "filter blocks bertumpang tindih", nil)
				}
			}
			for _, reserved := range []BlockHandle{r.meta, r.index} {
				if intervalsOverlap(filterHandle.Offset, filterHandle.Size, reserved.Offset, reserved.Size) {
					return errs.New("IC1001", "filter bertumpang tindih dengan metadata", nil)
				}
			}
			if r.props.Size != 0 && intervalsOverlap(filterHandle.Offset, filterHandle.Size, r.props.Offset, r.props.Size) {
				return errs.New("IC1001", "filter bertumpang tindih dengan properties", nil)
			}
			r.filterHandles = append(r.filterHandles, filterHandle)
			fraw, err := r.readBlock(filterHandle)
			if err != nil {
				return err
			}
			flt, err := newFilter(fraw)
			if err != nil {
				return err
			}
			r.filter = flt
		default:
			return errs.New("IC1001", "entri metaindex tidak dikenal", nil)
		}
		lastMetaKey = append(lastMetaKey[:0], it.Key()...)
		if !it.Next() {
			break
		}
	}
	if r.props.Size == 0 {
		return errs.New("IC1001", "metaindex tanpa props", nil)
	}
	if r.props.Offset < dataStart || r.props.Offset >= footerStart || r.props.Size == 0 || r.props.Size > footerStart-r.props.Offset ||
		intervalsOverlap(r.props.Offset, r.props.Size, r.meta.Offset, r.meta.Size) ||
		intervalsOverlap(r.props.Offset, r.props.Size, r.index.Offset, r.index.Size) {
		return errs.New("IC1001", "handle properties di luar rentang", nil)
	}
	for _, h := range r.filterHandles {
		if intervalsOverlap(r.props.Offset, r.props.Size, h.Offset, h.Size) {
			return errs.New("IC1001", "properties bertumpang tindih dengan filter", nil)
		}
	}
	propsRaw, err := r.readBlock(r.props)
	if err != nil {
		return err
	}
	if err := validateProperties(propsRaw); err != nil {
		return err
	}
	if r.enc {
		for _, h := range []BlockHandle{r.meta, r.index, r.props} {
			if err := r.validateBlockNonce(h); err != nil {
				return err
			}
		}
	}
	return nil
}

func intervalsOverlap(a, an, b, bn uint64) bool {
	return an != 0 && bn != 0 && (a <= b || a-b < bn) && (b <= a || b-a < an)
}

func (r *Reader) validateBlockNonce(h BlockHandle) error {
	if r.enc && (h.Offset >= 1<<32 || h.Offset > (1<<32)-12 || h.Size > (1<<32)-12-h.Offset) {
		return errs.New("IC1001", "blok terenkripsi melewati batas counter nonce", nil)
	}
	return nil
}

func (r *Reader) validateIndexData() error {
	if r.index.Size == 0 {
		return errs.New("IC1001", "index kosong", nil)
	}
	footerStart := uint64(r.size - footerSize)
	dataStart := uint64(headerSize)
	if r.enc {
		dataStart = headerPad
	}
	raw, err := r.readBlock(r.index)
	if err != nil {
		return err
	}
	it, err := newBlockIter(raw)
	if err != nil {
		return err
	}
	defer it.release()
	if !it.seekFirst() {
		return errs.New("IC1001", "index kosong", nil)
	}
	first := true
	var lastEnd uint64
	var lastKey []byte
	var seen []BlockHandle
	for it.Valid() {
		key, value := it.Key(), it.Value()
		if len(key) < 9 || !first && bytes.Compare(key, lastKey) <= 0 {
			return errs.New("IC1001", "kunci index tidak naik", nil)
		}
		off, n := binary.Uvarint(value)
		if n <= 0 || off < dataStart || off >= footerStart {
			return errs.New("IC1001", "handle data rusak", nil)
		}
		size, n2 := binary.Uvarint(value[n:])
		if n2 <= 0 || n+n2 != len(value) || size == 0 || size > footerStart-off || !first && off < lastEnd {
			return errs.New("IC1001", "handle data di luar rentang", nil)
		}
		h := BlockHandle{Offset: off, Size: size}
		reserved := make([]BlockHandle, 0, 3+len(r.filterHandles))
		reserved = append(reserved, r.meta, r.index, r.props)
		reserved = append(reserved, r.filterHandles...)
		for _, other := range reserved {
			if intervalsOverlap(off, size, other.Offset, other.Size) {
				return errs.New("IC1001", "blok data bertumpang tindih dengan metadata", nil)
			}
		}
		if err := r.validateBlockNonce(h); err != nil {
			return err
		}
		if err := r.validateBlockHandle(h); err != nil {
			return err
		}
		for i := 0; i < len(seen); i++ {
			if intervalsOverlap(off, size, seen[i].Offset, seen[i].Size) {
				return errs.New("IC1001", "blok data bertumpang tindih", nil)
			}
		}
		seen = append(seen, h)
		lastEnd, lastKey = off+size, append(lastKey[:0], key...)
		first = false
		if !it.Next() {
			break
		}
	}
	if first {
		return errs.New("IC1001", "index tanpa blok data", nil)
	}
	return nil
}

func validateProperties(raw []byte) error {
	it, err := newBlockIter(raw)
	if err != nil {
		return err
	}
	defer it.release()
	if !it.seekFirst() {
		return errs.New("IC1001", "properties kosong", nil)
	}
	seenEntries, seenSize := false, false
	var last []byte
	for it.Valid() {
		key := it.Key()
		if last != nil && string(key) <= string(last) {
			return errs.New("IC1001", "kunci properties tidak naik", nil)
		}
		switch string(key) {
		case "icoria.entries":
			if seenEntries || !validUvarint(it.Value()) {
				return errs.New("IC1001", "property entries rusak", nil)
			}
			v, _ := binary.Uvarint(it.Value())
			if v == 0 {
				return errs.New("IC1001", "property entries nol", nil)
			}
			seenEntries = true
		case "icoria.raw_size":
			if seenSize || !validUvarint(it.Value()) {
				return errs.New("IC1001", "property raw_size rusak", nil)
			}
			seenSize = true
		}
		last = append(last[:0], key...)
		if !it.Next() {
			break
		}
	}
	if !seenEntries || !seenSize {
		return errs.New("IC1001", "property wajib hilang", nil)
	}
	return nil
}

func validUvarint(b []byte) bool {
	_, n := binary.Uvarint(b)
	return n > 0 && n == len(b)
}

func sameHandle(a, b BlockHandle) bool { return a.Offset == b.Offset && a.Size == b.Size }

// readBlock membaca + memvalidasi satu blok pada handle; bila file
// terenkripsi, dekripsi dulu (AEAD menutup sebelum CRC diperiksa).
func (r *Reader) readBlock(h BlockHandle) ([]byte, error) {
	if err := r.validateBlockHandle(h); err != nil {
		return nil, err
	}
	key := r.blockCacheKey(h)
	cacheable := r.cache != nil && !sameHandle(h, r.meta) && !sameHandle(h, r.index) &&
		!sameHandle(h, r.props) && !r.isFilterHandle(h)
	if cacheable {
		if payload, ok := r.cache.Get(key); ok {
			return payload, nil
		}
	}
	payload, err := r.readBlockUncached(h)
	if err != nil {
		return nil, err
	}
	if cacheable {
		r.cache.Set(key, payload)
	}
	return payload, nil
}

func (r *Reader) validateBlockHandle(h BlockHandle) error {
	if h.Size == 0 || h.Offset > uint64(r.size) || h.Size > uint64(r.size)-h.Offset {
		return errs.New("IC1001", "handle blok di luar file", nil)
	}
	if !sameHandle(h, r.meta) && intervalsOverlap(h.Offset, h.Size, r.meta.Offset, r.meta.Size) ||
		!sameHandle(h, r.index) && intervalsOverlap(h.Offset, h.Size, r.index.Offset, r.index.Size) ||
		!sameHandle(h, r.props) && intervalsOverlap(h.Offset, h.Size, r.props.Offset, r.props.Size) {
		return errs.New("IC1001", "handle blok bertumpang tindih", nil)
	}
	if !sameHandle(h, r.meta) && !sameHandle(h, r.index) && !sameHandle(h, r.props) && !r.isFilterHandle(h) {
		for _, reserved := range r.filterHandles {
			if intervalsOverlap(h.Offset, h.Size, reserved.Offset, reserved.Size) {
				return errs.New("IC1001", "blok bertumpang tindih dengan filter", nil)
			}
		}
	}
	if r.enc && h.Offset < headerPad || !r.enc && h.Offset < headerSize {
		return errs.New("IC1001", "blok melewati header", nil)
	}
	if r.enc && (h.Offset >= 1<<32 || h.Offset > (1<<32)-12 || h.Size > (1<<32)-12-h.Offset) {
		return errs.New("IC1001", "blok terenkripsi melewati batas counter nonce", nil)
	}
	return nil
}

func (r *Reader) readBlockUncached(h BlockHandle) ([]byte, error) {
	raw, err := r.readAt(h.Offset, h.Size)
	if err != nil {
		return nil, err
	}
	if !r.enc {
		return decodeBlock(raw)
	}
	// Format: ciphertext(payload) | compression | CRC32C(ciphertext‖compression) | tag.
	if len(raw) < 1+4+16 {
		return nil, errs.New("IC1001", "blok terenkripsi terpendek", nil)
	}
	compAt := len(raw) - 16 - 4 - 1
	comp := raw[compAt]
	bodyEnd := compAt + 1
	gotCRC := binary.LittleEndian.Uint32(raw[bodyEnd : bodyEnd+4])
	wantCRC := crc32c.Sum(crc32c.Checksum(raw[:compAt]), raw[compAt:bodyEnd])
	sealed := make([]byte, 0, compAt+16)
	sealed = append(sealed, raw[:compAt]...)
	sealed = append(sealed, raw[bodyEnd+4:]...)
	plain, err := crypto.Decrypt(&r.dek, r.pfx, uint32(h.Offset), crypto.AAD(r.hdr[:], binary.LittleEndian.Uint64(r.hdr[16:24]), h.Offset, comp), sealed)
	if err != nil {
		return nil, errs.Wrap(err, "IC7001", "dekripsi blok sst")
	}
	if gotCRC != wantCRC {
		for i := range plain {
			plain[i] = 0
		}
		return nil, errs.New("IC1001", "CRC blok terenkripsi gagal", nil)
	}
	if !validCompression(comp) {
		for i := range plain {
			plain[i] = 0
		}
		return nil, errs.New("IC1001", "kompresi tidak dikenal", nil)
	}
	if comp == CompressionNone {
		return plain, nil
	}
	out, err := decompressBlock(plain, comp)
	for i := range plain {
		plain[i] = 0
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Reader) isFilterHandle(h BlockHandle) bool {
	for _, candidate := range r.filterHandles {
		if sameHandle(h, candidate) {
			return true
		}
	}
	return false
}
