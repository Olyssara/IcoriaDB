package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/Olyssara/IcoriaDB/internal/config"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/engine"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	sql "github.com/Olyssara/IcoriaDB/internal/sql"
	"github.com/Olyssara/IcoriaDB/internal/txn"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/kv"
)

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func ensureDataDir(dir string) error {
	if dir == "" {
		return errs.New("IC2004", "direktori data wajib diisi (--data)", nil)
	}
	st, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return errs.New("IC1004", "direktori data tidak ditemukan: "+dir, nil)
		}
		return errs.Wrap(err, "IC1004", "stat direktori data")
	}
	if !st.IsDir() {
		return errs.New("IC1004", "path data bukan direktori: "+dir, nil)
	}
	return nil
}

func reportErr(stderr io.Writer, err error) int {
	_, _ = fmt.Fprintln(stderr, "error:", err)
	return 1
}

func runEncrypt(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("encrypt", stderr)
	dataDir := fs.String("data", "", "direktori data database")
	keyFile := fs.String("key-file", "", "file master key (0400, di luar data dir)")
	blobThreshold := fs.Int("blob-threshold", 0, "ambang blob (0 = tetap inline)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *blobThreshold < 0 {
		return reportErr(stderr, errs.New("IC2004", "BlobThresholdBytes tidak boleh negatif", nil))
	}
	if err := ensureDataDir(*dataDir); err != nil {
		return reportErr(stderr, err)
	}
	key, err := loadMasterKey(keyPathFlag(*keyFile), *dataDir)
	if err != nil {
		return reportErr(stderr, err)
	}
	defer zeroBytes(key)
	db, err := kv.Open(*dataDir, &kv.Options{
		MasterKey:               key,
		AllowPlaintextMigration: true,
		BlobThresholdBytes:      *blobThreshold,
		SyncAlways:              true,
	})
	if err != nil {
		return reportErr(stderr, err)
	}
	if err := db.EncryptAtRest(); err != nil {
		_ = db.Close()
		return reportErr(stderr, err)
	}
	if err := db.Close(); err != nil {
		return reportErr(stderr, err)
	}
	_, _ = fmt.Fprintln(stdout, "migrasi enkripsi selesai:", *dataDir)
	return 0
}

func runEncryption(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "status" {
		_, _ = fmt.Fprintln(stderr, "pemakaian: icoriadb encryption status --data <dir> [--json]")
		return 2
	}
	fs := newFlagSet("encryption status", stderr)
	dataDir := fs.String("data", "", "direktori data database")
	asJSON := fs.Bool("json", false, "keluaran JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if err := ensureDataDir(*dataDir); err != nil {
		return reportErr(stderr, err)
	}
	osfs, err := vfs.NewOS(*dataDir)
	if err != nil {
		return reportErr(stderr, errs.Wrap(err, "IC1004", "buka data dir"))
	}
	rep, err := engine.InspectEncryption(osfs)
	if err != nil {
		return reportErr(stderr, err)
	}
	if *asJSON {
		out := struct {
			DataDir           string   `json:"data_dir"`
			Mode              string   `json:"mode"`
			ManifestName      string   `json:"manifest_name"`
			ManifestEncrypted bool     `json:"manifest_encrypted"`
			WALTotal          int      `json:"wal_total"`
			WALEncrypted      int      `json:"wal_encrypted"`
			SSTTotal          int      `json:"sst_total"`
			SSTEncrypted      int      `json:"sst_encrypted"`
			BlobTotal         int      `json:"blob_total"`
			BlobEncrypted     int      `json:"blob_encrypted"`
			AllEncrypted      bool     `json:"all_encrypted"`
			Plaintext         []string `json:"plaintext"`
		}{
			DataDir: *dataDir, Mode: string(config.EncryptionRequired),
			ManifestName: rep.ManifestName, ManifestEncrypted: rep.ManifestEncrypted,
			WALTotal: rep.WALTotal, WALEncrypted: rep.WALEncrypted,
			SSTTotal: rep.SSTTotal, SSTEncrypted: rep.SSTEncrypted,
			BlobTotal: rep.BlobTotal, BlobEncrypted: rep.BlobEncrypted,
			AllEncrypted: rep.AllEncrypted(), Plaintext: rep.Plaintext,
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			return reportErr(stderr, err)
		}
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "Data dir        : %s\n", *dataDir)
	_, _ = fmt.Fprintf(stdout, "Mode            : required (default)\n")
	manifestState := "tidak ada"
	if rep.ManifestName != "" {
		if rep.ManifestEncrypted {
			manifestState = rep.ManifestName + " (terenkripsi)"
		} else {
			manifestState = rep.ManifestName + " (plaintext)"
		}
	}
	_, _ = fmt.Fprintf(stdout, "Manifest        : %s\n", manifestState)
	_, _ = fmt.Fprintf(stdout, "WAL             : %d/%d terenkripsi\n", rep.WALEncrypted, rep.WALTotal)
	_, _ = fmt.Fprintf(stdout, "SST             : %d/%d terenkripsi\n", rep.SSTEncrypted, rep.SSTTotal)
	_, _ = fmt.Fprintf(stdout, "Blob            : %d/%d terenkripsi\n", rep.BlobEncrypted, rep.BlobTotal)
	if rep.AllEncrypted() {
		_, _ = fmt.Fprintln(stdout, "Semua file data : terenkripsi")
	} else {
		_, _ = fmt.Fprintln(stdout, "Semua file data : TIDAK (plaintext terdeteksi)")
		for _, p := range rep.Plaintext {
			_, _ = fmt.Fprintln(stdout, "  -", p)
		}
	}
	return 0
}

