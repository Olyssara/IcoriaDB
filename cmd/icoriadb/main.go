// Command icoriadb adalah entrypoint server dan CLI IcoriaDB.
// Saat ini masih kerangka (Fase 0). Lihat TODO.md.
package main

import (
	"fmt"
	"os"

	"github.com/Olyssara/IcoriaDB/internal/version"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Println("IcoriaDB", version.String())
		return
	}
	fmt.Fprintln(os.Stderr, "IcoriaDB belum dapat dijalankan sebagai server (fase desain). Lihat TODO.md.")
	os.Exit(2)
}
