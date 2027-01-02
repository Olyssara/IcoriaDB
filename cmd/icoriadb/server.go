package main

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Olyssara/IcoriaDB/internal/auth"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/errs"
	sql "github.com/Olyssara/IcoriaDB/internal/sql"
	"github.com/Olyssara/IcoriaDB/internal/txn"
	"github.com/Olyssara/IcoriaDB/internal/wire/mysql"
	pg "github.com/Olyssara/IcoriaDB/internal/wire/pg"
	"github.com/Olyssara/IcoriaDB/kv"
)

type postgresServerOptions struct {
	DataDir              string
	Listen               string
	MySQLListen          string
	User                 string
	PasswordFile         string
	MasterKey            []byte
	InsecureNoEncryption bool
	TLSCert              string
	TLSKey               string
	RequirePQ            bool
	IdleTimeout          time.Duration
	MaxTxnAge            time.Duration
	TxnMaxWrites         int
	TxnMaxBytes          int
}

var scramCRC = crc32.MakeTable(crc32.Castagnoli)

func runPostgresServer(parent context.Context, opts postgresServerOptions, stdout, stderr io.Writer) error {
	if parent == nil {
		return errs.New("IC2004", "context server nil", nil)
	}
	if opts.User == "" || len(opts.User) > 256 || strings.IndexFunc(opts.User, func(r rune) bool { return r == 0 || r < 0x20 || r == 0x7f }) >= 0 {
		return errs.New("IC2004", "nama pengguna PostgreSQL tidak valid", nil)
	}
	rnd, err := env.NewCryptoRand()
	if err != nil {
		return errs.Wrap(err, "IC7002", "sumber acak OS")
	}
	var keyringKey []byte
	if len(opts.MasterKey) > 0 {
		keyringKey = append([]byte(nil), opts.MasterKey...)
		defer zeroBytes(keyringKey)
	}
	db, err := kv.Open(opts.DataDir, &kv.Options{MasterKey: keyringKey, InsecureNoEncryption: opts.InsecureNoEncryption})
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	store := &sql.KVStore{DB: db}
	catalog, err := sql.OpenCatalog(store)
	if err != nil {
		return err
	}
	creds, err := bootstrapSCRAM(store, opts.User, opts.PasswordFile, rnd)
	if err != nil {
		return err
	}
	certPath, keyPath, err := ensureServerCertificate(opts.TLSCert, opts.TLSKey, opts.Listen, rnd)
	if err != nil {
		return err
	}
	certificate, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return errs.Wrap(err, "IC7002", "muat sertifikat TLS")
	}
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{certificate}}
	upgrade, err := pg.NewTLSUpgrade(tlsConfig, opts.RequirePQ)
	if err != nil {
		return errs.Wrap(err, "IC7002", "konfigurasi TLS PostgreSQL")
	}
	listener, err := (env.RealNet{}).Listen(opts.Listen)
	if err != nil {
		return errs.Wrap(err, "IC4002", "listen PostgreSQL")
	}
	defer func() { _ = listener.Close() }()
	var my env.Listener
	if opts.MySQLListen != "" {
		my, err = (env.RealNet{}).Listen(opts.MySQLListen)
		if err != nil {
			return errs.Wrap(err, "IC4002", "listen MySQL")
		}
		defer func() { _ = my.Close() }()
	}
	realEnv, err := env.NewReal(opts.DataDir)
	if err != nil {
		return errs.Wrap(err, "IC4002", "siapkan environment koneksi")
	}
	server, err := pg.NewServer(pg.ServerOptions{
		TLS: upgrade,
		Auth: pg.AuthOptions{
			Lookup:                func(user string) (auth.Credentials, bool) { return creds, user == opts.User },
			Rand:                  rnd,
			RequireChannelBinding: opts.RequirePQ,
		},
		Env: realEnv,
	})
	if err != nil {
		return err
	}

	var (
		mu       sync.Mutex
		active   = make(map[env.Conn]struct{})
		stopping bool
	)
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	realEnv.Go(func() {
		<-ctx.Done()
		_ = listener.Close()
		if my != nil {
			_ = my.Close()
		}
		mu.Lock()
		stopping = true
		for conn := range active {
			_ = conn.Close()
		}
		mu.Unlock()
	})
	_, _ = fmt.Fprintf(stdout, "PostgreSQL listen=%s tls=1.3 require_pq=%t user=%s\n", listener.Addr(), opts.RequirePQ, opts.User)
	accept := func(l env.Listener, serve func(env.Conn, uint32)) error {
		var acceptErr error
		for id := uint32(1); ; id++ {
			conn, err := l.Accept()
			if err != nil {
				if ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
					acceptErr = errs.Wrap(err, "IC4002", "terima koneksi SQL")
				}
				break
			}
			mu.Lock()
			if stopping || ctx.Err() != nil {
				mu.Unlock()
				_ = conn.Close()
				break
			}
			active[conn] = struct{}{}
			mu.Unlock()
			realEnv.Go(func() {
				defer func() {
					_ = conn.Close()
					mu.Lock()
					delete(active, conn)
					mu.Unlock()
				}()
				serve(conn, id)
			})
		}
		return acceptErr
	}
	newSession := func() (*sql.Session, error) {
		session, err := sql.NewSession(catalog, store)
		if err != nil {
			return nil, err
		}
		if err := session.SetTransactionConfig(sql.SessionTxnConfig{
			Limits: txn.TransactionLimits{
				MaxAge:    opts.MaxTxnAge,
				MaxWrites: opts.TxnMaxWrites,
				MaxBytes:  opts.TxnMaxBytes,
			},
			IdleTimeout: opts.IdleTimeout,
			Clock:       realEnv.Clock(),
		}); err != nil {
			return nil, err
		}
		return session, nil
	}
	var myErr error
	if my != nil {
		_, _ = fmt.Fprintf(stdout, "MySQL listen=%s tls=1.3 require_pq=%t\n", my.Addr(), opts.RequirePQ)
		realEnv.Go(func() {
			myErr = accept(my, func(conn env.Conn, id uint32) {
				raw, ok := conn.(interface{ NetConn() net.Conn })
				if !ok || raw.NetConn().SetDeadline(realEnv.Clock().Now().Add(10*time.Second)) != nil {
					return
				}
				secure, err := mysql.Handshake(conn, id, rnd, tlsConfig, opts.RequirePQ, opts.User, creds)
				if err != nil || raw.NetConn().SetDeadline(time.Time{}) != nil {
					return
				}
				session, err := newSession()
				if err == nil {
					_ = mysql.Serve(ctx, secure, session)
				}
			})
			cancel()
		})
	}
	acceptErr := accept(listener, func(conn env.Conn, _ uint32) {
		pgConn, err := server.Accept(conn)
		if err != nil {
			if !errors.Is(err, pg.ErrCancelRequest) && ctx.Err() == nil {
				_, _ = fmt.Fprintf(stderr, "koneksi PostgreSQL ditolak dari %s: %v\n", conn.RemoteAddr(), err)
			}
			return
		}
		session, err := newSession()
		if err != nil {
			return
		}
		if err := pgConn.Serve(ctx, session); err != nil && ctx.Err() == nil {
			_, _ = fmt.Fprintf(stderr, "sesi PostgreSQL %s berakhir: %v\n", conn.RemoteAddr(), err)
		}
	})
	cancel()
	if err := realEnv.WaitTimeout(10 * time.Second); err != nil {
		return errs.Wrap(err, "IC4002", "tutup sesi SQL")
	}
	if acceptErr != nil {
		return acceptErr
	}
	return myErr
}

