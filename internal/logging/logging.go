// Package logging menyediakan logger terstruktur berbasis slog stdlib.
// Aturan: tidak ada kunci, password, atau data pengguna di log
// (aturan AGENTS.md no. 10).
package logging

import (
	"io"
	"log/slog"
)

// New membuat logger terstruktur. jsonFormat memilih handler JSON
// (produksi) atau text (pengembangan).
func New(w io.Writer, level slog.Level, jsonFormat bool) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler
	if jsonFormat {
		h = slog.NewJSONHandler(w, opts)
	} else {
		h = slog.NewTextHandler(w, opts)
	}
	return slog.New(h)
}

// Nop mengembalikan logger buangan untuk tes.
func Nop() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
