package mvcc

import (
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
)

type fixedClock struct {
	t time.Time
}

func (f fixedClock) Now() time.Time                  { return f.t }
func (f fixedClock) Since(t time.Time) time.Duration { return f.t.Sub(t) }
func (f fixedClock) Sleep(d time.Duration)           {}
func (f fixedClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	ch <- f.t.Add(d)
	close(ch)
	return ch
}

func TestMakeTimestamp_batasKomponen(t *testing.T) {
	cases := []struct {
		name     string
		physical uint64
		logical  uint16
		wantErr  bool
	}{
		{"nol", 0, 0, false},
		{"biasa", 123456, 7, false},
		{"logis maksimum", 42, MaxLogical, false},
		{"fisik maksimum", MaxPhysicalMillis, MaxLogical, false},
		{"fisik di luar batas", MaxPhysicalMillis + 1, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, err := MakeTimestamp(tc.physical, tc.logical)
			if tc.wantErr {
				if !errors.Is(err, ErrClockOverflow) {
					t.Fatalf("err = %v, mau ErrClockOverflow", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if ts.Physical() != tc.physical || ts.Logical() != tc.logical {
				t.Fatalf("hasil = %d.%d, mau %d.%d",
					ts.Physical(), ts.Logical(), tc.physical, tc.logical)
			}
			if got := ts.WallTime(); got.UnixMilli() != int64(tc.physical) {
				t.Fatalf("WallTime = %v, mau %d ms", got, tc.physical)
			}
		})
	}
}

func TestTimestamp_urutanNumerikMengikutiHLC(t *testing.T) {
	a, _ := MakeTimestamp(100, 5)
	b, _ := MakeTimestamp(100, 6)
	c, _ := MakeTimestamp(101, 0)
	if !(a < b && b < c) {
		t.Fatalf("urutan salah: %d, %d, %d", a, b, c)
	}
	if got := b.String(); got != "100.6" {
		t.Fatalf("String = %q", got)
	}
}

func TestClock_now_monotonikSaatJamDiamAtauMundur(t *testing.T) {
	sim := env.NewSim(1)
	sim.Advance(1000 * time.Millisecond)
	c := NewClock(sim.Clock())

	first, err := c.Now()
	if err != nil {
		t.Fatal(err)
	}
	if first.Physical() != 1000 || first.Logical() != 0 {
		t.Fatalf("pertama = %s, mau 1000.0", first)
	}
	second, err := c.Now()
	if err != nil {
		t.Fatal(err)
	}
	if second.Physical() != 1000 || second.Logical() != 1 {
		t.Fatalf("kedua = %s, mau 1000.1", second)
	}

	sim.Advance(-500 * time.Millisecond)
	third, err := c.Now()
	if err != nil {
		t.Fatal(err)
	}
	if third <= second || third.Physical() != 1000 || third.Logical() != 2 {
		t.Fatalf("saat jam mundur = %s, mau 1000.2", third)
	}

	sim.Advance(2500 * time.Millisecond)
	fourth, err := c.Now()
	if err != nil {
		t.Fatal(err)
	}
	if fourth.Physical() != 3000 || fourth.Logical() != 0 {
		t.Fatalf("setelah jam maju = %s, mau 3000.0", fourth)
	}
}

func TestClock_receive_menggabungkanRemoteDanLokal(t *testing.T) {
	sim := env.NewSim(2)
	sim.Advance(1000 * time.Millisecond)
	c := NewClock(sim.Clock())

	if _, err := c.Now(); err != nil {
		t.Fatal(err)
	}
	remote, _ := MakeTimestamp(1500, 5)
	got, err := c.Receive(remote)
	if err != nil {
		t.Fatal(err)
	}
	if got.Physical() != 1500 || got.Logical() != 6 {
		t.Fatalf("receive remote = %s, mau 1500.6", got)
	}
	now, err := c.Now()
	if err != nil {
		t.Fatal(err)
	}
	if now.Physical() != 1500 || now.Logical() != 7 {
		t.Fatalf("now setelah receive = %s, mau 1500.7", now)
	}

	samePhysical, _ := MakeTimestamp(1500, 2)
	got, err = c.Receive(samePhysical)
	if err != nil {
		t.Fatal(err)
	}
	if got.Physical() != 1500 || got.Logical() != 8 {
		t.Fatalf("receive fisik sama = %s, mau 1500.8", got)
	}

	sim.Advance(500 * time.Millisecond)
	now, err = c.Now()
	if err != nil {
		t.Fatal(err)
	}
	if now.Physical() != 1500 || now.Logical() != 9 {
		t.Fatalf("now setelah jam maju = %s, mau 1500.9", now)
	}
	sim.Advance(500 * time.Millisecond)
	remoteSameWall, _ := MakeTimestamp(2000, 9)
	got, err = c.Receive(remoteSameWall)
	if err != nil {
		t.Fatal(err)
	}
	if got.Physical() != 2000 || got.Logical() != 10 {
		t.Fatalf("receive jam sama = %s, mau 2000.10", got)
	}
}

func TestClock_receive_remoteTerlaluJauhMenolakTanpaMengubahState(t *testing.T) {
	sim := env.NewSim(3)
	sim.Advance(1000 * time.Millisecond)
	c := NewClock(sim.Clock())

	tooFar, _ := MakeTimestamp(1000+uint64(DefaultMaxOffset/time.Millisecond)+1, 0)
	if _, err := c.Receive(tooFar); !errors.Is(err, ErrRemoteTooFarAhead) {
		t.Fatalf("err = %v, mau ErrRemoteTooFarAhead", err)
	}
	got, err := c.Now()
	if err != nil {
		t.Fatal(err)
	}
	if got.Physical() != 1000 || got.Logical() != 0 {
		t.Fatalf("state berubah setelah penolakan: %s", got)
	}

	atLimit, _ := MakeTimestamp(1000+uint64(DefaultMaxOffset/time.Millisecond), 0)
	got, err = c.Receive(atLimit)
	if err != nil {
		t.Fatal(err)
	}
	if got.Physical() != atLimit.Physical() || got.Logical() != 1 {
		t.Fatalf("receive tepat di batas = %s, mau %d.1", got, atLimit.Physical())
	}
}

func TestClock_receive_overflowLogisMenaikkanFisik(t *testing.T) {
	sim := env.NewSim(4)
	sim.Advance(time.Second)
	c, err := NewClockWithMaxOffset(sim.Clock(), 0)
	if err != nil {
		t.Fatal(err)
	}
	remote, _ := MakeTimestamp(3000, MaxLogical)
	got, err := c.Receive(remote)
	if err != nil {
		t.Fatal(err)
	}
	if got.Physical() != 3001 || got.Logical() != 0 {
		t.Fatalf("overflow logis = %s, mau 3001.0", got)
	}
}

func TestClock_overflowFisikErrorTanpaMengubahState(t *testing.T) {
	sim := env.NewSim(5)
	c, err := NewClockWithMaxOffset(sim.Clock(), 0)
	if err != nil {
		t.Fatal(err)
	}
	remote, _ := MakeTimestamp(MaxPhysicalMillis, MaxLogical)
	if _, err := c.Receive(remote); !errors.Is(err, ErrClockOverflow) {
		t.Fatalf("err = %v, mau ErrClockOverflow", err)
	}
	now, err := c.Now()
	if err != nil {
		t.Fatal(err)
	}
	// State awal tetap di fisik 0 (Now pertama pada epoch menghasilkan 0.1),
	// bukan melompat ke MaxPhysicalMillis.
	if now.Physical() != 0 || now.Logical() != 1 {
		t.Fatalf("state berubah setelah overflow: %s", now)
	}
}

func TestClock_jamSebelumEpochDianggapNol(t *testing.T) {
	c := NewClock(fixedClock{t: time.Unix(-5, 0).UTC()})
	// 5 detik sebelum epoch = -5000 ms, harus dijepit ke 0.
	if _, err := MakeTimestamp(0, 0); err != nil {
		t.Fatal(err)
	}
	ts, err := c.Now()
	if err != nil {
		t.Fatal(err)
	}
	if ts.Physical() != 0 {
		t.Fatalf("fisik = %d, mau 0", ts.Physical())
	}
}

func TestNewClockWithMaxOffset_negatifError(t *testing.T) {
	if _, err := NewClockWithMaxOffset(env.NewSimClock(), -time.Millisecond); !errors.Is(err, ErrInvalidMaxOffset) {
		t.Fatalf("err = %v, mau ErrInvalidMaxOffset", err)
	}
}

func TestClock_acakTerhadapModelSelaluMonoton(t *testing.T) {
	sim := env.NewSim(99)
	c, err := NewClockWithMaxOffset(sim.Clock(), 0)
	if err != nil {
		t.Fatal(err)
	}
	rnd := env.NewRand(99)
	var last Timestamp
	wallMs := uint64(0)
	for i := 0; i < 2000; i++ {
		switch rnd.Intn(5) {
		case 0:
			delta := time.Duration(rnd.Intn(5000)) * time.Millisecond
			sim.Advance(delta)
			wallMs += uint64(delta / time.Millisecond)
			ts, err := c.Now()
			if err != nil {
				t.Fatal(err)
			}
			checkMonotonic(t, i, last, ts, wallMs)
			last = ts
		case 1:
			backMs := uint64(rnd.Intn(3000))
			if backMs > wallMs {
				backMs = wallMs
			}
			sim.Advance(-time.Duration(backMs) * time.Millisecond)
			wallMs -= backMs
			ts, err := c.Now()
			if err != nil {
				t.Fatal(err)
			}
			checkMonotonic(t, i, last, ts, wallMs)
			last = ts
		default:
			remotePhys := uint64(rnd.Intn(20000))
			remoteLog := uint16(rnd.Intn(100))
			remote, err := MakeTimestamp(remotePhys, remoteLog)
			if err != nil {
				t.Fatal(err)
			}
			ts, err := c.Receive(remote)
			if err != nil {
				t.Fatal(err)
			}
			checkMonotonic(t, i, last, ts, wallMs)
			if ts.Physical() < remotePhys {
				t.Fatalf("iter %d: %s < remote %s", i, ts, remote)
			}
			last = ts
		}
	}
}

func checkMonotonic(t *testing.T, iter int, last, ts Timestamp, wallMs uint64) {
	t.Helper()
	if ts <= last {
		t.Fatalf("iter %d: timestamp tidak naik: %s -> %s", iter, last, ts)
	}
	if ts.Physical() < wallMs {
		t.Fatalf("iter %d: fisik %d < jam %d", iter, ts.Physical(), wallMs)
	}
}

func TestClock_konkurenNowDanReceive_unikDanMonoton(t *testing.T) {
	fixed := fixedClock{t: time.UnixMilli(5000).UTC()}
	c, err := NewClockWithMaxOffset(fixed, 0)
	if err != nil {
		t.Fatal(err)
	}
	const goroutines = 8
	const perGoroutine = 1000
	results := make([][]Timestamp, goroutines)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			out := make([]Timestamp, 0, perGoroutine)
			for i := 0; i < perGoroutine; i++ {
				var ts Timestamp
				var err error
				if i%4 == 0 {
					remote, _ := MakeTimestamp(4000+uint64(i%100), uint16(i%50))
					ts, err = c.Receive(remote)
				} else {
					ts, err = c.Now()
				}
				if err != nil {
					t.Errorf("goroutine %d iter %d: %v", idx, i, err)
					return
				}
				out = append(out, ts)
			}
			results[idx] = out
		}(g)
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	all := make([]Timestamp, 0, goroutines*perGoroutine)
	for _, r := range results {
		all = append(all, r...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	for i := 1; i < len(all); i++ {
		if all[i] <= all[i-1] {
			t.Fatalf("timestamp duplikat/tidak terurut pada indeks %d: %s, %s", i, all[i-1], all[i])
		}
	}
	if all[0].Physical() < 5000 {
		t.Fatalf("timestamp pertama %s di bawah jam lokal 5000", all[0])
	}
}

func TestNewClock_nilMemakaiJamNyata(t *testing.T) {
	c := NewClock(nil)
	ts, err := c.Now()
	if err != nil {
		t.Fatal(err)
	}
	if ts == 0 {
		t.Fatal("timestamp nyata tidak boleh nol")
	}
}
