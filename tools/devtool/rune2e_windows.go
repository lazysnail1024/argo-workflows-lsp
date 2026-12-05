//go:build windows

package main

import (
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

var (
	dtKernel32                                                      = syscall.NewLazyDLL("kernel32.dll")
	dtCreateJob, dtSetJob, dtAssignJob, dtTerminateJob, dtResumeJob = dtKernel32.NewProc("CreateJobObjectW"), dtKernel32.NewProc("SetInformationJobObject"), dtKernel32.NewProc("AssignProcessToJobObject"), dtKernel32.NewProc("TerminateJobObject"), syscall.NewLazyDLL("ntdll.dll").NewProc("NtResumeProcess")
)

type dtExtendedJobLimit struct {
	processTime, jobTime                           int64
	flags                                          uint32
	minWorking, maxWorking                         uintptr
	active                                         uint32
	affinity                                       uintptr
	priority, scheduling                           uint32
	io                                             [6]uint64
	processMemory, jobMemory, peakProcess, peakJob uintptr
}

func startOwnedSuite(cmd *exec.Cmd) (func(), error) {
	job, _, err := dtCreateJob.Call(0, 0)
	if job == 0 {
		return func() {}, fmt.Errorf("create suite job object: %w", err)
	}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			_, _, _ = dtTerminateJob.Call(job, 1)
			_ = syscall.CloseHandle(syscall.Handle(job))
			doIf(cmd.Process != nil, func() { _ = cmd.Process.Kill() })
		})
	}
	abort := func(f string, a ...any) (func(), error) {
		cleanup()
		_ = cmd.Wait()
		return func() {}, fmt.Errorf(f, a...)
	}
	limits := dtExtendedJobLimit{flags: 0x2000}
	if ok, _, e := dtSetJob.Call(job, 9, uintptr(unsafe.Pointer(&limits)), unsafe.Sizeof(limits)); ok == 0 {
		cleanup()
		return func() {}, fmt.Errorf("set kill-on-close suite job: %w", e)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x4}
	if err := cmd.Start(); err != nil {
		cleanup()
		return func() {}, err
	}
	proc, err := syscall.OpenProcess(0x1|0x100|0x800, false, uint32(cmd.Process.Pid))
	if err != nil {
		return abort("open suspended suite process: %w", err)
	}
	defer syscall.CloseHandle(proc)
	if ok, _, e := dtAssignJob.Call(job, uintptr(proc)); ok == 0 {
		return abort("assign suite process to job: %w", e)
	}
	if status, _, _ := dtResumeJob.Call(uintptr(proc)); status != 0 {
		return abort("resume suite process: status %#x", status)
	}
	return cleanup, nil
}
