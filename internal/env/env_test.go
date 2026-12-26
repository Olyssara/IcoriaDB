package env

import (
	"strings"
	"testing"
	"time"
)

func TestSimEnv_randDenganSeedSama_hasilIdentik(t *testing.T) {
	a, b := NewSim(42), NewSim(42)
	for i := 0; i < 100; i++ {
		if a.Rand().Int63() != b.Rand().Int63() {
			t.Fatalf("urutan rand beda pada iterasi %d", i)
		}
	}
}

func TestSimEnv_seedBeda_hasilBeda(t *testing.T) {
	a, b := NewSim(1), NewSim(2)
	if a.Rand().Int63() == b.Rand().Int63() {
		t.Fatal("seed beda tapi hasil sama")
	}
}

func TestSimClock_sleepMemajukanWaktuVirtual(t *testing.T) {
	c := NewSimClock()
	t0 := c.Now()
	c.Sleep(5 * time.Second)
	if d := c.Since(t0); d != 5*time.Second {
		t.Fatalf("sejak = %v, mau 5s", d)
	}
	if got := (<-c.After(2 * time.Second)).Sub(c.Now()); got != 0 {
		t.Fatalf("After harus sudah sampai: sisa %v", got)
	}
}

func TestRealEnv_buggify_selaluFalse(t *testing.T) {
	e, err := NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if e.Buggify("apa_saja") {
			t.Fatal("buggify aktif di produksi")
		}
	}
}

func TestSimEnv_buggify_probSatu_selaluAktif_probNol_selaluMati(t *testing.T) {
	e := NewSim(7)
	e.EnableBuggify("selalu", 1.0)
	e.EnableBuggify("tidak", 0.0)
	if !e.Buggify("selalu") {
		t.Fatal("peluang 1 harus aktif")
	}
	if e.Buggify("tidak") {
		t.Fatal("peluang 0 harus mati")
	}
}

func TestRealEnv_goroutineSelesai_waitLulus(t *testing.T) {
	e, err := NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	e.Go(func() { close(done) })
	if err := e.WaitTimeout(2 * time.Second); err != nil {
		t.Fatalf("wait: %v", err)
	}
	select {
	case <-done:
	default:
		t.Fatal("goroutine belum selesai padahal wait lulus")
	}
}

func TestRealEnv_goroutineMenggantung_waitTimeoutError(t *testing.T) {
	e, err := NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	e.Go(func() { <-stop })
	if err := e.WaitTimeout(50 * time.Millisecond); err == nil {
		t.Fatal("wait harus error saat ada goroutine menggantung")
	} else if !strings.Contains(err.Error(), "goroutine-1") {
		t.Fatalf("error harus menyebut goroutine aktif: %v", err)
	}
	close(stop) // bereskan agar tidak bocor di test sendiri
}
