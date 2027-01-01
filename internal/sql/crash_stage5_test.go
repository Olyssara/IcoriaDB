//go:build linux

package sql

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/Olyssara/IcoriaDB/kv"
)

const stage5CrashHelperEnv = "ICORIA_SQL_STAGE5_CRASH_HELPER"

func TestStage5_CrashDDL_helper(t *testing.T) {
	if os.Getenv(stage5CrashHelperEnv) != "1" {
		return
	}
	root := os.Getenv("ICORIA_SQL_CRASH_ROOT")
	db, err := kv.Open(root, &kv.Options{InsecureNoEncryption: true, SyncAlways: true})
	if err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		os.Exit(1)
	}
	catalog, err := OpenCatalog(&KVStore{DB: db})
	if err != nil {
		fmt.Fprintln(os.Stderr, "catalog:", err)
		os.Exit(1)
	}
	session, err := NewSession(catalog, &KVStore{DB: db})
	if err != nil {
		fmt.Fprintln(os.Stderr, "session:", err)
		os.Exit(1)
	}
	ctx := context.Background()
	for _, query := range []string{
		"BEGIN",
		"CREATE TABLE crash_stage5 (id INT PRIMARY KEY, nama TEXT)",
		"INSERT INTO crash_stage5 VALUES (1, 'selamat')",
		"CREATE INDEX idx_crash_stage5_nama ON crash_stage5 (nama)",
		"COMMIT",
	} {
		if _, err := session.ExecuteSQL(ctx, query, Postgres); err != nil {
			fmt.Fprintln(os.Stderr, "query:", query, err)
			os.Exit(1)
		}
	}
	if _, err := fmt.Println("committed"); err != nil {
		os.Exit(1)
	}
	_ = os.Stdout.Sync()
	select {}
}

func TestStage5_CrashDDLCommitSurvives(t *testing.T) {
	root := t.TempDir()
	// #nosec G204,G702 -- menjalankan binary uji ini dengan selector helper tetap.
	cmd := exec.Command(os.Args[0], "-test.run=^TestStage5_CrashDDL_helper$")
	cmd.Env = append(os.Environ(), stage5CrashHelperEnv+"=1", "ICORIA_SQL_CRASH_ROOT="+root)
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
	if !scanner.Scan() || scanner.Text() != "committed" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("helper belum commit: line=%q err=%v stderr=%s", scanner.Text(), scanner.Err(), stderr.String())
	}
	if err := cmd.Process.Kill(); err != nil {
		_ = cmd.Wait()
		t.Fatal(err)
	}
	waitErr := cmd.Wait()
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) || exitErr.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("helper tidak dibunuh SIGKILL: %v", waitErr)
	}

	// Kunci kv saat ini berupa file LOCK tanpa flock; SIGKILL meninggalkan
	// file yatim. Hapus penanda proses mati sebelum reopen seperti recovery
	// operator/CLI yang akan datang.
	if err := os.Remove(filepath.Join(root, "LOCK")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	db, err := kv.Open(root, &kv.Options{InsecureNoEncryption: true, SyncAlways: true})
	if err != nil {
		t.Fatalf("reopen setelah crash: %v", err)
	}
	defer func() { _ = db.Close() }()
	catalog, err := OpenCatalog(&KVStore{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	session, err := NewSession(catalog, &KVStore{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	assertSingleInt(t, session, "SELECT count(*) FROM crash_stage5", 1)
	table, ok := session.Catalog().LookupTable(QualifiedName{"public", "crash_stage5"})
	if !ok || len(table.Indexes) != 1 {
		t.Fatalf("katalog/index setelah crash = %+v ok=%v", table, ok)
	}
}
