// Command icoriadb adalah entrypoint server dan CLI IcoriaDB.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/Olyssara/IcoriaDB/internal/version"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "version", "--version", "-version":
		_, _ = fmt.Fprintln(stdout, "IcoriaDB", version.String())
		return 0
	case "help", "--help", "-h", "-help":
		usage(stdout)
		return 0
	case "keys":
		return runKeys(args[1:], stdout, stderr)
	case "encrypt":
		return runEncrypt(args[1:], stdout, stderr)
	case "encryption":
		return runEncryption(args[1:], stdout, stderr)
	case "check":
		return runCheck(args[1:], stdout, stderr)
	case "start":
		return runStart(args[1:], stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "perintah tidak dikenal: %s\n\n", args[0])
		usage(stderr)
		return 2
	}
}

func usage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Pemakaian: icoriadb <perintah> [opsi]

Perintah:
  version                           tampilkan versi
  keys init --out <file>            buat Master Key 32 byte (mode 0400)
  encrypt --data <dir> --key-file <file>
                                    migrasikan database plaintext ke terenkripsi
  encryption status --data <dir>    ringkasan status enkripsi file data
  check --data <dir> --key-file <file> --verify-encryption
                                    verifikasi integritas dan enkripsi at-rest
  start [opsi]                      validasi kebijakan enkripsi start server

Master key dapat diberikan lewat --key-file atau env ICORIADB_MASTER_KEY_FILE
dan wajib berada di luar direktori data dengan izin 0400.
`)
}
