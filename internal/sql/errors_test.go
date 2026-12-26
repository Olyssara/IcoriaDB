package sql

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/mvcc"
	"github.com/Olyssara/IcoriaDB/internal/txn"
	"github.com/Olyssara/IcoriaDB/kv"
)

func TestNormalizeError_pemetaanSentinel(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		code  string
		state string
	}{
		{"context batal", context.Canceled, "IC3013", "57014"},
		{"context timeout", context.DeadlineExceeded, "IC3014", "57014"},
		{"write conflict", txn.ErrWriteConflict, "IC2001", "40001"},
		{"serialization failure", txn.ErrSerializationFailure, "IC2001", "40001"},
		{"deadlock", txn.ErrDeadlock, "IC2002", "40P01"},
		{"lock tidak tersedia", txn.ErrLockNotAvailable, "IC2003", "55P03"},
		{"lock dilewati", txn.ErrLockSkipped, "IC2003", "55P03"},
		{"transaksi terlalu besar", txn.ErrTxnTooLarge, "IC2004", "54000"},
		{"transaksi kedaluwarsa", txn.ErrTxnExpired, "IC2005", "25006"},
		{"transaksi tertutup", txn.ErrTxnClosed, "IC2008", "25000"},
		{"isolasi tidak dikenal", txn.ErrInvalidIsolation, "IC3010", "22P02"},
		{"isolasi belum didukung", txn.ErrUnsupportedIsolation, "IC3012", "0A000"},
		{"savepoint tidak ada", txn.ErrSavepointNotFound, "IC3002", "42P01"},
		{"nama savepoint kosong", txn.ErrEmptySavepointName, "IC3001", "42601"},
		{"kunci kosong", txn.ErrEmptyKey, "IC3001", "42601"},
		{"pemilik kunci tidak valid", txn.ErrInvalidLockOwner, "IC3001", "42601"},
		{"mode kunci tidak valid", txn.ErrInvalidLockMode, "IC3001", "42601"},
		{"batas transaksi tidak valid", txn.ErrInvalidLimits, "IC3001", "42601"},
		{"key tidak ditemukan", mvcc.ErrNotFound, "IC3002", "42P01"},
		{"kv korup", kv.ErrCorruption, "IC1001", "XX001"},
		{"kv io", kv.ErrIO, "IC1004", "53100"},
		{"kv tertutup", kv.ErrClosed, "IC4002", "08006"},
		{"kv terkunci", kv.ErrLocked, "IC4002", "08006"},
		{"kv write stall", kv.ErrWriteStall, "IC6003", "53400"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeError(tc.err)
			var ie *errs.Error
			if !errors.As(got, &ie) {
				t.Fatalf("NormalizeError = %T %v, bukan *errs.Error", got, got)
			}
			if ie.Code != tc.code || ie.SQLState != tc.state {
				t.Fatalf("kode/sqlstate = %s/%s, mau %s/%s", ie.Code, ie.SQLState, tc.code, tc.state)
			}
			if !errors.Is(got, tc.err) {
				t.Fatalf("errors.Is(%v, %v) = false", got, tc.err)
			}
		})
	}
}

func TestNormalizeError_parseDenganPosisiKarakter(t *testing.T) {
	src := "SELECT '😀' FROM"
	_, err := Parse(src, Postgres)
	if err == nil {
		t.Fatal("Parse seharusnya gagal")
	}
	got := NormalizeErrorWithSource(err, src)
	var ie *errs.Error
	if !errors.As(got, &ie) {
		t.Fatalf("hasil = %T %v", got, err)
	}
	if ie.Code != "IC3001" || ie.SQLState != "42601" {
		t.Fatalf("kode = %s/%s", ie.Code, ie.SQLState)
	}
	if want := utf8.RuneCountInString(src) + 1; ie.Position != want {
		t.Fatalf("Position = %d, mau %d", ie.Position, want)
	}
	if ie.Hint == "" {
		t.Fatal("Hint parse error harus terisi")
	}
	var pe *ParseError
	if !errors.Is(got, err) || !errors.As(got, &pe) {
		t.Fatalf("error parse asli harus tetap terjangkau: %v", got)
	}

	// Tanpa sumber, posisi memakai offset byte + 1 sebagai fallback.
	fallback := NormalizeError(err)
	if !errors.As(fallback, &ie) || ie.Position != pe.Pos.Offset+1 {
		t.Fatalf("posisi fallback = %v, mau %d", ie, pe.Pos.Offset+1)
	}
}

