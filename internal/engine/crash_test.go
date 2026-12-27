//go:build linux

package engine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

const crashHelperEnv = "ICORIA_CRASH_HELPER"

// crashKey menghasilkan kunci yang selalu menjadi awalan kunci berikutnya
// agar flush dan compaction setelah crash juga menguji urutan itu.
func crashKey(i int) []byte { return []byte("key-" + strings.Repeat("0", i)) }

func TestCrashSIGKILL_helper(t *testing.T) {
	if os.Getenv(crashHelperEnv) != "1" {
		return
	}
	root := os.Getenv("ICORIA_CRASH_ROOT")
	memSize, err := strconv.ParseInt(os.Getenv("ICORIA_CRASH_MEMTABLE_SIZE"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	count, err := strconv.Atoi(os.Getenv("ICORIA_CRASH_COMMITS"))
	if err != nil {
		t.Fatal(err)
	}
	fs, err := vfs.NewOS(root)
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(fs, Options{InsecureNoEncryption: true, MemTableSize: memSize, L0Trigger: 2})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= count; i++ {
		if i == 2 && os.Getenv("ICORIA_CRASH_SNAPSHOT") == "1" {
			// Dibiarkan terbuka sampai SIGKILL: compaction harus tetap jalan.
			if _, err := e.Snapshot(); err != nil {
				t.Fatal(err)
			}
		}
		b := &wal.Batch{Ops: []wal.Op{
			wal.OpPut(1, crashKey(i), []byte(fmt.Sprintf("value-%02d", i))),
		}}
		if err := e.Commit(b); err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintf(os.Stdout, "%d\n", b.Seq); err != nil {
			t.Fatal(err)
		}
	}
	select {} // Proses induk membunuh subprocess setelah semua ACK diterima.
}

func TestCrashSIGKILL_acknowledgedCommitsSurvive(t *testing.T) {
	cases := []struct {
		name    string
		memSize int64
		commits int
		level   int
		snap    string
	}{
		{name: "WAL replay", memSize: 1 << 30, commits: 5, level: -1},
		{name: "flush manifest SST", memSize: 1, commits: 1, level: 0},
		{name: "compaction", memSize: 1, commits: 3, level: 1},
		{name: "compaction saat snapshot ditahan", memSize: 1, commits: 7, level: 1, snap: "1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			// #nosec G204,G702 -- runs this test binary with a fixed test selector.
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCrashSIGKILL_helper$")
			cmd.Env = append(os.Environ(),
				crashHelperEnv+"=1",
				"ICORIA_CRASH_ROOT="+root,
				"ICORIA_CRASH_MEMTABLE_SIZE="+strconv.FormatInt(tc.memSize, 10),
				"ICORIA_CRASH_COMMITS="+strconv.Itoa(tc.commits),
				"ICORIA_CRASH_SNAPSHOT="+tc.snap,
			)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			scanner := bufio.NewScanner(stdout)
			for want := 1; want <= tc.commits; want++ {
				if !scanner.Scan() || scanner.Text() != strconv.Itoa(want) {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
					t.Fatalf("ack %d: line=%q err=%v child=%s", want, scanner.Text(), scanner.Err(), stderr.String())
				}
			}
			if err := cmd.Process.Kill(); err != nil {
				_ = cmd.Wait()
				t.Fatal(err)
			}
			waitErr := cmd.Wait()
			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) || !exitErr.Sys().(syscall.WaitStatus).Signaled() || exitErr.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("child was not SIGKILLed: wait=%v child=%s", waitErr, stderr.String())
			}

			fs, err := vfs.NewOS(root)
			if err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(fs, Options{InsecureNoEncryption: true})
			if err != nil {
				t.Fatalf("reopen after SIGKILL: %v", err)
			}
			defer func() { _ = reopened.Close() }()
			if got := reopened.Seq(); got != uint64(tc.commits) {
				t.Fatalf("recovered seq=%d, want %d", got, tc.commits)
			}
			if tc.level >= 0 && len(reopened.vs.Current().Files[tc.level]) == 0 {
				t.Fatalf("recovered files missing level %d: %+v", tc.level, reopened.vs.Current().Files)
			}
			for i := 1; i <= tc.commits; i++ {
				key := crashKey(i)
				got, found, err := reopened.Get(key)
				want := fmt.Sprintf("value-%02d", i)
				if err != nil || !found || string(got) != want {
					t.Fatalf("%q got=%q found=%v err=%v, want=%q", key, got, found, err, want)
				}
			}
		})
	}
}

