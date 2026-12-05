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
	e2eKernel32                                                           = syscall.NewLazyDLL("kernel32.dll")
	e2eCreateJob, e2eSetJob, e2eAssignJob, e2eTerminateJob, e2eResumeProc = e2eKernel32.NewProc("CreateJobObjectW"), e2eKernel32.NewProc("SetInformationJobObject"), e2eKernel32.NewProc("AssignProcessToJobObject"), e2eKernel32.NewProc("TerminateJobObject"), syscall.NewLazyDLL("ntdll.dll").NewProc("NtResumeProcess")
)

type e2eExtendedJobLimit struct {
	processTime, jobTime                           int64
	flags                                          uint32
	minWorking, maxWorking                         uintptr
	active                                         uint32
	affinity                                       uintptr
	priority, scheduling                           uint32
	io                                             [6]uint64
	processMemory, jobMemory, peakProcess, peakJob uintptr
}

func pidAlive(pid int) bool {
	h, err := syscall.OpenProcess(0x1000|0x00100000, false, uint32(pid))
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
			doE(cmd.Process != nil, func() { _ = cmd.Process.Kill() })
		})
	}
	abort := func(f string, a ...any) (func(), error) {
		cleanup()
		_ = cmd.Wait()
		return func() {}, fmt.Errorf(f, a...)
	}
	limits := e2eExtendedJobLimit{flags: 0x2000}
	if ok, _, e := e2eSetJob.Call(job, 9, uintptr(unsafe.Pointer(&limits)), unsafe.Sizeof(limits)); ok == 0 {
		cleanup()
		return func() {}, fmt.Errorf("set kill-on-close LSP job: %w", e)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x4}
	if err := cmd.Start(); err != nil {
		cleanup()
		return func() {}, err
	}
	proc, err := syscall.OpenProcess(0x1|0x100|0x800, false, uint32(cmd.Process.Pid))
	if err != nil {
		return abort("open suspended LSP process: %w", err)
	}
	defer syscall.CloseHandle(proc)
	if ok, _, e := e2eAssignJob.Call(job, uintptr(proc)); ok == 0 {
		return abort("assign LSP process to job: %w", e)
	}
	if status, _, _ := e2eResumeProc.Call(uintptr(proc)); status != 0 {
		return abort("resume LSP process: status %#x", status)
	}
	return cleanup, nil
}
