//go:build !windows

package e2e_test

import (
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

func pidAlive(pid int) bool {
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "stat=").Output()
	if err != nil {
		return false
	}
	s := strings.TrimSpace(string(out))
	return s != "" && !strings.HasPrefix(s, "Z")
}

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
