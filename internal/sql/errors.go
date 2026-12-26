package sql

import (
	"context"
	"errors"
	"unicode/utf8"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/mvcc"
	"github.com/Olyssara/IcoriaDB/internal/txn"
	"github.com/Olyssara/IcoriaDB/kv"
)

// PositionIn mengembalikan posisi karakter 1-based dari error parse di dalam
// sumber SQL. Bila src kosong atau offset di luar sumber, posisi dihitung dari
// offset byte sebagai fallback. Mengembalikan 0 untuk error lain.
func (e *ParseError) PositionIn(src string) int {
	if e == nil {
		return 0
	}
	off := e.Pos.Offset
	if off < 0 {
		off = 0
	}
	if src == "" {
		return off + 1
	}
	if off > len(src) {
		off = len(src)
	}
	return utf8.RuneCountInString(src[:off]) + 1
}

// NormalizeError memetakan error dari parser, transaksi, store, dan context
// ke *errs.Error dengan kode internal serta SQLSTATE yang stabil. Error yang
// sudah berupa *errs.Error (langsung atau dalam rantai Unwrap) dipertahankan
// beserta Cause-nya; error tak dikenal dipetakan ke IC1000 (XX000) dengan
// pesan aman. Error asli tetap dapat dijangkau lewat errors.Is/As.
func NormalizeError(err error) error {
	return NormalizeErrorWithSource(err, "")
}

// NormalizeErrorWithSource seperti NormalizeError, tetapi memakai src untuk
// menghitung posisi karakter (*ParseError) yang aman dikirim ke klien.
func NormalizeErrorWithSource(err error, src string) error {
	if err == nil {
		return nil
	}
	var ie *errs.Error
	if errors.As(err, &ie) {
		return err
	}
	var pe *ParseError
	if errors.As(err, &pe) {
		out := errs.Wrap(err, "IC3001", "parse SQL gagal")
		out.Position = pe.PositionIn(src)
		out.Hint = "periksa sintaks SQL di sekitar posisi error"
		return out
	}
	switch {
	case errors.Is(err, context.Canceled):
		return errs.Wrap(err, "IC3013", "query dibatalkan")
	case errors.Is(err, context.DeadlineExceeded):
		return errs.Wrap(err, "IC3014", "statement timeout")
	case errors.Is(err, txn.ErrWriteConflict), errors.Is(err, txn.ErrSerializationFailure):
		return errs.Wrap(err, "IC2001", "konflik transaksi")
	case errors.Is(err, txn.ErrDeadlock):
		return errs.Wrap(err, "IC2002", "deadlock terdeteksi")
	case errors.Is(err, txn.ErrLockNotAvailable), errors.Is(err, txn.ErrLockSkipped):
		return errs.Wrap(err, "IC2003", "kunci tidak tersedia")
	case errors.Is(err, txn.ErrTxnTooLarge):
		return errs.Wrap(err, "IC2004", "transaksi terlalu besar")
	case errors.Is(err, txn.ErrTxnExpired):
		return errs.Wrap(err, "IC2005", "transaksi kedaluwarsa")
	case errors.Is(err, txn.ErrTxnClosed):
		return errs.Wrap(err, "IC2008", "transaksi tidak aktif")
	case errors.Is(err, txn.ErrInvalidIsolation):
		return errs.Wrap(err, "IC3010", "level isolasi tidak dikenal")
	case errors.Is(err, txn.ErrUnsupportedIsolation):
		return errs.Wrap(err, "IC3012", "level isolasi belum didukung")
	case errors.Is(err, txn.ErrSavepointNotFound), errors.Is(err, mvcc.ErrNotFound):
		return errs.Wrap(err, "IC3002", "objek tidak ditemukan")
	case errors.Is(err, txn.ErrEmptySavepointName),
		errors.Is(err, txn.ErrEmptyKey),
		errors.Is(err, txn.ErrInvalidLockOwner),
		errors.Is(err, txn.ErrInvalidLockMode),
		errors.Is(err, txn.ErrInvalidLimits):
		return errs.Wrap(err, "IC3001", "argumen tidak valid")
	case errors.Is(err, kv.ErrCorruption):
		return errs.Wrap(err, "IC1001", "data korup")
	case errors.Is(err, kv.ErrIO):
		return errs.Wrap(err, "IC1004", "kesalahan I/O")
	case errors.Is(err, kv.ErrClosed), errors.Is(err, kv.ErrLocked):
		return errs.Wrap(err, "IC4002", "database tidak tersedia")
	case errors.Is(err, kv.ErrWriteStall):
		return errs.Wrap(err, "IC6003", "timeout write stall")
	default:
		return errs.Wrap(err, "IC1000", "error internal tidak dikenal")
	}
}
