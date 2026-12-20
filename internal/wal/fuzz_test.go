package wal

import (
	"bytes"
	"testing"
)

// FuzzWal_decodeRecord: decoder payload logis tidak boleh panic dan tidak
// boleh menerima input yang tidak bisa di-encode ulang (roundtrip bila
// valid). Regresi crash disimpan di testdata/fuzz/.
func FuzzWal_decodeRecord(f *testing.F) {
	// seed dari encoder asli
	f.Add(encodeRecord(&Batch{
		Seq: 7,
		Ops: []Op{
			OpPut(1, []byte("k"), []byte("v")),
			OpDelete(2, []byte("d")),
			OpRangeDelete(3, []byte("a"), []byte("z")),
			OpMerge(4, []byte("m"), []byte("+1")),
			OpCommitMark(99),
		},
	}))
	f.Add([]byte{})
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, payload []byte) {
		b, err := decodeRecord(payload)
		if err != nil {
			return // ditolak dengan error = ok, panic = tidak
		}
		// bila diterima, encode ulang harus deterministik dan decode ulang
		// harus setara
		re := encodeRecord(&b)
		b2, err := decodeRecord(re)
		if err != nil {
			t.Fatalf("decode(encode(decode(x))) gagal: %v", err)
		}
		if b2.Seq != b.Seq || len(b2.Ops) != len(b.Ops) {
			t.Fatalf("roundtrip beda: seq %d/%d ops %d/%d",
				b2.Seq, b.Seq, len(b2.Ops), len(b.Ops))
		}
		for i := range b.Ops {
			a, c := b.Ops[i], b2.Ops[i]
			if a.Kind != c.Kind || a.TableID != c.TableID ||
				!bytes.Equal(a.Key, c.Key) || !bytes.Equal(a.Value, c.Value) ||
				!bytes.Equal(a.EndKey, c.EndKey) {
				t.Fatalf("op %d berubah: %+v vs %+v", i, a, c)
			}
		}
	})
}
