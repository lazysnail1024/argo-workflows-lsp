//go:build !unix

package lsp

import "os"

func openRegularDiskFile(path string) (*os.File, error) {
	return os.Open(path)
}
