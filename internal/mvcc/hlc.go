// Package mvcc menyediakan fondasi transaksi dan versi MVCC: timestamp
// hibrida (HLC), versi baris, dan snapshot.
package mvcc

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
)

const (
	// LogicalBits adalah jumlah bit counter logis pada Timestamp.
	LogicalBits = 16
	// PhysicalBits adalah jumlah bit milidetik fisik pada Timestamp.
	PhysicalBits = 64 - LogicalBits
	// MaxPhysicalMillis adalah nilai fisik terbesar yang dapat direpresentasikan.
	MaxPhysicalMillis uint64 = (1 << PhysicalBits) - 1
	// MaxLogical adalah nilai counter logis terbesar.
	MaxLogical uint16 = (1 << LogicalBits) - 1
	// DefaultMaxOffset adalah batas maju jam remote relatif terhadap jam lokal.
	DefaultMaxOffset = 5 * time.Second
)

var (
	// ErrClockOverflow menandai timestamp yang tidak dapat direpresentasikan lagi.
	ErrClockOverflow = errors.New("mvcc: timestamp HLC melampaui batas")
	// ErrRemoteTooFarAhead menandai timestamp remote yang terlalu jauh di depan jam lokal.
	ErrRemoteTooFarAhead = errors.New("mvcc: timestamp remote melampaui batas selisih jam")
	// ErrInvalidMaxOffset menandai konfigurasi batas selisih jam negatif.
	ErrInvalidMaxOffset = errors.New("mvcc: max offset tidak boleh negatif")
)

// Timestamp adalah hybrid logical clock 64-bit: 48 bit milidetik Unix
// diikuti 16 bit counter logis. Urutan numerik sama dengan urutan HLC.
type Timestamp uint64

// MakeTimestamp menyusun Timestamp dari komponen fisik dan logis.
func MakeTimestamp(physicalMillis uint64, logical uint16) (Timestamp, error) {
	if physicalMillis > MaxPhysicalMillis {
		return 0, fmt.Errorf("%w: fisik %d", ErrClockOverflow, physicalMillis)
	}
	return packTimestamp(physicalMillis, logical), nil
}

// Physical mengembalikan komponen milidetik Unix.
func (t Timestamp) Physical() uint64 {
	return uint64(t) >> LogicalBits
}

// Logical mengembalikan counter logis.
func (t Timestamp) Logical() uint16 {
	return uint16(uint64(t) & uint64(MaxLogical))
}

// WallTime mengembalikan komponen fisik sebagai waktu UTC.
func (t Timestamp) WallTime() time.Time {
	return time.UnixMilli(int64(t.Physical())).UTC()
}

// String merender timestamp sebagai "<fisik>.<logis>".
func (t Timestamp) String() string {
	return fmt.Sprintf("%d.%d", t.Physical(), t.Logical())
}

func packTimestamp(physical uint64, logical uint16) Timestamp {
	return Timestamp(physical<<LogicalBits | uint64(logical))
}

// Clock menghasilkan Timestamp HLC yang monoton dan thread-safe.
type Clock struct {
	mu              sync.Mutex
	clk             env.Clock
	last            Timestamp
	maxOffsetMillis uint64
}

// NewClock membuat Clock dengan batas maju jam remote DefaultMaxOffset.
// Jika clk nil, dipakai env.RealClock.
func NewClock(clk env.Clock) *Clock {
	if clk == nil {
		clk = env.RealClock{}
	}
	return &Clock{
		clk:             clk,
		maxOffsetMillis: uint64(DefaultMaxOffset / time.Millisecond),
	}
}

// NewClockWithMaxOffset membuat Clock dengan batas selisih jam tertentu.
// maxOffset 0 menonaktifkan pemeriksaan selisih jam remote.
func NewClockWithMaxOffset(clk env.Clock, maxOffset time.Duration) (*Clock, error) {
	if maxOffset < 0 {
		return nil, ErrInvalidMaxOffset
	}
	if clk == nil {
		clk = env.RealClock{}
	}
	return &Clock{
		clk:             clk,
		maxOffsetMillis: uint64(maxOffset / time.Millisecond),
	}, nil
}

// Now menghasilkan timestamp untuk event lokal dan memajukan state HLC.
func (c *Clock) Now() (Timestamp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	wall, err := c.wallMillis()
	if err != nil {
		return 0, err
	}
	lastPhysical := c.last.Physical()
	if wall > lastPhysical {
		ts := packTimestamp(wall, 0)
		c.last = ts
		return ts, nil
	}
	ts, err := nextLogical(lastPhysical, c.last.Logical())
	if err != nil {
		return 0, err
	}
	c.last = ts
	return ts, nil
}

// Receive menggabungkan timestamp remote ke Clock lalu menghasilkan
// timestamp untuk event penerimaan. State tidak berubah bila remote
// melampaui batas selisih jam atau timestamp overflow.
func (c *Clock) Receive(remote Timestamp) (Timestamp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	wall, err := c.wallMillis()
	if err != nil {
		return 0, err
	}
	if c.maxOffsetMillis > 0 {
		limit := wall + c.maxOffsetMillis
		if limit < wall || limit > MaxPhysicalMillis {
			limit = MaxPhysicalMillis
		}
		if remote.Physical() > limit {
			return 0, fmt.Errorf("%w: remote=%s lokal=%d offset_ms=%d",
				ErrRemoteTooFarAhead, remote, wall, c.maxOffsetMillis)
		}
	}

	lastPhysical, lastLogical := c.last.Physical(), c.last.Logical()
	remotePhysical, remoteLogical := remote.Physical(), remote.Logical()

	var ts Timestamp
	switch {
	case wall > lastPhysical && wall > remotePhysical:
		ts = packTimestamp(wall, 0)
	case lastPhysical == remotePhysical:
		logical := lastLogical
		if remoteLogical > logical {
			logical = remoteLogical
		}
		ts, err = nextLogical(lastPhysical, logical)
	case lastPhysical > remotePhysical:
		ts, err = nextLogical(lastPhysical, lastLogical)
	default:
		ts, err = nextLogical(remotePhysical, remoteLogical)
	}
	if err != nil {
		return 0, err
	}
	c.last = ts
	return ts, nil
}

func (c *Clock) wallMillis() (uint64, error) {
	ms := c.clk.Now().UnixMilli()
	if ms < 0 {
		return 0, nil
	}
	if uint64(ms) > MaxPhysicalMillis {
		return 0, fmt.Errorf("%w: jam dinding %d ms", ErrClockOverflow, ms)
	}
	return uint64(ms), nil
}

func nextLogical(physical uint64, logical uint16) (Timestamp, error) {
	if logical < MaxLogical {
		return packTimestamp(physical, logical+1), nil
	}
	if physical >= MaxPhysicalMillis {
		return 0, fmt.Errorf("%w: fisik %d logis %d", ErrClockOverflow, physical, logical)
	}
	return packTimestamp(physical+1, 0), nil
}
