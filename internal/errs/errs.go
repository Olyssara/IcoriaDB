// Package errs adalah satu-satunya sumber kebenaran kode error internal
// (ICxxxx) beserta pemetaannya ke SQLSTATE PostgreSQL dan errno MySQL
// (docs/ERRORS.md). Semua error jalur inti dibungkus di sini.
package errs

import (
	"errors"
	"strings"
)

// Retryable menyatakan apakah operasi layak diulang klien.
type Retryable uint8

const (
	No        Retryable = iota // jangan diulang
	Immediate                  // ulangi segera (transaksi baru)
	Backoff                    // ulangi dengan jeda
)

// Def adalah definisi statis satu kode error.
type Def struct {
	Code     string // "IC2001"
	SQLState string // "40001"
	MySQLNo  uint16 // 1213
	Retry    Retryable
	Msg      string // pesan aman untuk klien: huruf kecil, tanpa titik akhir
}

// Error adalah error internal IcoriaDB. Cause hanya untuk log server,
// tidak pernah dikirim ke klien.
type Error struct {
	Code     string
	SQLState string
	MySQLNo  uint16
	Severity string // ERROR | FATAL | PANIC
	Message  string
	Detail   string
	Hint     string
	Position int
	Retry    Retryable
	Cause    error
}

// Error untuk log server: menyertakan Detail (konteks teknis).
// Cause terbuka lewat Unwrap sehingga errors.Is/As bekerja.
func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(e.Code)
	b.WriteString(": ")
	b.WriteString(e.Message)
	if e.Detail != "" {
		b.WriteString(": ")
		b.WriteString(e.Detail)
	}
	return b.String()
}

// ClientString mengembalikan pesan yang aman dikirim ke klien: tanpa Cause
// dan tanpa detail internal (aturan AGENTS.md no. 10).
func (e *Error) ClientString() string { return e.Code + ": " + e.Message }

// Unwrap memperlihatkan Cause sehingga errors.Is/As tetap bekerja.
func (e *Error) Unwrap() error { return e.Cause }

