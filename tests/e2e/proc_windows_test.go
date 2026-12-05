//go:build windows

package e2e_test

import (
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

var (
	e2eKernel32      = syscall.NewLazyDLL("kernel32.dll")
	e2eCreateJob     = e2eKernel32.NewProc("CreateJobObjectW")
	e2eSetJob        = e2eKernel32.NewProc("SetInformationJobObject")
	e2eAssignJob     = e2eKernel32.NewProc("AssignProcessToJobObject")
	e2eTerminateJob  = e2eKernel32.NewProc("TerminateJobObject")
	e2eResumeProcess = syscall.NewLazyDLL("ntdll.dll").NewProc("NtResumeProcess")
)

type e2eBasicJobLimit struct {
	processTime, jobTime   int64
	flags                  uint32
	minWorking, maxWorking uintptr
	active                 uint32
	affinity               uintptr
	priority, scheduling   uint32
}

type e2eExtendedJobLimit struct {
	basic                                          e2eBasicJobLimit
	io                                             [6]uint64
	processMemory, jobMemory, peakProcess, peakJob uintptr
}

func pidAlive(pid int) bool {
	const processQueryLimitedInformation = 0x1000
	const synchronize = 0x00100000
	h, err := syscall.OpenProcess(processQueryLimitedInformation|synchronize, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	s, err := syscall.WaitForSingleObject(h, 0)
	return err == nil && s == syscall.WAIT_TIMEOUT
}

func startOwnedLSPProcess(cmd *exec.Cmd) (func(), error) {
	job, _, err := e2eCreateJob.Call(0, 0)
	if job == 0 {
		return func() {}, fmt.Errorf("create LSP job object: %w", err)
	}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			_, _, _ = e2eTerminateJob.Call(job, 1)
			_ = syscall.CloseHandle(syscall.Handle(job))
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		})
	}
	limits := e2eExtendedJobLimit{}
	limits.basic.flags = 0x2000 // JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if ok, _, e := e2eSetJob.Call(job, 9, uintptr(unsafe.Pointer(&limits)), unsafe.Sizeof(limits)); ok == 0 {
		cleanup()
		return func() {}, fmt.Errorf("set kill-on-close LSP job: %w", e)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x4} // CREATE_SUSPENDED
	if err := cmd.Start(); err != nil {
		cleanup()
		return func() {}, err
	}
	proc, err := syscall.OpenProcess(0x1|0x100|0x800, false, uint32(cmd.Process.Pid))
	if err != nil {
		cleanup()
		_ = cmd.Wait()
		return func() {}, fmt.Errorf("open suspended LSP process: %w", err)
	}
	defer syscall.CloseHandle(proc)
	if ok, _, e := e2eAssignJob.Call(job, uintptr(proc)); ok == 0 {
		cleanup()
		_ = cmd.Wait()
		return func() {}, fmt.Errorf("assign LSP process to job: %w", e)
	}
	if status, _, _ := e2eResumeProcess.Call(uintptr(proc)); status != 0 {
		cleanup()
		_ = cmd.Wait()
		return func() {}, fmt.Errorf("resume LSP process: status %#x", status)
	}
	return cleanup, nil
}
