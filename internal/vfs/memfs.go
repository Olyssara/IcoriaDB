package vfs

import (
	"errors"
	"io"
	"sort"
	"sync"
)

// MemFS adalah filesystem in-memory untuk simulasi deterministik.
// Semua operasi thread-safe; rename memindahkan identitas file (setara
// inode), jadi handle lama tetap sah setelah rename.
type MemFS struct {
	mu    sync.RWMutex
	files map[string]*memFile
}

// NewMem membuat MemFS kosong.
func NewMem() *MemFS {
	return &MemFS{files: make(map[string]*memFile)}
}

// ErrNegativeOffset: offset negatif ditolak seperti syscall Linux.
var ErrNegativeOffset = errors.New("vfs: offset negatif")

type memFile struct {
	mu   sync.Mutex
	name string
	data []byte
}

func (m *MemFS) Create(name string) (File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := &memFile{name: name}
	m.files[name] = f // truncate: ganti objek; handle lama tetap ke objek lama
	return f, nil
}

func (m *MemFS) Open(name string) (File, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	f, ok := m.files[name]
	if !ok {
		return nil, ErrNotExist
	}
	return f, nil
}

func (m *MemFS) Stat(name string) (FileInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	f, ok := m.files[name]
	if !ok {
		return FileInfo{}, ErrNotExist
	}
	return FileInfo{Name: name, Size: int64(len(f.data))}, nil
}

func (m *MemFS) Remove(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.files[name]; !ok {
		return ErrNotExist
	}
	delete(m.files, name)
	return nil
}

func (m *MemFS) Rename(old, new string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[old]
	if !ok {
		return ErrNotExist
	}
	delete(m.files, old)
	f.mu.Lock()
	f.name = new
	f.mu.Unlock()
	m.files[new] = f
	return nil
}

func (m *MemFS) List(dir string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	prefix := dir
	if dir != "" && dir[len(dir)-1] != '/' {
		prefix += "/"
	}
	var out []string
	for name := range m.files {
		if prefix == "" || (len(name) > len(prefix) && name[:len(prefix)] == prefix) {
			base := name[len(prefix):]
			if base != "" && !containsSlash(base) {
				out = append(out, base)
			}
		}
	}
	sort.Strings(out)
	if out == nil {
		out = []string{}
	}
	return out, nil
}

func containsSlash(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			return true
		}
	}
	return false
}

func (m *MemFS) MkdirAll(dir string) error { return nil } // flat; direktori tidak nyata di mem
func (m *MemFS) SyncDir(dir string) error  { return nil }

func (m *MemFS) RemoveAll(dir string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	prefix := dir
	if prefix != "" && prefix[len(prefix)-1] != '/' {
		prefix += "/"
	}
	for name := range m.files {
		if name == dir || (prefix != "" && len(name) > len(prefix) && name[:len(prefix)] == prefix) {
			delete(m.files, name)
		}
	}
	return nil
}

func (f *memFile) ReadAt(p []byte, off int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if off < 0 {
		return 0, ErrNegativeOffset
	}
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *memFile) WriteAt(p []byte, off int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if off < 0 {
		return 0, ErrNegativeOffset
	}
	end := off + int64(len(p))
	if end > int64(len(f.data)) {
		if end > int64(cap(f.data)) {
			// kapasitas tumbuh geometris; tanpa ini tiap append menyalin
			// seluruh isi file (O(n^2)) dan benchmark Put tidak valid.
			newCap := int64(cap(f.data)) * 2
			if newCap < end {
				newCap = end
			}
			if newCap < 64 {
				newCap = 64
			}
			grown := make([]byte, end, newCap)
			copy(grown, f.data)
			f.data = grown
		} else {
			// reslice dalam kapasitas: nolkan area yang belum pernah ditulis.
			old := len(f.data)
			f.data = f.data[:end]
			clear(f.data[old:])
		}
	}
	copy(f.data[off:], p)
	return len(p), nil
}

func (f *memFile) Sync() error { return nil }

func (f *memFile) Close() error { return nil }

func (f *memFile) Stat() (FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return FileInfo{Name: f.name, Size: int64(len(f.data))}, nil
}
