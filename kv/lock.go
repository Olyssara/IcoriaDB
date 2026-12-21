package kv

import (
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// lockFile kunci satu-proses per data dir (EMBEDDED_API.md).
//
// ponytail: kehadiran file LOCK = terkunci; flock OS-level (advisory
// lock fd) menyusul agar crash tidak meninggalkan LOCK yatim. Sampai
// itu, proses kedua diizinkan memakai --force-lock (CLI, Fase 2).
type lockFile struct{ held bool }

func acquireLock(fs vfs.FS) (*lockFile, error) {
	if f, err := fs.Open("LOCK"); err == nil {
		_ = f.Close()
		return nil, ErrLocked
	}
	f, err := fs.Create("LOCK")
	if err != nil {
		return nil, mapErr(err)
	}
	_ = f.Close()
	return &lockFile{held: true}, nil
}

// release hapus LOCK; fs nil = lupa (dipakai jalur tanpa fs).
func (l *lockFile) release(fs vfs.FS) error {
	if !l.held {
		return nil
	}
	l.held = false
	if fs == nil {
		return nil
	}
	return fs.Remove("LOCK")
}
