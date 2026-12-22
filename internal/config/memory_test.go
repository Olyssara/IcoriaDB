package config

import (
	"runtime/debug"
	"testing"
)

func TestAutoMemoryBudget_profiles(t *testing.T) {
	cases := []struct {
		name     string
		ram      int64
		profile  Profile
		memSize  int64
		memCount int
		cachePct int64
		maxConn  int
		workers  int
	}{
		{"small-256m", 256 * mebibyte, ProfileS, 8 * mebibyte, 2, 25, 100, 1},
		{"small-512m", 512 * mebibyte, ProfileS, 8 * mebibyte, 2, 25, 100, 1},
		{"small-1g", gibibyte, ProfileS, 16 * mebibyte, 2, 25, 100, 1},
		{"med-1.5g", gibibyte + 512*mebibyte, ProfileM, 32 * mebibyte, 2, 35, 300, 2},
		{"med-4g", 4 * gibibyte, ProfileM, 32 * mebibyte, 2, 35, 300, 2},
		{"med-8g", 8 * gibibyte, ProfileM, 64 * mebibyte, 2, 35, 300, 2},
		{"large-16g", 16 * gibibyte, ProfileL, 128 * mebibyte, 3, 40, 1000, 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, err := AutoMemoryBudget(tc.ram)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if b.Profile != tc.profile || b.MemTableSize != tc.memSize || b.MemTableCount != tc.memCount ||
				b.MaxConnections != tc.maxConn || b.CompactionWorkers != tc.workers {
				t.Fatalf("got %+v", b)
			}
			if want := percentOf(tc.ram, tc.cachePct); b.BlockCacheBytes != want {
				t.Fatalf("cache=%d want=%d", b.BlockCacheBytes, want)
			}
			if want := percentOf(tc.ram, 85); b.MemoryLimitBytes != want {
				t.Fatalf("limit=%d want=%d", b.MemoryLimitBytes, want)
			}
		})
	}
}

func TestAutoMemoryBudget_invalid(t *testing.T) {
	for _, ram := range []int64{0, -1, -gibibyte} {
		if _, err := AutoMemoryBudget(ram); err == nil {
			t.Fatalf("ram=%d harus ditolak", ram)
		}
	}
}

func TestParseCgroupLimit(t *testing.T) {
	cases := []struct {
		raw  string
		want int64
		ok   bool
	}{
		{"max\n", 0, false},
		{"", 0, false},
		{"9223372036854771712\n", 0, false},
		{"-1\n", 0, false},
		{"abc\n", 0, false},
		{"536870912\n", 536870912, true},
	}
	for _, tc := range cases {
		got, ok := parseCgroupLimit(tc.raw)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("parseCgroupLimit(%q) = (%d, %v), want (%d, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParseMeminfo(t *testing.T) {
	raw := "MemFree:  1024 kB\nMemTotal:  2097152 kB\n"
	got, ok := parseMeminfo(raw)
	if !ok || got != 2*gibibyte {
		t.Fatalf("parseMeminfo = (%d, %v), want (%d, true)", got, ok, 2*gibibyte)
	}
	if _, ok := parseMeminfo("MemFree: 1024 kB\n"); ok {
		t.Fatal("tanpa MemTotal harus false")
	}
}

func TestApplyGOMEMLIMIT(t *testing.T) {
	orig := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(orig)

	const target = int64(512 * mebibyte)
	prev := ApplyGOMEMLIMIT(MemoryBudget{MemoryLimitBytes: target})
	if prev != orig {
		t.Fatalf("prev=%d want=%d", prev, orig)
	}
	if got := debug.SetMemoryLimit(-1); got != target {
		t.Fatalf("active=%d want=%d", got, target)
	}
	if got := ApplyGOMEMLIMIT(MemoryBudget{MemoryLimitBytes: 0}); got != target {
		t.Fatalf("zero budget harus tidak mengubah limit, got=%d", got)
	}
}
