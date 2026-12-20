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

	"github.com/Olyssara/IcoriaDB/internal/crc32c"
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
}

// Log WAL writer. Concurrency-safe: beberapa goroutine boleh commit
// bersamaan (group commit).
type Log struct {
	dir      string
	fs       vfs.FS
	opts     Options
	segName  string   // "000012.wal"
	segFile  vfs.File // nil saat segmen belum dibuka
	blockOff int      // offset dalam blok saat ini
	fileOff  int64    // offset file absolut
	seq      uint64   // seq batch terakhir yang ditulis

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
	l.segName = name
	l.segFile = f
	l.blockOff = 0
	l.fileOff = 0
	return nil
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
// fisik tidak pernah melintasi batas blok 32 KB. Rotasi segmen hanya di
// batas record logis agar fragmentasi tidak menyeberang segmen.
func (l *Log) Append(b *Batch) error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	if l.closed {
		return errs.New("IC4002", "wal sudah ditutup", nil)
	}
	l.seq++
	b.Seq = l.seq
	payload := encodeRecord(b)

	continuing := false // record logis ini mulai di blok sebelumnya?
	for len(payload) > 0 {
		room := BlockSize - l.blockOff // sisa byte di blok saat ini
		if room < HeaderSize {
			// celah < header: lewati ke blok berikutnya (byte dibiarkan nol,
			// reader memperlakukannya sebagai gap)
			l.fileOff += int64(room)
			l.blockOff = 0
			// room dihitung ulang di iterasi berikutnya (blockOff=0)
		}
		if l.blockOff > 0 && l.blockOff+HeaderSize+1 > BlockSize {
			// tak muat header+1 byte payload: isi dengan record PADDING
			if err := l.writePadding(); err != nil {
				return err
			}
			continue
		}
		chunk := BlockSize - l.blockOff - HeaderSize // ruang payload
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
		if err := l.writePhysical(typ, payload[:chunk]); err != nil {
			return err
		}
		payload = payload[chunk:]
		continuing = !last
		if last {
			// batas record logis: waktunya evaluasi rotasi segmen
			if l.opts.MaxSegmentSize > 0 && l.fileOff >= l.opts.MaxSegmentSize {
				if err := l.rotate(); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// writePhysical menulis satu record fisik pada posisi blok saat ini.
func (l *Log) writePhysical(typ byte, payload []byte) error {
	hdr := make([]byte, HeaderSize)
	binary.LittleEndian.PutUint16(hdr[4:], uint16(len(payload)))
	hdr[6] = typ
	// CRC atas length‖type‖payload (tanpa kolom crc itu sendiri)
	crc := crc32c.Checksum(hdr[4:])
	crc = crc32c.Sum(crc, payload)
	binary.LittleEndian.PutUint32(hdr, crc)

	buf := make([]byte, 0, HeaderSize+len(payload))
	buf = append(buf, hdr...)
	buf = append(buf, payload...)
	if _, err := l.segFile.WriteAt(buf, l.fileOff); err != nil {
		return errs.Wrap(err, "IC1004", "menulis wal")
	}
	l.fileOff += int64(len(buf))
	l.blockOff += len(buf)
	if l.blockOff == BlockSize {
		l.blockOff = 0 // blok berikutnya dimulai di offset kelipatan 32 KB
	}
	return nil
}

// writePadding mengisi sisa blok dengan record PADDING agar blok tidak
// diakhiri celah yang tidak bisa diuraikan.
func (l *Log) writePadding() error {
	room := BlockSize - l.blockOff
	if room < HeaderSize {
		l.fileOff += int64(room)
		l.blockOff = 0
		return nil
	}
	payload := make([]byte, room-HeaderSize)
	hdr := make([]byte, HeaderSize)
	binary.LittleEndian.PutUint16(hdr[4:], uint16(len(payload)))
	hdr[6] = recPadding
	crc := crc32c.Checksum(hdr[4:])
	crc = crc32c.Sum(crc, payload)
	binary.LittleEndian.PutUint32(hdr, crc)
	buf := append(append(make([]byte, 0, room), hdr...), payload...)
	if _, err := l.segFile.WriteAt(buf, l.fileOff); err != nil {
		return errs.Wrap(err, "IC1004", "menulis padding")
	}
	l.fileOff += int64(len(buf))
	l.blockOff = 0
	return nil
}

// Sync melakukan fsync segmen aktif. Group commit: caller pertama (leader)
// mem-fsync seluruh data yang sudah tertulis; caller berikutnya yang datanya
// sudah tercakup dalam fsync itu langsung pulang tanpa fsync kedua.
func (l *Log) Sync() error {
	l.syncMu.Lock()
	defer l.syncMu.Unlock()
	l.writeMu.Lock()
	target := l.fileOff
	l.writeMu.Unlock()
	if target <= l.syncedOff {
		return nil // sudah tercakup fsync sebelumnya
	}
	if l.segFile == nil {
		return nil
	}
	if err := l.segFile.Sync(); err != nil {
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

// Close men-sync lalu menutup segmen.
func (l *Log) Close() error {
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
	return nil
}
