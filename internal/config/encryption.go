package config

import (
	"net"
	"strings"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// EncryptionMode kebijakan enkripsi at-rest saat start (docs/ENCRYPTION.md §1).
type EncryptionMode string

const (
	// EncryptionRequired semua file data wajib terenkripsi (default).
	EncryptionRequired EncryptionMode = "required"
	// EncryptionDisabled mode plaintext eksplisit untuk pengujian/pengembangan.
	EncryptionDisabled EncryptionMode = "disabled"
)

// StartPolicy parameter kebijakan start yang menentukan apakah mode
// tanpa enkripsi boleh dipakai.
type StartPolicy struct {
	Mode    EncryptionMode
	Profile string // "standard" (default) atau "high"
	Listen  string // host:port; kosong = loopback default ADR-0007
}

// InsecureWithoutEncryption true bila mode disabled/insecure eksplisit.
func (p StartPolicy) InsecureWithoutEncryption() bool {
	return p.Mode == EncryptionDisabled || p.Mode == "insecure"
}

// LoopbackListen melaporkan apakah alamat listen hanya loopback.
func LoopbackListen(listen string) bool {
	if strings.TrimSpace(listen) == "" {
		return true // server default loopback (ADR-0007)
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		// Terima bentuk host tanpa port agar validasi tetap ketat.
		host = listen
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" {
		return false // ":5432" = semua antarmuka
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Validate mengembalikan peringatan (bila mode disabled diizinkan) atau
// error IC7002/IC2004 bila konfigurasi ditolak.
func (p StartPolicy) Validate() ([]string, error) {
	mode := p.Mode
	if mode == "" {
		mode = EncryptionRequired
	}
	profile := strings.ToLower(strings.TrimSpace(p.Profile))
	switch profile {
	case "", "standard", "high":
	default:
		return nil, errs.New("IC2004", "profil tidak dikenal: "+p.Profile, nil)
	}
	switch mode {
	case EncryptionRequired:
		return nil, nil
	case EncryptionDisabled, "insecure":
		if profile == "high" {
			return nil, errs.New("IC7002", "mode tanpa enkripsi ditolak pada profil high", nil)
		}
		if !LoopbackListen(p.Listen) {
			return nil, errs.New("IC7002", "mode tanpa enkripsi ditolak untuk listen non-loopback", nil)
		}
		return []string{
			"PERINGATAN: enkripsi at-rest dinonaktifkan (--insecure-no-encryption); data ditulis plaintext dan tidak aman untuk produksi",
		}, nil
	default:
		return nil, errs.New("IC2004", "mode enkripsi tidak dikenal: "+string(mode), nil)
	}
}
