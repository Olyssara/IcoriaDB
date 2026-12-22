package sstable

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/crc32c"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

func buildTestSST(t *testing.T, fs vfs.FS, name string, opts Options, valFn func(i int) []byte) uint64 {
	t.Helper()
	b, err := OpenBuilder(fs, name, opts)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 64; i++ {
		k := makeIKey(fmt.Sprintf("key-%04d", i), uint64(i+1), kindValue)
		if err := b.Add(k, valFn(i)); err != nil {
			b.Abort(fs, name)
			t.Fatal(err)
		}
	}
	sz, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return sz
}

func TestSSTable_zstdRoundtripAndShrinks(t *testing.T) {
	fs := vfs.NewMem()
	val := func(i int) []byte { return bytes.Repeat([]byte("abcde12345"), 25) }

	plainSize := buildTestSST(t, fs, "sst/plain.sst", Options{FileID: 1, BlockSize: 4096}, val)
	zstdSize := buildTestSST(t, fs, "sst/zstd.sst", Options{FileID: 2, BlockSize: 4096, Compression: CompressionZSTD}, val)
	if zstdSize >= plainSize {
		t.Fatalf("zstd tidak mengecilkan ukuran: zstd=%d plain=%d", zstdSize, plainSize)
	}

	r, err := OpenReader(fs, "sst/zstd.sst")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	for i := 0; i < 64; i++ {
		k := []byte(fmt.Sprintf("key-%04d", i))
		got, tomb, found, err := r.GetVisible(k, ^uint64(0))
		if err != nil || tomb || !found || !bytes.Equal(got, val(i)) {
			t.Fatalf("GetVisible(%q) = len:%d tomb:%v found:%v err:%v", k, len(got), tomb, found, err)
		}
	}
}

func TestSSTable_zstdWithEncryption(t *testing.T) {
	fs := vfs.NewMem()
	master := bytes.Repeat([]byte{0x42}, 32)
	rnd := env.NewRand(7)
	kr, err := crypto.NewKeyring(master, 1, rnd)
	if err != nil {
		t.Fatal(err)
	}
	defer kr.Zeroize()

	val := func(i int) []byte { return bytes.Repeat([]byte("rahasia-terkompresi-"), 15) }
	buildTestSST(t, fs, "sst/enc.sst", Options{
		FileID:      3,
		BlockSize:   4096,
		Keyring:     kr,
		Rnd:         rnd,
		Compression: CompressionZSTD,
	}, val)

	r, err := OpenReader(fs, "sst/enc.sst", kr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	got, tomb, found, err := r.GetVisible([]byte("key-0010"), ^uint64(0))
	if err != nil || tomb || !found || !bytes.Equal(got, val(10)) {
		t.Fatalf("GetVisible encrypted zstd gagal: len:%d tomb:%v found:%v err:%v", len(got), tomb, found, err)
	}
}

func TestSSTable_compressionValidationAndFallback(t *testing.T) {
	fs := vfs.NewMem()
	if _, err := OpenBuilder(fs, "sst/bad.sst", Options{Compression: 99}); !errs.Is(err, "IC1001") {
		t.Fatalf("kompresi tidak dikenal harus IC1001, got: %v", err)
	}

	// Blok pendek biasanya tidak mengecil dengan zstd → fallback none.
	_, used, err := compressBlock([]byte("hi"), CompressionZSTD)
	if err != nil || used != CompressionNone {
		t.Fatalf("fallback gagal: used=%d err=%v", used, err)
	}

	// Payload zstd korup dengan CRC valid harus ditolak IC1001 tanpa panic.
	bad := []byte("bukan-zstd-valid")
	raw := make([]byte, 0, len(bad)+blockTrailerSize)
	raw = append(raw, bad...)
	raw = append(raw, CompressionZSTD)
	crc := crc32c.Sum(crc32c.Checksum(bad), []byte{CompressionZSTD})
	raw = binary.LittleEndian.AppendUint32(raw, crc)
	if _, err := decodeBlock(raw); !errs.Is(err, "IC1001") {
		t.Fatalf("payload zstd korup harus IC1001, got: %v", err)
	}
}
