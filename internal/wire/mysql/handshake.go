// Package mysql menangani fase koneksi protokol klasik MySQL.
package mysql

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/Olyssara/IcoriaDB/internal/auth"
	"github.com/Olyssara/IcoriaDB/internal/crypto"
	"github.com/Olyssara/IcoriaDB/internal/env"
	"github.com/Olyssara/IcoriaDB/internal/wire/pg"
)

const (
	plugin           = "caching_sha2_password"
	protocol41       = 1 << 9
	ssl              = 1 << 11
	secureConnection = 1 << 15
	pluginAuth       = 1 << 19
	required         = protocol41 | ssl | secureConnection | pluginAuth
	capabilities     = required | 1 // CLIENT_LONG_PASSWORD
	maxPacket        = 64 << 10
)

func readPacket(r io.Reader, seq byte) ([]byte, error) {
	var h [4]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return nil, fmt.Errorf("mysql: header: %w", err)
	}
	n := int(h[0]) | int(h[1])<<8 | int(h[2])<<16
	if h[3] != seq || n == 0 || n > maxPacket {
		return nil, errors.New("mysql: panjang atau urutan paket salah")
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		clear(p)
		return nil, fmt.Errorf("mysql: paket terpotong: %w", err)
	}
	return p, nil
}

func send(w io.Writer, seq byte, p []byte) error {
	n := len(p)
	if n == 0 || n > maxPacket {
		return errors.New("mysql: panjang paket salah")
	}
	return writeFrame(w, seq, append(make([]byte, 4, 4+n), p...))
}

// writeFrame memakai empat byte cadangan agar buffer baris dapat dipakai ulang.
func writeFrame(w io.Writer, seq byte, frame []byte) error {
	n := len(frame) - 4
	frame[0], frame[1], frame[2], frame[3] = byte(n), byte(n>>8), byte(n>>16), seq
	written, err := w.Write(frame)
	if err != nil {
		return fmt.Errorf("mysql: kirim paket: %w", err)
	}
	if written != len(frame) {
		return io.ErrShortWrite
	}
	return nil
}

func greeting(id uint32, rnd env.Rand) ([]byte, error) {
	var raw [15]byte
	if err := rnd.SecureBytes(raw[:]); err != nil {
		return nil, fmt.Errorf("mysql: nonce: %w", err)
	}
	// Beberapa klien membaca challenge sebagai string berakhiran NUL.
	var nonce [20]byte
	base64.RawStdEncoding.Encode(nonce[:], raw[:])
	p := binary.LittleEndian.AppendUint32([]byte("\x0a8.0.0-IcoriaDB\x00"), id)
	p = append(p, nonce[:8]...)
	p = append(p, 0)
	p = binary.LittleEndian.AppendUint16(p, capabilities&0xffff)
	p = append(p, 45, 2, 0) // utf8mb4_general_ci, autocommit
	p = binary.LittleEndian.AppendUint16(p, capabilities>>16)
	p = append(p, 21)
	p = append(p, make([]byte, 10)...)
	p = append(p, nonce[8:]...)
	p = append(p, 0)
	return append(p, plugin+"\x00"...), nil
}

func response(p []byte, flags uint32) ([]byte, bool) {
	if len(p) < 32 || binary.LittleEndian.Uint32(p) != flags || flags&required != required {
		return nil, false
	}
	user, rest, found := bytes.Cut(p[32:], []byte{0})
	// Lompati token fast auth; server selalu meminta verifikasi penuh.
	if !found || len(user) == 0 || len(rest) < 1 || rest[0] != 32 || len(rest) != 33+len(plugin)+1 {
		return nil, false
	}
	return user, string(rest[33:]) == plugin+"\x00"
}

func deny(c env.Conn, seq byte) error {
	if err := send(c, seq, []byte("\xff\x15\x04#28000Access denied")); err != nil {
		return err
	}
	return errors.New("mysql: autentikasi ditolak")
}

// Handshake mengembalikan koneksi TLS setelah login. Pemanggil membatasi
// waktu I/O serta menutup koneksi asli jika terjadi kesalahan.
func Handshake(c env.Conn, id uint32, rnd env.Rand, config *tls.Config, requirePQ bool, user string, cred auth.Credentials) (env.Conn, error) {
	if user == "" || rnd == nil || c == nil || cred.Validate() != nil {
		return nil, errors.New("mysql: konfigurasi tidak valid")
	}
	upgrade, err := pg.NewTLSUpgrade(config, requirePQ)
	if err != nil {
		return nil, err
	}
	p, err := greeting(id, rnd)
	if err != nil {
		return nil, err
	}
	if err := send(c, 0, p); err != nil {
		return nil, err
	}
	req, err := readPacket(c, 1)
	if err != nil {
		return nil, err
	}
	defer clear(req)
	if len(req) != 32 || binary.LittleEndian.Uint32(req)&required != required {
		return nil, deny(c, 2)
	}
	secure, _, err := upgrade(c)
	if err != nil {
		return nil, fmt.Errorf("mysql: TLS: %w", err)
	}
	reply, err := readPacket(secure, 2)
	if err != nil {
		return nil, err
	}
	defer clear(reply)
	name, ok := response(reply, binary.LittleEndian.Uint32(req))
	if !ok {
		return nil, deny(secure, 3)
	}
	if err := send(secure, 3, []byte{1, 4}); err != nil {
		return nil, err
	}
	password, err := readPacket(secure, 4)
	if err != nil {
		return nil, err
	}
	defer clear(password)
	if len(password) < 2 || bytes.IndexByte(password, 0) != len(password)-1 {
		return nil, deny(secure, 5)
	}
	// Biaya KDF tetap sama meski nama pengguna tidak dikenal.
	candidate, err := auth.DeriveCredentials(string(password[:len(password)-1]), cred.Salt, cred.Iterations)
	clear(password)
	if err != nil {
		return nil, err
	}
	valid := crypto.ConstantTimeEqual(candidate.StoredKey[:], cred.StoredKey[:])
	clear(candidate.StoredKey[:])
	clear(candidate.ServerKey[:])
	if !valid || string(name) != user {
		return nil, deny(secure, 5)
	}
	if err := send(secure, 5, []byte{0, 0, 0, 2, 0, 0, 0}); err != nil {
		return nil, err
	}
	return secure, nil
}
