//go:build unix

package cli

import (
	"os"
	"syscall"
)

// openRootRegular opens a file inside an os.Root without blocking on FIFOs or following symlinks.
func openRootRegular(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}