// catalog diambil dari tabel "Pemetaan utama" docs/ERRORS.md.
var catalog = map[string]Def{
	"IC1000": {"IC1000", "XX000", 1105, No, "kesalahan internal"},
	"IC1001": {"IC1001", "XX001", 1030, No, "wal korup"},
	"IC1002": {"IC1002", "XX001", 1030, No, "checksum blok gagal"},
	"IC1003": {"IC1003", "XX001", 1030, No, "manifest korup"},
	"IC1004": {"IC1004", "53100", 1114, No, "ruang disk habis"},
	"IC1006": {"IC1006", "XX000", 1105, No, "data dibuat versi lebih baru"},
	"IC2001": {"IC2001", "40001", 1213, Immediate, "ulangi transaksi"},
	"IC2002": {"IC2002", "40P01", 1213, Immediate, "deadlock terdeteksi"},
	"IC2003": {"IC2003", "55P03", 1205, Backoff, "timeout kunci"},
	"IC2004": {"IC2004", "54000", 1153, No, "transaksi terlalu besar"},
	"IC2007": {"IC2007", "54000", 1153, No, "batas debt flush terlampaui"},
	"IC2008": {"IC2008", "25000", 1105, No, "transaksi tidak aktif"},
	"IC2009": {"IC2009", "25P01", 1105, No, "tidak ada transaksi aktif"},
	"IC2010": {"IC2010", "25001", 1105, No, "transaksi sudah aktif"},
	"IC2011": {"IC2011", "25P02", 1105, No, "transaksi sedang dibatalkan"},
	"IC2012": {"IC2012", "3B001", 1105, No, "savepoint tidak ditemukan"},
	"IC2005": {"IC2005", "25006", 1105, No, "transaksi melebihi max_txn_age"},
	"IC2006": {"IC2006", "25006", 1792, No, "tulis pada transaksi atau replika read-only"},
	"IC3001": {"IC3001", "42601", 1064, No, "kesalahan sintaks"},
	"IC3002": {"IC3002", "42P01", 1146, No, "tabel tidak ada"},
	"IC3003": {"IC3003", "42703", 1054, No, "kolom tidak ada"},
	"IC3004": {"IC3004", "42P07", 1050, No, "tabel sudah ada"},
	"IC3005": {"IC3005", "23505", 1062, No, "pelanggaran unique"},
	"IC3006": {"IC3006", "23503", 1452, No, "pelanggaran foreign key"},
	"IC3007": {"IC3007", "23502", 1048, No, "pelanggaran not null"},
	"IC3008": {"IC3008", "23514", 3819, No, "pelanggaran check"},
	"IC3009": {"IC3009", "22012", 1365, No, "pembagian dengan nol"},
	"IC3010": {"IC3010", "22P02", 1366, No, "representasi teks tidak valid"},
	"IC3011": {"IC3011", "22003", 1264, No, "numerik di luar rentang"},
	"IC3012": {"IC3012", "0A000", 1235, No, "fitur belum didukung"},
	"IC3013": {"IC3013", "57014", 1317, No, "query dibatalkan"},
	"IC3014": {"IC3014", "57014", 3024, Backoff, "statement timeout"},
	"IC3015": {"IC3015", "54001", 1105, No, "query terlalu kompleks"},
	"IC4001": {"IC4001", "08P01", 1043, No, "pelanggaran protokol"},
	"IC4002": {"IC4002", "08006", 2013, Backoff, "koneksi gagal"},
	"IC4003": {"IC4003", "25P03", 1205, No, "timeout idle dalam transaksi"},
	"IC5001": {"IC5001", "28P01", 1045, No, "kata sandi salah"},
	"IC5002": {"IC5002", "28000", 1045, No, "autentikasi gagal"},
	"IC5003": {"IC5003", "42501", 1142, No, "hak tidak cukup"},
	"IC5004": {"IC5004", "28000", 3118, No, "akun terkunci"},
	"IC6001": {"IC6001", "53300", 1040, Backoff, "terlalu banyak koneksi"},
	"IC6002": {"IC6002", "53200", 1037, Backoff, "anggaran memori tercapai"},
	"IC6003": {"IC6003", "53400", 1205, Backoff, "timeout write stall"},
	"IC7001": {"IC7001", "XX001", 1030, No, "verifikasi AEAD gagal"},
	"IC7002": {"IC7002", "58030", 1105, No, "kunci tidak tersedia"},
	"IC7003": {"IC7003", "08004", 1045, No, "klien tidak mendukung PQC untuk profil high"},
	"IC7004": {"IC7004", "XX001", 1105, No, "tanda tangan tidak valid"},
	"IC8001": {"IC8001", "25006", 1290, Immediate, "bukan leader"},
	"IC8002": {"IC8002", "57P03", 1105, Backoff, "lag replika melebihi batas"},
	"IC9001": {"IC9001", "XX001", 1105, No, "verifikasi backup gagal"},
}

// Get mengembalikan definisi kode.
func Get(code string) (Def, bool) {
	d, ok := catalog[code]
	return d, ok
}

// New membuat error dari kode katalog. Detail boleh berisi konteks teknis
// (pastikan tidak ada rahasia/data pengguna). Cause opsional.
func New(code, detail string, cause error) *Error {
	d, ok := catalog[code]
	if !ok {
		d = Def{Code: code, SQLState: "XX000", MySQLNo: 1105, Retry: No,
			Msg: "kesalahan internal"}
	}
	return &Error{
		Code: d.Code, SQLState: d.SQLState, MySQLNo: d.MySQLNo,
		Severity: "ERROR", Message: d.Msg, Detail: detail,
		Retry: d.Retry, Cause: cause,
	}
}

// Wrap membungkus err menjadi Error kode tertentu dengan konteks; err nil
// mengembalikan nil agar nyaman dipakai di jalur `if err != nil`.
func Wrap(err error, code, detail string) *Error {
	if err == nil {
		return nil
	}
	return New(code, detail, err)
}

// Is melaporkan apakah err (atau rantai unwrap-nya) memuat kode tersebut.
func Is(err error, code string) bool {
	var ie *Error
	for err != nil {
		if errors.As(err, &ie) {
			if ie.Code == code {
				return true
			}
			err = ie.Cause
			continue
		}
		return false
	}
	return false
}
