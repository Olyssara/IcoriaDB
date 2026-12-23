package sstable

import (
	"encoding/binary"
	"sync"

	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// maxDecompressedBlockBytes membatasi ukuran blok hasil dekompresi untuk
// mencegah bom dekompresi pada file SST rusak (LIMITS.md: batas value 64 MB).
const maxDecompressedBlockBytes = 64 << 20

var (
	lz4EncPool = sync.Pool{
		New: func() any { return new(lz4.Compressor) },
	}
	zstdEncPool = sync.Pool{
		New: func() any {
			enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
			if err != nil {
				return err
			}
			return enc
		},
	}
	zstdDecPool = sync.Pool{
		New: func() any {
			dec, err := zstd.NewReader(nil,
				zstd.WithDecoderConcurrency(1),
				zstd.WithDecoderMaxMemory(maxDecompressedBlockBytes),
			)
			if err != nil {
				return err
			}
			return dec
		},
	}
)

// ValidCompression reports whether comp is supported by this format version.
func ValidCompression(comp byte) bool {
	return comp == CompressionNone || comp == CompressionLZ4 || comp == CompressionZSTD
}

func validCompression(comp byte) bool { return ValidCompression(comp) }

// compressBlock mengompresi payload bila diminta. Bila hasil tidak lebih
// kecil dari payload mentah, blok dikembalikan apa adanya dengan CompressionNone.
func compressBlock(payload []byte, comp byte) ([]byte, byte, error) {
	switch comp {
	case CompressionNone:
		return payload, CompressionNone, nil
	case CompressionLZ4:
		// Prefix ukuran asli memudahkan alokasi tepat saat dekompresi dan
		// menjaga batas keras 64 MiB. Compressor membutuhkan buffer bound.
		var bound [4]byte
		if len(payload) > maxDecompressedBlockBytes {
			return nil, 0, errs.New("IC1001", "payload terlalu besar untuk LZ4", nil)
		}
		binary.LittleEndian.PutUint32(bound[:], uint32(len(payload)))
		raw := lz4EncPool.Get().(*lz4.Compressor)
		out := make([]byte, len(bound)+lz4.CompressBlockBound(len(payload)))
		copy(out, bound[:])
		n, err := raw.CompressBlock(payload, out[len(bound):])
		lz4EncPool.Put(raw)
		if err != nil {
			return nil, 0, errs.Wrap(err, "IC1001", "kompresi LZ4 gagal")
		}
		if n == 0 || len(bound)+n >= len(payload) {
			return payload, CompressionNone, nil
		}
		return out[:len(bound)+n], CompressionLZ4, nil
	case CompressionZSTD:
		raw := zstdEncPool.Get()
		if err, ok := raw.(error); ok {
			return nil, 0, errs.Wrap(err, "IC1001", "buat encoder zstd")
		}
		enc := raw.(*zstd.Encoder)
		out := enc.EncodeAll(payload, make([]byte, 0, len(payload)))
		zstdEncPool.Put(enc)
		if len(out) >= len(payload) {
			return payload, CompressionNone, nil
		}
		return out, CompressionZSTD, nil
	default:
		return nil, 0, errs.New("IC1001", "kompresi tidak dikenal", nil)
	}
}

// decompressBlock membalik compressBlock dengan batas memori keras.
func decompressBlock(body []byte, comp byte) ([]byte, error) {
	switch comp {
	case CompressionNone:
		return body, nil
	case CompressionLZ4:
		if len(body) < 4 {
			return nil, errs.New("IC1001", "blok LZ4 terpotong", nil)
		}
		size := binary.LittleEndian.Uint32(body[:4])
		if size == 0 || size > maxDecompressedBlockBytes {
			return nil, errs.New("IC1001", "ukuran dekompresi LZ4 tidak sah", nil)
		}
		out := make([]byte, size)
		n, err := lz4.UncompressBlock(body[4:], out)
		if err != nil {
			return nil, errs.Wrap(err, "IC1001", "dekompresi LZ4 gagal")
		}
		if n != int(size) {
			return nil, errs.New("IC1001", "ukuran hasil dekompresi LZ4 tidak cocok", nil)
		}
		return out, nil
	case CompressionZSTD:
		raw := zstdDecPool.Get()
		if err, ok := raw.(error); ok {
			return nil, errs.Wrap(err, "IC1001", "buat decoder zstd")
		}
		dec := raw.(*zstd.Decoder)
		out, err := dec.DecodeAll(body, nil)
		zstdDecPool.Put(dec)
		if err != nil {
			return nil, errs.Wrap(err, "IC1001", "dekompresi zstd gagal")
		}
		if len(out) > maxDecompressedBlockBytes {
			return nil, errs.New("IC1001", "blok zstd melebihi batas memori", nil)
		}
		return out, nil
	default:
		return nil, errs.New("IC1001", "kompresi tidak dikenal", nil)
	}
}
