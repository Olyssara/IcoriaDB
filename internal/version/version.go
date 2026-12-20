// Package version menyimpan identitas build yang diinjeksi lewat -ldflags
// oleh Makefile (internal/version.Version, internal/version.Commit).
package version

// Version diisi saat build: git describe --tags --always --dirty.
var Version = "0.0.0-dev"

// Commit diisi saat build: git rev-parse --short HEAD.
var Commit = "unknown"

// String mengembalikan identitas ringkas untuk CLI.
func String() string {
	return Version + " (" + Commit + ")"
}