func runCheck(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("check", stderr)
	dataDir := fs.String("data", "", "direktori data database")
	keyFile := fs.String("key-file", "", "file master key (0400, di luar data dir)")
	verifyEnc := fs.Bool("verify-encryption", false, "wajib semua file terenkripsi dan tag AEAD valid")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := ensureDataDir(*dataDir); err != nil {
		return reportErr(stderr, err)
	}
	keyPath := keyPathFlag(*keyFile)
	if *verifyEnc && keyPath == "" {
		return reportErr(stderr, errs.New("IC7002", "check --verify-encryption memerlukan master key (--key-file atau ICORIADB_MASTER_KEY_FILE)", nil))
	}
	var kr *crypto.Keyring
	if keyPath != "" {
		key, err := loadMasterKey(keyPath, *dataDir)
		if err != nil {
			return reportErr(stderr, err)
		}
		defer zeroBytes(key)
		rnd, err := env.NewCryptoRand()
		if err != nil {
			return reportErr(stderr, errs.Wrap(err, "IC7002", "sumber acak OS"))
		}
		kr, err = crypto.NewKeyring(key, 1, rnd)
		if err != nil {
			return reportErr(stderr, err)
		}
		defer kr.Zeroize()
	}
	osfs, err := vfs.NewOS(*dataDir)
	if err != nil {
		return reportErr(stderr, errs.Wrap(err, "IC1004", "buka data dir"))
	}
	rep, err := engine.Verify(osfs, engine.VerifyOptions{
		Keyring:           kr,
		RequireEncryption: *verifyEnc,
	})
	if err != nil {
		return reportErr(stderr, err)
	}
	_, _ = fmt.Fprintf(stdout, "manifest : %s\n", rep.Manifest)
	_, _ = fmt.Fprintf(stdout, "WAL      : %d segmen valid\n", rep.WALSegments)
	_, _ = fmt.Fprintf(stdout, "SST      : %d file valid\n", rep.SSTFiles)
	_, _ = fmt.Fprintf(stdout, "Blob     : %d file valid\n", rep.BlobFiles)
	if *verifyEnc {
		_, _ = fmt.Fprintln(stdout, "verifikasi enkripsi: lulus (semua file terenkripsi, tag AEAD valid)")
	} else {
		_, _ = fmt.Fprintln(stdout, "verifikasi integritas: lulus")
	}
	return 0
}

