// Package vfs mendefinisikan abstraksi filesystem untuk semua I/O file
// jalur inti (aturan AGENTS.md no. 4). Implementasi: osfs (produksi),
// memfs (simulasi), faulty (pembungkus fault injection).
package vfs

import (
	"errors"
	"io"
)

var (
	// ErrNotExist dikembalikan saat file/dir tidak ada (setara os.ErrNotExist).
	ErrNotExist = errors.New("vfs: file tidak ada")
)

// Rand adalah sumber angka acak untuk fault injection. Dipenuhi oleh
// env.Rand; tetap dipisah agar vfs tidak bergantung pada env.
type Rand interface {
	Float64() float64
	Intn(n int) int
}

// FileInfo adalah metadata file minimal yang dibutuhkan engine.
type FileInfo struct {
	Name string
	Size int64
}

// File adalah handle file baca/tulis acak. WriteAt/ReadAt dipilih karena
// pola akses WAL (tulis berurutan) dan SSTable (baca acak).
type File interface {
	io.ReaderAt
	io.WriterAt
	Sync() error
	Close() error
	Stat() (FileInfo, error)
}

// FS adalah filesystem abstrak. Semua operasi harus aman dipakai
// konkuren. List mengembalikan nama file (bukan direktori) terurut.
type FS interface {
	Create(name string) (File, error) // buat/truncate
	Open(name string) (File, error)
	Stat(name string) (FileInfo, error)
	Remove(name string) error
	Rename(old, new string) error
	List(dir string) ([]string, error)
	MkdirAll(dir string) error
	SyncDir(dir string) error
	RemoveAll(dir string) error
}