// Proses anak menulis terus dengan flush/compaction latar sambil memegang dan
// melepas snapshot, sampai dibunuh pada waktu acak.
func TestCrashSIGKILL_snapshotAcak_helper(t *testing.T) {
	if os.Getenv(crashHelperEnv) != "acak" {
		return
	}
	fs, err := vfs.NewOS(os.Getenv("ICORIA_CRASH_ROOT"))
	if err != nil {
		t.Fatal(err)
	}
	real, err := env.NewReal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Open(fs, Options{
		InsecureNoEncryption: true, MemTableSize: 1 << 10, MaxFlushBytes: 8 << 10,
		L0Trigger: 2, TargetFileSize: 2 << 10, BlobThresholdBytes: 64,
		Env: real, BackgroundCompaction: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var held []*Snapshot
	for i := 1; ; i++ {
		if i%25 == 0 {
			s, err := e.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if held = append(held, s); len(held) > 3 {
				held[0].Release()
				held = held[1:]
			}
		}
		if err := e.Commit(&wal.Batch{Ops: []wal.Op{wal.OpPut(1, crashAcakKey(i), crashAcakVal(i))}}); err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintf(os.Stdout, "%d\n", i); err != nil {
			t.Fatal(err)
		}
	}
}

func crashAcakKey(i int) []byte { return crashKey(i % 37) }
func crashAcakVal(i int) []byte {
	return []byte(fmt.Sprintf("%d-%s", i, strings.Repeat("v", i%5*30)))
}

func TestCrashSIGKILL_snapshotAcak_commitTerackSelamat(t *testing.T) {
	const rounds = 8
	for r := 0; r < rounds; r++ {
		t.Run(strconv.Itoa(r), func(t *testing.T) {
			root := t.TempDir()
			// #nosec G204,G702 -- menjalankan binary uji ini dengan selector tetap.
			cmd := exec.Command(os.Args[0], "-test.run=^TestCrashSIGKILL_snapshotAcak_helper$")
			cmd.Env = append(os.Environ(), crashHelperEnv+"=acak", "ICORIA_CRASH_ROOT="+root)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// Dibunuh setelah ack ke-(200+r*61) ditambah jeda kecil, jadi
			// posisinya jatuh di titik flush/compaction yang berbeda.
			acked, killAt := 0, 200+r*61
			scanner := bufio.NewScanner(stdout)
			for scanner.Scan() {
				n, err := strconv.Atoi(scanner.Text())
				if err != nil {
					break // keluaran kerangka uji saat anak gagal
				}
				acked = n
				if n == killAt {
					time.AfterFunc(time.Duration(r)*300*time.Microsecond, func() { _ = cmd.Process.Kill() })
				}
			}
			waitErr := cmd.Wait()
			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) || exitErr.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("anak tidak mati karena SIGKILL: %v ack=%d %s", waitErr, acked, stderr.String())
			}

			fs, err := vfs.NewOS(root)
			if err != nil {
				t.Fatal(err)
			}
			e, err := Open(fs, Options{InsecureNoEncryption: true, BlobThresholdBytes: 64})
			if err != nil {
				t.Fatalf("buka setelah SIGKILL: %v", err)
			}
			defer func() { _ = e.Close() }()
			seq := int(e.Seq())
			if seq < acked {
				t.Fatalf("seq pulih %d < ack %d", seq, acked)
			}
			v := e.vs.Current()
			lower := 0
			for lvl := 1; lvl <= maxLevel; lvl++ {
				lower += len(v.Files[lvl])
			}
			if lower == 0 {
				t.Fatal("tidak ada hasil compaction sebelum crash")
			}
			// Commit tunggal per seq, jadi isi harus persis riwayat 1..seq.
			for i := seq; i > seq-37; i-- {
				got, found, err := e.Get(crashAcakKey(i))
				if err != nil || !found || !bytes.Equal(got, crashAcakVal(i)) {
					t.Fatalf("seq %d: %d byte found=%t err=%v", i, len(got), found, err)
				}
			}
			assertDiskHanyaVersiCurrent(t, fs, e.vs)
		})
	}
}
