package vfs

import (
	"os"
	"path/filepath"
)

// OSFS adalah FS di atas filesystem nyata, di-root ke sebuah direktori.
// Nama relatif di-root otomatis; traversal keluar root diblokir.
type OSFS struct{ root string }

// NewOS membuat OSFS berakar di root (dibuat bila belum ada).
func NewOS(root string) (*OSFS, error) {
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, err
	}
	return &OSFS{root: root}, nil
}

// path menerjemahkan nama relatif menjadi path absolut di dalam root.
func (o *OSFS) path(name string) (string, error) {
	p := filepath.Clean(filepath.Join(o.root, name))
	rel, err := filepath.Rel(o.root, p)
	if err != nil || rel == ".." || filepath.IsAbs(rel) {
		return "", ErrNotExist
	}
	return p, nil
}

func (o *OSFS) Create(name string) (File, error) {
	p, err := o.path(name)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	return osFile{f}, nil
}

func (o *OSFS) Open(name string) (File, error) {
	p, err := o.path(name)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if os.IsNotExist(err) {
		return nil, ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	return osFile{f}, nil
}

func (o *OSFS) Stat(name string) (FileInfo, error) {
	p, err := o.path(name)
	if err != nil {
		return FileInfo{}, err
	}
	st, err := os.Stat(p)
	if os.IsNotExist(err) {
		return FileInfo{}, ErrNotExist
	}
	if err != nil {
		return FileInfo{}, err
	}
	return FileInfo{Name: st.Name(), Size: st.Size()}, nil
}

func (o *OSFS) Remove(name string) error {
	p, err := o.path(name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); os.IsNotExist(err) {
		return ErrNotExist
	} else if err != nil {
		return err
	}
	return nil
}

func (o *OSFS) Rename(old, new string) error {
	po, err := o.path(old)
	if err != nil {
		return err
	}
	pn, err := o.path(new)
	if err != nil {
		return err
	}
	if _, err := os.Stat(po); os.IsNotExist(err) {
		return ErrNotExist
	}
	return os.Rename(po, pn)
}

func (o *OSFS) List(dir string) ([]string, error) {
	p, err := o.path(dir)
	if err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(p)
	if os.IsNotExist(err) {
		return nil, ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(ents))
	for _, e := range ents {
		if !e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, nil // os.ReadDir sudah terurut
}

func (o *OSFS) MkdirAll(dir string) error {
	p, err := o.path(dir)
	if err != nil {
		return err
	}
	return os.MkdirAll(p, 0o750)
}

func (o *OSFS) SyncDir(dir string) error {
	p, err := o.path(dir)
	if err != nil {
		return err
	}
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}

func (o *OSFS) RemoveAll(dir string) error {
	p, err := o.path(dir)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(p); err != nil {
		return err
	}
	// os.RemoveAll sukses pada path yang tidak ada; samakan dengan Remove.
	if _, err := os.Stat(p); os.IsNotExist(err) {
		return nil
	}
	return nil
}

type osFile struct{ f *os.File }

func (w osFile) ReadAt(p []byte, off int64) (int, error)  { return w.f.ReadAt(p, off) }
func (w osFile) WriteAt(p []byte, off int64) (int, error) { return w.f.WriteAt(p, off) }
func (w osFile) Sync() error                              { return w.f.Sync() }
func (w osFile) Close() error                             { return w.f.Close() }
func (w osFile) Stat() (FileInfo, error) {
	st, err := w.f.Stat()
	if err != nil {
		return FileInfo{}, err
	}
	return FileInfo{Name: st.Name(), Size: st.Size()}, nil
}
