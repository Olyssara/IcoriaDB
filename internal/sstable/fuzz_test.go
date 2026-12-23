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
	seed := bb.finish()
	f.Add(appendBlock(seed))
	if z, err := appendBlockWith(seed, CompressionZSTD); err == nil {
		f.Add(z)
	}
	if z, err := appendBlockWith(seed, CompressionLZ4); err == nil {
		f.Add(z)
	}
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

func FuzzSSTable_newFilter(f *testing.F) {
	// seed: payload valid 1 baris
	valid := make([]byte, filterHeaderSize+64)
	valid[0] = 0x49
	valid[1] = 0x43
	valid[2] = 0x46
	valid[3] = 0x42
	valid[4] = 10
	valid[5] = 1
	f.Add(valid)
	f.Add([]byte{})
	f.Add([]byte("ICFB\x0a\x01garbage"))
	f.Fuzz(func(t *testing.T, data []byte) {
		flt, err := newFilter(data)
		if err != nil {
			return
		}
		// decoder menerima → MayContain tidak boleh panic, apapun key
		flt.MayContain(data)
		flt.MayContain(nil)
		flt.MayContain([]byte("user"))
	})
}
