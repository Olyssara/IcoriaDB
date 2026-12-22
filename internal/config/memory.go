// Package config menangani anggaran memori dan profil otomatis S/M/L
// (docs/PERFORMANCE_MEMORY.md).
package config

import (
	"math"
	"os"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

const (
	mebibyte int64 = 1 << 20
	gibibyte int64 = 1 << 30
	// Nilai batas cgroup v1 mendekati MaxInt64 berarti tidak dibatasi.
	cgroupUnlimitedThreshold int64 = 1 << 60
)

// Profile kelas ukuran node berdasar RAM yang tersedia.
type Profile string

const (
	// ProfileS untuk node kecil (<= 1 GiB).
	ProfileS Profile = "S"
	// ProfileM untuk node menengah (> 1 GiB hingga 8 GiB).
	ProfileM Profile = "M"
	// ProfileL untuk node besar (> 8 GiB).
	ProfileL Profile = "L"
)

// MemoryBudget parameter memori turunan profil otomatis.
type MemoryBudget struct {
	Profile           Profile
	TotalRAMBytes     int64
	MemoryLimitBytes  int64 // target GOMEMLIMIT (~85% TotalRAMBytes)
	MemTableSize      int64
	MemTableCount     int
	BlockCacheBytes   int64
	MaxConnections    int
	CompactionWorkers int
}

// AutoMemoryBudget menurunkan profil S/M/L dari total RAM (byte) sesuai
// tabel docs/PERFORMANCE_MEMORY.md. Rentang 1-2 GiB masuk profil M.
func AutoMemoryBudget(totalRAM int64) (MemoryBudget, error) {
	if totalRAM <= 0 {
		return MemoryBudget{}, errs.New("IC6002", "total RAM harus positif", nil)
	}
	b := MemoryBudget{
		TotalRAMBytes:    totalRAM,
		MemoryLimitBytes: percentOf(totalRAM, 85),
	}
	switch {
	case totalRAM <= gibibyte:
		b.Profile = ProfileS
		b.MemTableSize = 16 * mebibyte
		if totalRAM <= 512*mebibyte {
			b.MemTableSize = 8 * mebibyte
		}
		b.MemTableCount = 2
		b.BlockCacheBytes = percentOf(totalRAM, 25)
		b.MaxConnections = 100
		b.CompactionWorkers = 1
	case totalRAM <= 8*gibibyte:
		b.Profile = ProfileM
		b.MemTableSize = 64 * mebibyte
		if totalRAM <= 4*gibibyte {
			b.MemTableSize = 32 * mebibyte
		}
		b.MemTableCount = 2
		b.BlockCacheBytes = percentOf(totalRAM, 35)
		b.MaxConnections = 300
		b.CompactionWorkers = 2
	default:
		b.Profile = ProfileL
		b.MemTableSize = 128 * mebibyte
		b.MemTableCount = 3
		b.BlockCacheBytes = percentOf(totalRAM, 40)
		b.MaxConnections = 1000
		b.CompactionWorkers = 4
	}
	return b, nil
}

// ApplyGOMEMLIMIT menerapkan target MemoryLimitBytes ke runtime Go dan
// mengembalikan batas sebelumnya. Nilai <= 0 dilewati.
func ApplyGOMEMLIMIT(b MemoryBudget) int64 {
	if b.MemoryLimitBytes <= 0 {
		return debug.SetMemoryLimit(-1)
	}
	return debug.SetMemoryLimit(b.MemoryLimitBytes)
}

// DetectTotalRAM membaca batas RAM Linux yang sadar cgroup (v2 lalu v1),
// jatuh kembali ke MemTotal di /proc/meminfo, dan mengembalikan nilai terkecil
// yang terdeteksi.
func DetectTotalRAM() (int64, error) {
	var phys, cg int64
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		if v, ok := parseMeminfo(string(raw)); ok {
			phys = v
		}
	}
	if raw, err := os.ReadFile("/sys/fs/cgroup/memory.max"); err == nil {
		if v, ok := parseCgroupLimit(string(raw)); ok {
			cg = v
		}
	} else if raw, err := os.ReadFile("/sys/fs/cgroup/memory/memory.limit_in_bytes"); err == nil {
		if v, ok := parseCgroupLimit(string(raw)); ok {
			cg = v
		}
	}
	switch {
	case phys > 0 && cg > 0:
		if cg < phys {
			return cg, nil
		}
		return phys, nil
	case cg > 0:
		return cg, nil
	case phys > 0:
		return phys, nil
	default:
		return 0, errs.New("IC6002", "tidak dapat mendeteksi total RAM", nil)
	}
}

func percentOf(total int64, pct int64) int64 {
	return (total/100)*pct + ((total%100)*pct)/100
}

func parseCgroupLimit(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 || v >= cgroupUnlimitedThreshold {
		return 0, false
	}
	return v, true
}

func parseMeminfo(raw string) (int64, bool) {
	for _, line := range strings.Split(raw, "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, false
		}
		kib, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || kib <= 0 || kib > math.MaxInt64/1024 {
			return 0, false
		}
		return kib * 1024, true
	}
	return 0, false
}