func bootstrapSCRAM(store sql.Store, user, passwordFile string, rnd env.Rand) (auth.Credentials, error) {
	key := scramCredentialKey(user)
	data, found, err := store.Get(key)
	if err != nil {
		return auth.Credentials{}, fmt.Errorf("baca verifier SCRAM: %w", err)
	}
	if found {
		return decodeSCRAMCredentials(data)
	}
	if passwordFile == "" {
		return auth.Credentials{}, errs.New("IC5002", "pengguna SCRAM belum dibuat; bootstrap pertama memerlukan --password-file", nil)
	}
	password, err := readBootstrapPassword(passwordFile)
	if err != nil {
		return auth.Credentials{}, err
	}
	defer zeroBytes(password)
	creds, err := auth.NewDefaultCredentials(string(password), rnd)
	if err != nil {
		return auth.Credentials{}, err
	}
	encoded, err := encodeSCRAMCredentials(creds)
	if err != nil {
		return auth.Credentials{}, err
	}
	if err := store.Apply(context.Background(), []sql.KeyValue{{Key: key, Value: encoded}}, nil); err != nil {
		return auth.Credentials{}, fmt.Errorf("simpan verifier SCRAM: %w", err)
	}
	return creds, nil
}

func scramCredentialKey(user string) []byte {
	return []byte("\x00icoria/auth/scram/" + user)
}

