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
	dtKernel32      = syscall.NewLazyDLL("kernel32.dll")
	dtCreateJob     = dtKernel32.NewProc("CreateJobObjectW")
	dtSetJob        = dtKernel32.NewProc("SetInformationJobObject")
	dtAssignJob     = dtKernel32.NewProc("AssignProcessToJobObject")
	dtTerminateJob  = dtKernel32.NewProc("TerminateJobObject")
	dtResumeProcess = syscall.NewLazyDLL("ntdll.dll").NewProc("NtResumeProcess")
)

type dtBasicJobLimit struct {
	processTime, jobTime   int64
	flags                  uint32
	minWorking, maxWorking uintptr
	active                 uint32
	affinity               uintptr
	priority, scheduling   uint32
}

type dtExtendedJobLimit struct {
	basic                                          dtBasicJobLimit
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
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		})
	}
	limits := dtExtendedJobLimit{}
	limits.basic.flags = 0x2000 // JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if ok, _, e := dtSetJob.Call(job, 9, uintptr(unsafe.Pointer(&limits)), unsafe.Sizeof(limits)); ok == 0 {
		cleanup()
		return func() {}, fmt.Errorf("set kill-on-close suite job: %w", e)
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
		return func() {}, fmt.Errorf("open suspended suite process: %w", err)
	}
	defer syscall.CloseHandle(proc)
	if ok, _, e := dtAssignJob.Call(job, uintptr(proc)); ok == 0 {
		cleanup()
		_ = cmd.Wait()
		return func() {}, fmt.Errorf("assign suite process to job: %w", e)
	}
	if status, _, _ := dtResumeProcess.Call(uintptr(proc)); status != 0 {
		cleanup()
		_ = cmd.Wait()
		return func() {}, fmt.Errorf("resume suite process: status %#x", status)
	}
	return cleanup, nil
}
