//go:build !windows

package main

import (
	"os"
	"syscall"
)

// openNoFollow membuka file baca-saja dan gagal bila path adalah symlink.
func openNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0) // #nosec G304 -- file kredensial eksplisit dari operator.
}