func encodeSCRAMCredentials(c auth.Credentials) ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	out := make([]byte, 0, 4+4+2+len(c.Salt)+64+4)
	out = append(out, 'I', 'C', 'S', 'C')
	out = binary.BigEndian.AppendUint32(out, uint32(c.Iterations))
	out = binary.BigEndian.AppendUint16(out, uint16(len(c.Salt)))
	out = append(out, c.Salt...)
	out = append(out, c.StoredKey[:]...)
	out = append(out, c.ServerKey[:]...)
	out = binary.BigEndian.AppendUint32(out, crc32.Checksum(out, scramCRC))
	return out, nil
}

func decodeSCRAMCredentials(data []byte) (auth.Credentials, error) {
	var c auth.Credentials
	if len(data) < 4+4+2+auth.MinSaltLen+64+4 || string(data[:4]) != "ICSC" {
		return c, errs.New("IC1003", "verifier SCRAM rusak", nil)
	}
	if crc32.Checksum(data[:len(data)-4], scramCRC) != binary.BigEndian.Uint32(data[len(data)-4:]) {
		return c, errs.New("IC1003", "checksum verifier SCRAM tidak valid", nil)
	}
	c.Iterations = int(binary.BigEndian.Uint32(data[4:8]))
	saltLen := int(binary.BigEndian.Uint16(data[8:10]))
	if saltLen < auth.MinSaltLen || saltLen > auth.MaxSaltLen || len(data) != 10+saltLen+64+4 {
		return auth.Credentials{}, errs.New("IC1003", "panjang verifier SCRAM tidak valid", nil)
	}
	c.Salt = append([]byte(nil), data[10:10+saltLen]...)
	copy(c.StoredKey[:], data[10+saltLen:10+saltLen+32])
	copy(c.ServerKey[:], data[10+saltLen+32:10+saltLen+64])
	if err := c.Validate(); err != nil {
		return auth.Credentials{}, errs.Wrap(err, "IC1003", "verifier SCRAM tidak valid")
	}
	return c, nil
}

func readBootstrapPassword(path string) ([]byte, error) {
	f, err := openNoFollow(path)
	if err != nil {
		return nil, errs.Wrap(err, "IC5002", "baca file password bootstrap")
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, errs.Wrap(err, "IC5002", "stat file password bootstrap")
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0o400 || info.Size() < 1 || info.Size() > 4096 {
		return nil, errs.New("IC5002", "file password bootstrap harus regular, izin 0400, ukuran 1..4096 byte", nil)
	}
	password, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		zeroBytes(password)
		return nil, errs.Wrap(err, "IC5002", "baca password bootstrap")
	}
	length := len(password)
	if length > 0 && password[length-1] == '\n' {
		length--
	}
	if length > 0 && password[length-1] == '\r' {
		length--
	}
	for i := length; i < len(password); i++ {
		password[i] = 0
	}
	password = password[:length]
	if len(password) == 0 || len(password) > 4096 {
		zeroBytes(password)
		return nil, errs.New("IC5002", "password bootstrap kosong atau terlalu panjang", nil)
	}
	return password, nil
}

