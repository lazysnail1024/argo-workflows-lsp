package cli

import (
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

var (
	kernel                                                    = syscall.NewLazyDLL("kernel32.dll")
	createJob, setJob, assignJob, terminateJob, resumeProcess = kernel.NewProc("CreateJobObjectW"), kernel.NewProc("SetInformationJobObject"), kernel.NewProc("AssignProcessToJobObject"), kernel.NewProc("TerminateJobObject"), syscall.NewLazyDLL("ntdll.dll").NewProc("NtResumeProcess")
)

type extendedJobLimit struct {
	processTime, jobTime                           int64
	flags                                          uint32
	minWorking, maxWorking                         uintptr
	active                                         uint32
	affinity                                       uintptr
	priority, scheduling                           uint32
	io                                             [6]uint64
	processMemory, jobMemory, peakProcess, peakJob uintptr
}

func startTool(cmd *exec.Cmd) (func(), error) {
	job, _, err := createJob.Call(0, 0)
	if job == 0 {
		return func() {}, fmt.Errorf("create process job: %w", err)
	}
	jobMu, once, closed := sync.Mutex{}, sync.Once{}, false
	cleanup := func() {
		once.Do(func() {
			jobMu.Lock()
			closed = true
			terminateJob.Call(job, 1)
			syscall.CloseHandle(syscall.Handle(job))
			jobMu.Unlock()
		})
	}
	limits := extendedJobLimit{flags: 0x2000}
	if ok, _, e := setJob.Call(job, 9, uintptr(unsafe.Pointer(&limits)), unsafe.Sizeof(limits)); ok == 0 {
		cleanup()
		return func() {}, fmt.Errorf("set kill-on-close job: %w", e)
	}
	cmd.SysProcAttr, cmd.Cancel = &syscall.SysProcAttr{CreationFlags: 0x4}, func() error { cleanup(); return nil }
	jobMu.Lock()
	abort := func(msg string, e error) (func(), error) {
		jobMu.Unlock()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		cleanup()
		return func() {}, fmt.Errorf(msg, e)
	}
	if e := cmd.Start(); e != nil {
		jobMu.Unlock()
		cleanup()
		return func() {}, e
	}
	if closed {
		jobMu.Unlock()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return func() {}, fmt.Errorf("process job closed during start")
	}
	process, e := syscall.OpenProcess(0x1|0x100|0x800, false, uint32(cmd.Process.Pid))
	if e != nil {
		return abort("open suspended process: %w", e)
	}
	defer syscall.CloseHandle(process)
	if ok, _, e := assignJob.Call(job, uintptr(process)); ok == 0 {
		return abort("assign process job: %w", e)
	}
	if status, _, _ := resumeProcess.Call(uintptr(process)); status != 0 {
		return abort("resume assigned process: %w", fmt.Errorf("status %#x", status))
	}
	jobMu.Unlock()
	return cleanup, nil
}
