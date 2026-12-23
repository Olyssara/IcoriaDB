// Package wal mengimplementasikan write-ahead log sesuai
// docs/ON_DISK_FORMAT.md §4 dan docs/STORAGE_ENGINE.md §1.
//
// Layout: blok 32 KB, record fisik tidak melintasi batas blok.
//
//	Record fisik: crc32c(4) | length(2) | type(1) | payload(length)
//	type: 1=FULL 2=FIRST 3=MIDDLE 4=LAST 5=PADDING
//
// Record logis (satu Batch atomik): seq(8) | op_count(varint) | op*
//
//	op: kind(1) | table_id(varint) | key_len(varint) | key |
//	    [value_len(varint) | value]
//	kind: 1=PUT 2=DELETE 3=SINGLE_DELETE 4=RANGE_DELETE 5=MERGE 6=COMMIT_MARK
//
// Recovery: baca berurutan, potong ekor rusak (crash biasa), korupsi tengah
// = error (jangan potong diam-diam). Durabilitas: ack hanya setelah fsync
// (SPEC: WalDurability.Fsync — docs/FORMAL_SPECS.md).
package wal

import (
	"encoding/binary"
	"errors"
	"sync"

	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

const (
	// BlockSize ukuran blok fisik WAL.
	BlockSize = 32 * 1024
	// header record fisik: crc(4) + length(2) + type(1)
	HeaderSize = 7
	// MaxPayloadInBlock payload maksimum dalam satu blok.
	MaxPayloadInBlock = BlockSize - HeaderSize
	// FormatVersion versi format header segmen WAL terenkripsi.
	FormatVersion = 2
	// HeaderPad offset record pertama pada segmen terenkripsi (header 64 B +
	// wrapped DEK + padding nol hingga 4 KB).
	HeaderPad = crypto.HeaderPad
)

// tipe record fisik
const (
	recFull    = 1
	recFirst   = 2
	recMiddle  = 3
	recLast    = 4
	recPadding = 5
)

// kind op logis
const (
	opPut         = 1
	opDelete      = 2
	opSingleDel   = 3
	opRangeDelete = 4
	opMerge       = 5
	opCommitMark  = 6
)

// Op satu operasi dalam batch.
type Op struct {
	Kind    byte // opPut..opCommitMark (bisa dibangun lewat helper)
	TableID uint64
	Key     []byte
	Value   []byte // untuk op yang butuh
	EndKey  []byte // untuk range delete
}

// Helper pembangun Op (agar pemanggil tidak menyentuh kind mentah).
func OpPut(table uint64, key, value []byte) Op {
	return Op{Kind: opPut, TableID: table, Key: key, Value: value}
}
func OpDelete(table uint64, key []byte) Op {
	return Op{Kind: opDelete, TableID: table, Key: key}
}
func OpRangeDelete(table uint64, start, end []byte) Op {
	return Op{Kind: opRangeDelete, TableID: table, Key: start, EndKey: end}
}
func OpMerge(table uint64, key, value []byte) Op {
	return Op{Kind: opMerge, TableID: table, Key: key, Value: value}
}
func OpCommitMark(txnID uint64) Op {
	return Op{Kind: opCommitMark, TableID: txnID}
}

// Batch kumpulan op atomik: satu record logis WAL.
type Batch struct {
	Seq uint64 // diisi Log saat commit
	Ops []Op
}

// ============================ ENCODING ==================================

// encodeRecordLogis mengembalikan payload record logis.
func encodeRecord(b *Batch) []byte {
	var out []byte
	out = binary.BigEndian.AppendUint64(out, b.Seq)
	out = binary.AppendUvarint(out, uint64(len(b.Ops)))
	for _, op := range b.Ops {
		out = append(out, op.Kind)
		out = binary.AppendUvarint(out, op.TableID)
		out = binary.AppendUvarint(out, uint64(len(op.Key)))
		out = append(out, op.Key...)
		switch op.Kind {
		case opPut, opMerge:
			out = binary.AppendUvarint(out, uint64(len(op.Value)))
			out = append(out, op.Value...)
		case opRangeDelete:
			out = binary.AppendUvarint(out, uint64(len(op.EndKey)))
			out = append(out, op.EndKey...)
		}
	}
	return out
}

// decodeRecord membalik encodeRecord.
func decodeRecord(payload []byte) (Batch, error) {
	var b Batch
	seq, rest, err := readFixed8(payload)
	if err != nil {
		return b, err
	}
	b.Seq = seq
	count, rest, err := uvarint(rest)
	if err != nil {
		return b, err
	}
	capOps := 1024
	if count < uint64(capOps) {
		capOps = int(count)
	}
	b.Ops = make([]Op, 0, capOps)
	for i := uint64(0); i < count; i++ {
		if len(rest) < 1 {
			return b, errs.New("IC1001", "op terpotong", nil)
		}
		kind := rest[0]
		rest = rest[1:]

		var tid, klen uint64
		tid, rest, err = uvarint(rest)
		if err != nil {
			return b, err
		}
		klen, rest, err = uvarint(rest)
		if err != nil {
			return b, err
		}
		if uint64(len(rest)) < klen {
			return b, errs.New("IC1001", "key terpotong", nil)
		}
		key := make([]byte, klen)
		copy(key, rest[:klen])
		rest = rest[klen:]
		op := Op{Kind: kind, TableID: tid, Key: key}
		switch kind {
		case opPut, opMerge:
			var vlen uint64
			var rest2 []byte
			vlen, rest2, err = uvarint(rest)
			if err != nil {
				return b, err
			}
			if uint64(len(rest2)) < vlen {
				return b, errs.New("IC1001", "value terpotong", nil)
			}
			op.Value = make([]byte, vlen)
			copy(op.Value, rest2[:vlen])
			rest = rest2[vlen:]
		case opRangeDelete:
			var elen uint64
			var rest2 []byte
			elen, rest2, err = uvarint(rest)
			if err != nil {
				return b, err
			}
			if uint64(len(rest2)) < elen {
				return b, errs.New("IC1001", "endkey terpotong", nil)
			}
			op.EndKey = make([]byte, elen)
			copy(op.EndKey, rest2[:elen])
			rest = rest2[elen:]
		case opDelete, opSingleDel, opCommitMark:
			// tanpa payload tambahan
		default:
			return b, errs.New("IC1001", "kind tidak dikenal", nil)
		}
		b.Ops = append(b.Ops, op)
	}
	return b, nil
}

func readFixed8(b []byte) (uint64, []byte, error) {
	if len(b) < 8 {
		return 0, nil, errs.New("IC1001", "seq terpotong", nil)
	}
	return binary.BigEndian.Uint64(b), b[8:], nil
}

func uvarint(b []byte) (uint64, []byte, error) {
	v, n := binary.Uvarint(b)
	if n <= 0 {
		return 0, nil, errs.New("IC1001", "varint rusak", nil)
	}
	return v, b[n:], nil
}

// ============================ WRITER ====================================

// Options konfigurasi Log.
type Options struct {
	// SyncPolicy: Always = fsync tiap commit (default), None = tidak pernah
	// (hanya uji; durabilitas tidak dijamin). Batch interval menyusul.
	SyncAlways bool
	// MaxSegmentSize batas rotasi segmen (default 64 MB, LIMITS.md).
	MaxSegmentSize int64
	// StartSeq seq awal setelah recovery (seq batch terakhir yang valid);
	// 0 = WAL baru kosong.
	StartSeq uint64
	// Keyring tidak nil = segmen WAL terenkripsi (header umum + DEK per
	// segmen, payload record fisik AEAD). nil = mode plaintext kompatibel
	// lama (hanya jalur rendah/uji; kebijakan wajib ditegakkan engine/kv).
	Keyring *crypto.Keyring
	// Rnd sumber nonce/DEK untuk segmen terenkripsi (deterministik pada
	// simulasi); nil = CSPRNG.
	Rnd env.Rand
	// DBUUID identitas database di header segmen terenkripsi.
	DBUUID [16]byte
	// HLC created_hlc di header segmen terenkripsi.
	HLC uint64
}

// Log WAL writer. Concurrency-safe: beberapa goroutine boleh commit
// bersamaan (group commit).
type Log struct {
	dir     string
	fs      vfs.FS
	opts    Options
	segName string        // "000012.wal"
	segNum  uint64        // nomor segmen aktif
	segFile vfs.File      // nil saat segmen belum dibuka
	rw      *RecordWriter // framing record fisik segmen aktif
	seq     uint64        // seq batch terakhir yang ditulis

	writeMu   sync.Mutex // serialisasi penulisan record fisik
	syncMu    sync.Mutex // serialisasi fsync (leader group commit)
	syncedOff int64      // offset file yang sudah pasti tahan crash
	closed    bool
}

// Open membuka/melanjutkan WAL di dir. fs harus sudah berisi dir wal/.
func Open(dir string, fs vfs.FS, opts Options) (*Log, error) {
	if opts.MaxSegmentSize == 0 {
		opts.MaxSegmentSize = 64 << 20
	}
	if opts.Keyring != nil && opts.Rnd == nil {
		rnd, err := env.NewCryptoRand()
		if err != nil {
			return nil, errs.Wrap(err, "IC7002", "buat sumber acak WAL")
		}
		opts.Rnd = rnd
	}
	if err := fs.MkdirAll("wal"); err != nil {
		return nil, errs.Wrap(err, "IC1004", "membuat dir wal")
	}
	l := &Log{dir: dir, fs: fs, opts: opts, seq: opts.StartSeq}
	if err := l.rotate(); err != nil {
		return nil, err
	}
	return l, nil
}

// rotate menutup segmen aktif dan membuka yang baru.
func (l *Log) rotate() error {
	if l.segFile != nil {
		if err := l.segFile.Sync(); err != nil {
			return errs.Wrap(err, "IC1001", "sync sebelum rotasi")
		}
		if err := l.segFile.Close(); err != nil {
			return errs.Wrap(err, "IC1001", "close sebelum rotasi")
		}
		if l.rw != nil {
			l.rw.ClearEncryption()
		}
	}
	num, err := nextSegmentNum(l.fs)
	if err != nil {
		return err
	}
	name := segName(num)
	f, err := l.fs.Create("wal/" + name)
	if err != nil {
		return errs.Wrap(err, "IC1004", "membuat segmen "+name)
	}
	if l.opts.Keyring != nil {
		hdr, sc, derr := newSegmentCrypt(l.opts, num)
		if derr != nil {
			_ = f.Close()
			_ = l.fs.Remove("wal/" + name)
			sc.Crypt.DEK.Zero()
			return derr
		}
		prefix := make([]byte, HeaderPad)
		copy(prefix, hdr[:])
		copy(prefix[crypto.HeaderSize:], sc.wrapped)
		if _, werr := f.WriteAt(prefix, 0); werr != nil {
			_ = f.Close()
			_ = l.fs.Remove("wal/" + name)
			sc.Crypt.DEK.Zero()
			return errs.Wrap(werr, "IC1004", "menulis header segmen "+name)
		}
		l.segName = name
		l.segFile = f
		l.rw = NewRecordWriterAt(f, HeaderPad)
		l.rw.EnableEncryption(sc.Crypt)
		l.segNum = num
		l.syncedOff = 0
		return nil
	}
	l.segName = name
	l.segFile = f
	l.rw = NewRecordWriter(f)
	l.segNum = num
	l.syncedOff = 0
	return nil
}

type segmentCrypt struct {
	Crypt   Crypt
	wrapped []byte
}

// newSegmentCrypt menyiapkan DEK + nonce prefix + header 64 byte segmen.
func newSegmentCrypt(opts Options, num uint64) ([crypto.HeaderSize]byte, segmentCrypt, error) {
	var out segmentCrypt
	var hdr [crypto.HeaderSize]byte
	pfx, err := crypto.NewNoncePrefix(opts.Rnd)
	if err != nil {
		return hdr, out, err
	}
	dek, err := crypto.NewDEK(opts.Rnd)
	if err != nil {
		return hdr, out, err
	}
	wrapped, err := opts.Keyring.WrapDEK(&dek, num)
	if err != nil {
		dek.Zero()
		return hdr, out, err
	}
	fh := crypto.FileHeader{
		FileType:      crypto.FileTypeWAL,
		Flags:         crypto.FlagEncrypted,
		FormatVer:     FormatVersion,
		SuiteID:       crypto.SuiteAESGCM,
		KekVer:        opts.Keyring.KekVer(),
		FileID:        num,
		HLC:           opts.HLC,
		NoncePrefix:   pfx,
		WrappedDEKLen: uint32(len(wrapped)),
		DBUUID:        opts.DBUUID,
	}
	hdr = crypto.BuildHeader(fh)
	out.Crypt = Crypt{Header: hdr, FileID: num, Prefix: pfx, DEK: dek}
	out.wrapped = wrapped
	return hdr, out, nil
}

func segName(n uint64) string {
	b := appendU64(nil, n)
	// pad 6 digit sesuai ON_DISK_FORMAT §3 ("000012.wal")
	for len(b) < 6 {
		b = append([]byte{'0'}, b...)
	}
	return string(b) + ".wal"
}

func appendU64(dst []byte, v uint64) []byte {
	if v == 0 {
		return append(dst, '0')
	}
	var tmp [20]byte
	i := len(tmp)
	for v > 0 {
		i--
		tmp[i] = byte('0' + v%10)
		v /= 10
	}
	return append(dst, tmp[i:]...)
}

// nextSegmentNum mengembalikan nomor segmen berikutnya (terbesar+1).
func nextSegmentNum(fs vfs.FS) (uint64, error) {
	names, err := fs.List("wal")
	if err != nil {
		// dir "wal" belum ada = database baru: mulai dari segmen 1.
		// Error lain (I/O) tetap dilaporkan.
		if errors.Is(err, vfs.ErrNotExist) {
			return 1, nil
		}
		return 0, errs.Wrap(err, "IC1004", "list wal")
	}
	var max uint64
	for _, n := range names {
		if len(n) < 5 || n[len(n)-4:] != ".wal" {
			continue
		}
		var v uint64
		for _, c := range n[:len(n)-4] {
			if c < '0' || c > '9' {
				v = 0
				break
			}
			v = v*10 + uint64(c-'0')
		}
		if v > max {
			max = v
		}
	}
	return max + 1, nil
}

// Append menulis batch ke buffer WAL (tanpa sync). seq diisi di sini.
// Record logis dipecah jadi record fisik FULL/FIRST/MIDDLE/LAST; record
// fisik tidak pernah melintasi batas blok 32 KB (framing di record.go).
// Rotasi segmen hanya di batas record logis agar fragmentasi tidak
// menyeberang segmen.
func (l *Log) Append(b *Batch) error {
	l.writeMu.Lock()
	if l.closed {
		l.writeMu.Unlock()
		return errs.New("IC4002", "wal sudah ditutup", nil)
	}
	l.seq++
	b.Seq = l.seq
	if err := l.rw.Append(encodeRecord(b)); err != nil {
		l.writeMu.Unlock()
		return err
	}
	needRotate := l.opts.MaxSegmentSize > 0 && l.rw.Offset() >= l.opts.MaxSegmentSize
	l.writeMu.Unlock()
	if needRotate {
		l.syncMu.Lock()
		l.writeMu.Lock()
		var err error
		if !l.closed && l.opts.MaxSegmentSize > 0 && l.rw.Offset() >= l.opts.MaxSegmentSize {
			err = l.rotate()
		}
		l.writeMu.Unlock()
		l.syncMu.Unlock()
		return err
	}
	return nil
}

// Sync melakukan fsync segmen aktif. Group commit: caller pertama (leader)
// mem-fsync seluruh data yang sudah tertulis; caller berikutnya yang datanya
// sudah tercakup dalam fsync itu langsung pulang tanpa fsync kedua.
func (l *Log) Sync() error {
	l.syncMu.Lock()
	defer l.syncMu.Unlock()
	l.writeMu.Lock()
	f := l.segFile
	var target int64
	if f != nil {
		target = l.rw.Offset()
	}
	l.writeMu.Unlock()
	if f == nil || target <= l.syncedOff {
		return nil // sudah tercakup fsync sebelumnya
	}
	if err := f.Sync(); err != nil {
		return errs.Wrap(err, "IC1001", "fsync wal")
	}
	l.syncedOff = target
	return nil
}

// AppendSync: Append + Sync dalam satu panggilan (jalur transaksi).
func (l *Log) AppendSync(b *Batch) error {
	if err := l.Append(b); err != nil {
		return err
	}
	return l.Sync()
}

// LastSeq seq batch terakhir yang ditulis.
func (l *Log) LastSeq() uint64 {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	return l.seq
}

// SegmentNum nomor segmen aktif; dipakai engine mencatat LogNumber
// manifest (segmen yang masih dibutuhkan pasca-flush).
func (l *Log) SegmentNum() uint64 {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	return l.segNum
}

// SegmentName nama file segmen aktif (mis. "000012.wal") relatif ke wal/.
func (l *Log) SegmentName() string {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	return l.segName
}

// Close men-sync lalu menutup segmen.
func (l *Log) Close() error {
	l.syncMu.Lock()
	defer l.syncMu.Unlock()
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if l.segFile != nil {
		_ = l.segFile.Sync()
		_ = l.segFile.Close()
		l.segFile = nil
	}
	if l.rw != nil {
		l.rw.ClearEncryption()
	}
	return nil
}
