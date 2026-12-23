package kv

import (
	"runtime/debug"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/config"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

func TestDB_autoMemoryProfile_appliesBudgetAndGOMEMLIMIT(t *testing.T) {
	orig := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(orig)

	const ram = int64(1 << 30)
	want, err := config.AutoMemoryBudget(ram)
	if err != nil {
		t.Fatal(err)
	}
	db, err := Open("auto", &Options{InsecureNoEncryption: true,
		FS:                vfs.NewMem(),
		AutoMemoryProfile: true,
		TotalRAMBytes:     ram,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if got := debug.SetMemoryLimit(-1); got != want.MemoryLimitBytes {
		t.Fatalf("GOMEMLIMIT=%d, mau %d", got, want.MemoryLimitBytes)
	}
	if db.MemoryProfile() != string(want.Profile) || db.MemoryLimitBytes() != want.MemoryLimitBytes {
		t.Fatalf("profil=%q limit=%d, mau %q/%d", db.MemoryProfile(), db.MemoryLimitBytes(), want.Profile, want.MemoryLimitBytes)
	}
	if db.memTableSize != want.MemTableSize || db.blockCache != want.BlockCacheBytes {
		t.Fatalf("engine opts memtable=%d cache=%d, mau %d/%d",
			db.memTableSize, db.blockCache, want.MemTableSize, want.BlockCacheBytes)
	}
}

func TestDB_autoMemoryProfile_explicitValuesWin(t *testing.T) {
	orig := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(orig)

	db, err := Open("override", &Options{InsecureNoEncryption: true,
		FS:                vfs.NewMem(),
		AutoMemoryProfile: true,
		TotalRAMBytes:     1 << 30,
		MemTableSize:      12345,
		BlockCacheBytes:   6789,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if db.memTableSize != 12345 || db.blockCache != 6789 {
		t.Fatalf("override tidak dihormati: memtable=%d cache=%d", db.memTableSize, db.blockCache)
	}
}

func TestDB_autoMemoryProfile_validation(t *testing.T) {
	orig := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(orig)

	if _, err := Open("negatif", &Options{InsecureNoEncryption: true,
		FS:                vfs.NewMem(),
		AutoMemoryProfile: true,
		TotalRAMBytes:     -1,
	}); !errs.Is(err, "IC6002") {
		t.Fatalf("TotalRAMBytes negatif harus IC6002, dapat %v", err)
	}
	if _, err := Open("tanpa-auto", &Options{InsecureNoEncryption: true,
		FS:            vfs.NewMem(),
		TotalRAMBytes: 1 << 30,
	}); !errs.Is(err, "IC2004") {
		t.Fatalf("TotalRAMBytes tanpa AutoMemoryProfile harus IC2004, dapat %v", err)
	}
	before := debug.SetMemoryLimit(-1)
	if _, err := Open("gagal", &Options{
		FS:                vfs.NewMem(),
		AutoMemoryProfile: true,
		TotalRAMBytes:     1 << 30,
		MasterKey:         []byte("pendek"),
	}); err == nil {
		t.Fatal("master key pendek harus gagal")
	}
	if got := debug.SetMemoryLimit(-1); got != before {
		t.Fatalf("Open gagal mengubah GOMEMLIMIT dari %d ke %d", before, got)
	}
}