func TestNormalizeError_mempertahankanKodeYangAda(t *testing.T) {
	base := errs.New("IC3012", "fitur uji", errors.New("penyebab"))
	got := NormalizeError(base)
	var same *errs.Error
	if !errors.As(got, &same) || same != base {
		t.Fatalf("error *errs.Error harus dikembalikan apa adanya: %T", got)
	}

	wrapped := fmt.Errorf("konteks: %w", errs.New("IC3005", "", nil))
	if got := NormalizeError(wrapped); !errors.Is(got, wrapped) {
		t.Fatalf("pembungkus *errs.Error harus dipertahankan: %T", got)
	}
	got = NormalizeError(wrapped)
	var ie *errs.Error
	if !errors.As(got, &ie) || ie.Code != "IC3005" {
		t.Fatalf("kode hilang setelah wrap: %v", got)
	}

	// Error KV dengan kode rinci di dalam dua %w mempertahankan kode asli.
	kvErr := fmt.Errorf("%w: %w", kv.ErrCorruption, errs.New("IC1002", "uji", nil))
	got = NormalizeError(kvErr)
	if !errors.As(got, &ie) || ie.Code != "IC1002" || ie.SQLState != "XX001" {
		t.Fatalf("kode kv rinci = %+v", ie)
	}
}

func TestNormalizeError_takDikenalAman(t *testing.T) {
	raw := errors.New("rahasia internal")
	got := NormalizeError(raw)
	if got == nil || !errors.Is(got, raw) {
		t.Fatalf("error asli harus menjadi Cause: %v", got)
	}
	var ie *errs.Error
	if !errors.As(got, &ie) {
		t.Fatalf("bukan *errs.Error: %T", got)
	}
	if ie.Code != "IC1000" || ie.SQLState != "XX000" || ie.Message != "kesalahan internal" {
		t.Fatalf("fallback salah: %+v", ie)
	}
	if strings.Contains(ie.Error(), "rahasia") || strings.Contains(ie.ClientString(), "rahasia") {
		t.Fatalf("pesan membocorkan cause: %q", ie.Error())
	}
	if NormalizeError(nil) != nil {
		t.Fatal("NormalizeError(nil) harus nil")
	}
}

func TestSession_errorDinormalisasi(t *testing.T) {
	store := newMemStore()
	c, err := OpenCatalog(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ApplyDDL(context.Background(), parseDDL(t, `CREATE TABLE t (id INT PRIMARY KEY)`, Postgres)...); err != nil {
		t.Fatal(err)
	}
	s, err := NewSession(c, store)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = s.ExecuteSQL(ctx, `SELECT * FROM t`, Postgres)
	if !errs.Is(err, "IC3013") || !errors.Is(err, context.Canceled) {
		t.Fatalf("context batal = %v", err)
	}

	fail := errors.New("disk rahasia gagal")
	store.failApply = fail
	_, err = s.ExecuteSQL(context.Background(), `INSERT INTO t VALUES (1)`, Postgres)
	if !errs.Is(err, "IC1000") || !errors.Is(err, fail) {
		t.Fatalf("kegagalan store = %v", err)
	}
	var ie *errs.Error
	if !errors.As(err, &ie) || ie.SQLState != "XX000" {
		t.Fatalf("SQLSTATE fallback = %+v", ie)
	}
	if strings.Contains(ie.Error(), "rahasia") {
		t.Fatalf("pesan membocorkan cause: %q", ie.Error())
	}

	_, err = s.ExecuteSQL(context.Background(), `SELECT FROM`, Postgres)
	if !errs.Is(err, "IC3001") {
		t.Fatalf("parse error = %v", err)
	}
	if !errors.As(err, &ie) || ie.Position != 8 || ie.SQLState != "42601" {
		t.Fatalf("parse error detail = %+v", ie)
	}
}
