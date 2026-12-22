package sstable

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sync"
	"testing"

	blockcache "github.com/Olyssara/IcoriaDB/internal/cache"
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

func TestSSTable_encryptedBlocksCanUseCache(t *testing.T) {
	fs := vfs.NewMem()
	rnd := env.NewRand(123)
	kr, err := crypto.NewKeyring(bytes.Repeat([]byte{0x19}, 32), 1, rnd)
	if err != nil {
		t.Fatal(err)
	}
	defer kr.Zeroize()
	val := func(i int) []byte { return bytes.Repeat([]byte("secret-cached-"), 20) }
	buildTestSST(t, fs, "sst/enc-cache.sst", Options{FileID: 79, Keyring: kr, Rnd: rnd, Compression: CompressionZSTD}, val)
	r, err := OpenReader(fs, "sst/enc-cache.sst", kr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	cache := blockcache.New(1 << 20)
	r.SetBlockCache(cache, 79)
	for i := 0; i < 2; i++ {
		got, tombstone, found, err := r.GetVisible([]byte("key-0010"), ^uint64(0))
		if err != nil || tombstone || !found || !bytes.Equal(got, val(10)) {
			t.Fatalf("cached encrypted read: found=%v tombstone=%v err=%v", found, tombstone, err)
		}
	}
	if cache.Hits() == 0 {
		t.Fatal("encrypted read did not hit shared plaintext block cache")
	}
}

func TestSSTable_blockCacheReusesValidatedDataBlocks(t *testing.T) {
	fs := vfs.NewMem()
	val := func(i int) []byte { return bytes.Repeat([]byte("cached-value-"), 16) }
	buildTestSST(t, fs, "sst/cache.sst", Options{FileID: 77, BlockSize: 4096}, val)
	r, err := OpenReader(fs, "sst/cache.sst")
	if err != nil {
		t.Fatal(err)
	}
	cache := blockcache.New(1 << 20)
	if err := r.validateIndexData(); err != nil {
		t.Fatal(err)
	}
	if cache.Hits() != 0 {
		t.Fatal("metadata validation must bypass block cache")
	}
	r.SetBlockCache(cache, 77)
	key := []byte("key-0010")
	for i := 0; i < 2; i++ {
		got, tombstone, found, err := r.GetVisible(key, ^uint64(0))
		if err != nil || tombstone || !found || !bytes.Equal(got, val(10)) {
			t.Fatalf("read %d: found=%v tombstone=%v err=%v", i, found, tombstone, err)
		}
	}
	if cache.Hits() == 0 || cache.Bytes() == 0 {
		t.Fatalf("cache tidak dipakai: hits=%d bytes=%d", cache.Hits(), cache.Bytes())
	}
	firstHits := cache.Hits()
	if _, _, _, err := r.GetVisible(key, ^uint64(0)); err != nil {
		t.Fatal(err)
	}
	if cache.Hits() <= firstHits {
		t.Fatal("repeated reads must hit cached data/index blocks")
	}
}

func TestSSTable_blockCacheConcurrentReaders(t *testing.T) {
	fs := vfs.NewMem()
	val := func(i int) []byte { return bytes.Repeat([]byte("parallel-cache-"), 24) }
	buildTestSST(t, fs, "sst/concurrent.sst", Options{FileID: 78}, val)
	cache := blockcache.New(1 << 20)
	const readers = 8
	var wg sync.WaitGroup
	errs := make(chan error, readers)
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := OpenReader(fs, "sst/concurrent.sst")
			if err != nil {
				errs <- err
				return
			}
			r.SetBlockCache(cache, 78)
			defer func() { _ = r.Close() }()
			for j := 0; j < 20; j++ {
				got, tombstone, found, err := r.GetVisible([]byte("key-0032"), ^uint64(0))
				if err != nil {
					errs <- fmt.Errorf("GetVisible: %w", err)
					return
				}
				if tombstone || !found || !bytes.Equal(got, val(32)) {
					errs <- fmt.Errorf("found=%v tombstone=%v", found, tombstone)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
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
