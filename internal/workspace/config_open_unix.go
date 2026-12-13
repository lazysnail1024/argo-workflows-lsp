//go:build !windows

package workspace

import (
	"os"
	"syscall"
)

// Nonblocking nofollow open prevents a FIFO or symlink replacement from blocking before f.Stat.
func openConfig(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}
