//go:build unix

package lsp

import (
	"os"
	"syscall"
)

// openRegularDiskFile opens a path without blocking on FIFOs or following symlinks.
func openRegularDiskFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}