func runStart(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("start", stderr)
	dataDir := fs.String("data", "./data", "direktori data database")
	listen := fs.String("listen", "127.0.0.1:5432", "alamat PostgreSQL listen")
	mysqlListen := fs.String("mysql-listen", "", "alamat MySQL host:port (kosong = nonaktif)")
	profile := fs.String("profile", "standard", "profil keamanan: standard|high")
	keyFile := fs.String("key-file", "", "file master key (0400, di luar data dir)")
	user := fs.String("user", "icoria", "nama pengguna bootstrap PostgreSQL dan MySQL")
	passwordFile := fs.String("password-file", "", "file password bootstrap (0400; hanya dibaca bila verifier belum ada)")
	tlsCert := fs.String("tls-cert", "", "sertifikat TLS PEM; default self-signed di config dir")
	tlsKey := fs.String("tls-key", "", "private key TLS PEM; default self-signed di config dir")
	requirePQ := fs.Bool("require-pq", false, "wajibkan TLS hybrid X25519MLKEM768")
	insecure := fs.Bool("insecure-no-encryption", false, "mode plaintext eksplisit (hanya loopback, bukan profil high)")
	idleTimeout := fs.Duration("idle-in-transaction-timeout", sql.DefaultIdleInTransactionTimeout, "batas diam transaksi (0 = nonaktif)")
	maxTxnAge := fs.Duration("max-txn-age", sql.DefaultMaxTransactionAge, "umur maksimum transaksi SQL (0 = tanpa batas)")
	txnMaxWrites := fs.Int("txn-max-writes", txn.DefaultMaxTransactionWrites, "jumlah kunci maksimum write set transaksi (0 = tanpa batas)")
	txnMaxBytes := fs.Int("txn-max-bytes", txn.DefaultMaxTransactionBytes, "byte maksimum write set transaksi (0 = tanpa batas)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	policy := config.StartPolicy{
		Mode:    config.EncryptionRequired,
		Profile: *profile,
		Listen:  *listen,
	}
	if *insecure {
		policy.Mode = config.EncryptionDisabled
	}
	warnings, err := policy.Validate()
	if err != nil {
		return reportErr(stderr, err)
	}
	if *mysqlListen != "" {
		mysqlPolicy := policy
		mysqlPolicy.Listen = *mysqlListen
		if _, err := mysqlPolicy.Validate(); err != nil {
			return reportErr(stderr, err)
		}
	}
	for _, w := range warnings {
		_, _ = fmt.Fprintln(stderr, w)
	}
	if policy.InsecureWithoutEncryption() {
		_, _ = fmt.Fprintln(stderr, "PERINGATAN: enkripsi at-rest dinonaktifkan (--insecure-no-encryption); data ditulis plaintext dan tidak aman untuk produksi")
	}
	keyPath := keyPathFlag(*keyFile)
	if policy.InsecureWithoutEncryption() {
		if keyPath != "" {
			return reportErr(stderr, errs.New("IC2004", "MasterKey/key-file tidak boleh dipakai bersama --insecure-no-encryption", nil))
		}
	} else {
		if keyPath == "" {
			return reportErr(stderr, errs.New("IC7002", "master key wajib diisi melalui --key-file", nil))
		}
	}
	if strings.TrimSpace(*user) == "" {
		return reportErr(stderr, errs.New("IC2004", "nama pengguna kosong", nil))
	}
	if *idleTimeout < 0 || *maxTxnAge < 0 || *txnMaxWrites < 0 || *txnMaxBytes < 0 {
		return reportErr(stderr, errs.New("IC2004", "batas transaksi tidak boleh negatif", nil))
	}
	if (*tlsCert == "") != (*tlsKey == "") {
		return reportErr(stderr, errs.New("IC2004", "--tls-cert dan --tls-key harus dipakai berpasangan", nil))
	}
	masterKey := []byte(nil)
	if !policy.InsecureWithoutEncryption() {
		if err := ensureDataDir(*dataDir); err != nil {
			return reportErr(stderr, err)
		}
		masterKey, err = loadMasterKey(keyPath, *dataDir)
		if err != nil {
			return reportErr(stderr, err)
		}
		defer zeroBytes(masterKey)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runPostgresServer(ctx, postgresServerOptions{
		MySQLListen: *mysqlListen,
		DataDir:     *dataDir, Listen: policy.Listen, User: *user, PasswordFile: *passwordFile,
		MasterKey: masterKey, InsecureNoEncryption: policy.InsecureWithoutEncryption(),
		TLSCert: *tlsCert, TLSKey: *tlsKey, RequirePQ: *requirePQ,
		IdleTimeout: *idleTimeout, MaxTxnAge: *maxTxnAge,
		TxnMaxWrites: *txnMaxWrites, TxnMaxBytes: *txnMaxBytes,
	}, stdout, stderr); err != nil {
		return reportErr(stderr, err)
	}
	return 0
}
