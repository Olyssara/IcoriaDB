package sstable

import (
	"encoding/binary"
	"testing"
)

// FuzzSSTable_decodeBlock: blok acak tidak boleh panic; bila CRC cocok,
// iterator tidak boleh menghasilkan kunci yang tidak naik.
func FuzzSSTable_decodeBlock(f *testing.F) {
	// seed: blok valid dua entri
	var bb blockBuilder
	_ = bb.add([]byte("aaa"), []byte("v1"))
	_ = bb.add([]byte("aab"), []byte("v2"))
	f.Add(appendBlock(bb.finish()))
	f.Add([]byte{})
	f.Add([]byte{0, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, raw []byte) {
		payload, err := decodeBlock(raw)
		if err != nil {
			return
		}
		it, err := newBlockIter(payload)
		if err != nil {
			return
		}
		defer it.release()
		if !it.seekFirst() {
			return
		}
		prev := append([]byte(nil), it.Key()...)
		for it.Next() {
			if string(it.Key()) <= string(prev) {
				t.Fatalf("kunci tidak naik pada blok valid")
			}
			prev = append(prev[:0], it.Key()...)
		}
	})
}

// FuzzSSTable_decodeFooter: footer acak tidak boleh panic.
func FuzzSSTable_decodeFooter(f *testing.F) {
	foot := make([]byte, 0, footerSize)
	foot = EncodeFooter(foot, BlockHandle{7, 8}, BlockHandle{9, 10}, 42)
	f.Add(foot)
	f.Add([]byte{1, 2, 3})
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) >= footerSize {
			_, _, _, _ = DecodeFooter(b)
		}
	})
}

// seed tambahan: layout kunci internal — ts_inv big-endian, kind di akhir.
func TestSSTable_makeIKey_layout(t *testing.T) {
	k := makeIKey("u", 5, kindValue)
	if len(k) != 10 {
		t.Fatalf("len = %d", len(k))
	}
	if binary.BigEndian.Uint64(k[1:9]) != ^uint64(5) {
		t.Fatal("ts_inv bukan ^ts big-endian")
	}
	if k[9] != kindValue {
		t.Fatal("kind bukan di posisi akhir")
	}
}
