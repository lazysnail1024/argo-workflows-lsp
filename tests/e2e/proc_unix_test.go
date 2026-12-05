//go:build !windows

package e2e_test

import (
	"os/exec"
	"sync"
)

func startOwnedLSPProcess(cmd *exec.Cmd) (func(), error) {
	if err := cmd.Start(); err != nil {
		return func() {}, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		})
	}, nil
}
