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
	}{
		{name: "WAL replay", memSize: 1 << 30, commits: 5, level: -1},
		{name: "flush manifest SST", memSize: 1, commits: 1, level: 0},
		{name: "compaction", memSize: 1, commits: 3, level: 1},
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
