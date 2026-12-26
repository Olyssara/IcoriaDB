package errs

import (
	"errors"
	"strings"
	"testing"
)

func TestErrs_katalog_konsisten(t *testing.T) {
	for code, d := range catalog {
		if d.Code != code {
			t.Errorf("%s: Def.Code = %s", code, d.Code)
		}
		if len(d.SQLState) != 5 {
			t.Errorf("%s: SQLState = %q", code, d.SQLState)
		}
		if d.MySQLNo == 0 {
			t.Errorf("%s: MySQLNo = 0", code)
		}
		if d.Msg == "" || strings.HasPrefix(d.Msg, " ") || strings.HasSuffix(d.Msg, ".") {
			t.Errorf("%s: pesan = %q (harus tanpa titik akhir)", code, d.Msg)
		}
	}
}

func TestErrs_new_dan_is(t *testing.T) {
	err := Wrap(errors.New("disk nyata penuh"), "IC1004", "menulis segmen wal 3")
	if err.SQLState != "53100" || err.MySQLNo != 1114 {
		t.Fatalf("pemetaan salah: %+v", err)
	}
	if !Is(err, "IC1004") {
		t.Fatal("Is(IC1004) harus true")
	}
	if Is(err, "IC1001") {
		t.Fatal("Is(IC1001) harus false")
	}
	// Cause terbawa untuk log server.
	if err.Cause == nil {
		t.Fatal("Cause harus terbawa untuk log server")
	}
	// Pesan yang dikirim klien tidak memuat Cause.
	if strings.Contains(err.Error(), "disk nyata penuh") {
		t.Fatal("Error() tidak boleh memuat cause ke klien")
	}
}

func TestErrs_flushBudget_kodePublik(t *testing.T) {
	d, ok := Get("IC2007")
	if !ok || d.SQLState != "54000" || d.Msg != "batas debt flush terlampaui" {
		t.Fatalf("definisi IC2007 = %+v, %t", d, ok)
	}
}

func TestErrs_kodeTakDikenal_fallbackGenerik(t *testing.T) {
	err := New("IC9999", "", nil)
	if err.SQLState != "XX000" || err.Message != "kesalahan internal" {
		t.Fatalf("fallback salah: %+v", err)
	}
}

func TestErrs_kodeInternalUmum(t *testing.T) {
	d, ok := Get("IC1000")
	if !ok || d.SQLState != "XX000" || d.Msg != "kesalahan internal" {
		t.Fatalf("definisi IC1000 = %+v, %t", d, ok)
	}
}

func TestErrs_wrapNil_nil(t *testing.T) {
	if Wrap(nil, "IC1004", "") != nil {
		t.Fatal("wrap nil harus nil")
	}
}