func ensureServerCertificate(certPath, keyPath, listen string, rnd env.Rand) (string, string, error) {
	if certPath != "" || keyPath != "" {
		if certPath == "" || keyPath == "" {
			return "", "", errs.New("IC2004", "sertifikat dan private key TLS harus berpasangan", nil)
		}
		if err := validateTLSKeyFile(keyPath); err != nil {
			return "", "", err
		}
		if err := validateTLSCertFile(certPath); err != nil {
			return "", "", err
		}
		return certPath, keyPath, nil
	}
	configRoot, err := os.UserConfigDir()
	if err != nil {
		return "", "", errs.Wrap(err, "IC7002", "direktori konfigurasi TLS")
	}
	dir := filepath.Join(configRoot, "icoriadb", "tls")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", errs.Wrap(err, "IC7002", "buat direktori sertifikat TLS")
	}
	if err := os.Chmod(dir, 0o700); err != nil { // #nosec G302 -- direktori harus punya bit execute; izin 0700 membatasi akses ke pemilik.
		return "", "", errs.Wrap(err, "IC7002", "batasi izin direktori sertifikat TLS")
	}
	certPath = filepath.Join(dir, "server.crt")
	keyPath = filepath.Join(dir, "server.key")
	_, certErr := os.Lstat(certPath)
	_, keyErr := os.Lstat(keyPath)
	if certErr == nil || keyErr == nil {
		if certErr != nil || keyErr != nil {
			return "", "", errs.New("IC7002", "pasangan sertifikat TLS parsial; pulihkan atau hapus file secara manual", nil)
		}
		if err := validateTLSCertFile(certPath); err != nil {
			return "", "", err
		}
		if err := validateTLSKeyFile(keyPath); err != nil {
			return "", "", err
		}
		return certPath, keyPath, nil
	}
	if !os.IsNotExist(certErr) || !os.IsNotExist(keyErr) {
		return "", "", errs.New("IC7002", "gagal memeriksa sertifikat TLS", nil)
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return "", "", errs.Wrap(err, "IC2004", "alamat listen TLS")
	}
	hosts := []string{"localhost", "127.0.0.1", "::1"}
	if host != "" && host != "0.0.0.0" && host != "::" {
		hosts = append(hosts, host)
	}
	certPEM, keyPEM, err := crypto.SelfSignedTLSFiles(time.Now(), hosts, rnd)
	if err != nil {
		return "", "", errs.Wrap(err, "IC7002", "buat sertifikat self-signed TLS")
	}
	createdCert := false
	cleanup := func() {
		if createdCert {
			_ = os.Remove(certPath)
		}
		_ = os.Remove(keyPath)
	}
	cert, err := os.OpenFile(certPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- path berasal dari UserConfigDir dan nama file konstan.
	if err != nil {
		zeroBytes(keyPEM)
		return "", "", errs.Wrap(err, "IC7002", "buat sertifikat TLS")
	}
	createdCert = true
	if _, err = cert.Write(certPEM); err == nil {
		err = cert.Sync()
	}
	if closeErr := cert.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		cleanup()
		zeroBytes(keyPEM)
		return "", "", errs.Wrap(err, "IC7002", "simpan sertifikat TLS")
	}
	key, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400) // #nosec G304 -- path berasal dari UserConfigDir dan nama file konstan.
	if err != nil {
		cleanup()
		zeroBytes(keyPEM)
		return "", "", errs.Wrap(err, "IC7002", "buat private key TLS")
	}
	if _, err = key.Write(keyPEM); err == nil {
		err = key.Sync()
	}
	if closeErr := key.Close(); err == nil {
		err = closeErr
	}
	zeroBytes(keyPEM)
	if err != nil {
		cleanup()
		return "", "", errs.Wrap(err, "IC7002", "simpan private key TLS")
	}
	return certPath, keyPath, nil
}

func validateTLSCertFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return errs.New("IC7002", "sertifikat TLS harus file regular, bukan symlink", err)
	}
	return nil
}

func validateTLSKeyFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return errs.New("IC7002", "private key TLS harus file regular tanpa izin group/other", err)
	}
	return nil
}
