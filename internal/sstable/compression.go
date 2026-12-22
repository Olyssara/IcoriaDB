package sstable

import (
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// maxDecompressedBlockBytes membatasi ukuran blok hasil dekompresi untuk
// mencegah bom dekompresi pada file SST rusak (LIMITS.md: batas value 64 MB).
const maxDecompressedBlockBytes = 64 << 20

var (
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
	return comp == CompressionNone || comp == CompressionZSTD
}

func validCompression(comp byte) bool { return ValidCompression(comp) }

// compressBlock mengompresi payload bila diminta. Bila hasil tidak lebih
// kecil dari payload mentah, blok dikembalikan apa adanya dengan CompressionNone.
func compressBlock(payload []byte, comp byte) ([]byte, byte, error) {
	switch comp {
	case CompressionNone:
		return payload, CompressionNone, nil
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
