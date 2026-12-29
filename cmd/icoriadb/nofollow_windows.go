package main

import (
	"errors"
	"os"
)

// openNoFollow membuka file baca-saja dan gagal bila path adalah symlink.
// Windows tidak punya O_NOFOLLOW, jadi file yang terbuka dicocokkan dengan
// hasil Lstat agar penukaran path di antara keduanya tetap terdeteksi.
func openNoFollow(path string) (*os.File, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, errors.New("bukan file regular")
	}
	f, err := os.Open(path) // #nosec G304 -- file kredensial eksplisit dari operator.
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !os.SameFile(before, after) {
		_ = f.Close()
		return nil, errors.New("file berubah saat dibuka")
	}
	return f, nil
}
