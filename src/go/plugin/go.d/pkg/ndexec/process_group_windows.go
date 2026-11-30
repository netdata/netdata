// SPDX-License-Identifier: GPL-3.0-or-later

//go:build windows

package ndexec

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// startCommand runs the command in a Job Object, which every process it starts joins, so cancellation can end them
// all. The command starts suspended and runs only once it is in the job: assigned after it runs, it could first start
// children outside the job. The job sets no limits, so like a Unix process group it does not end the processes a
// command leaves behind when it exits on its own.
func startCommand(cmd *exec.Cmd) (func() error, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create job object: %w", err)
	}

	// Cancel can run as soon as cmd.Start returns, before the command is in the job.
	var mu sync.Mutex
	inJob, canceled := false, false
	cmd.Cancel = func() error {
		mu.Lock()
		defer mu.Unlock()
		canceled = true
		if !inJob {
			// startCommand ends the suspended command itself.
			return nil
		}
		return windows.TerminateJobObject(job, 1)
	}
	cmd.WaitDelay = commandWaitDelay
	// A copy, so that a SysProcAttr shared with commands started elsewhere does not start them suspended.
	var attr syscall.SysProcAttr
	if cmd.SysProcAttr != nil {
		attr = *cmd.SysProcAttr
	}
	attr.CreationFlags |= windows.CREATE_SUSPENDED
	cmd.SysProcAttr = &attr

	if err := cmd.Start(); err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}

	mu.Lock()
	if !canceled {
		err = runInJob(cmd.Process, job)
		inJob = err == nil
	}
	mu.Unlock()

	if !inJob {
		// Still suspended, so it has started nothing that could outlive it.
		_ = cmd.Process.Kill()
	}
	if err != nil {
		_ = cmd.Wait()
		_ = windows.CloseHandle(job)
		return nil, err
	}
	return func() error {
		defer func() { _ = windows.CloseHandle(job) }()
		return cmd.Wait()
	}, nil
}

func runInJob(process *os.Process, job windows.Handle) error {
	var assignErr error
	if err := process.WithHandle(func(handle uintptr) {
		assignErr = windows.AssignProcessToJobObject(job, windows.Handle(handle))
	}); err != nil {
		return err
	}
	if assignErr != nil {
		return fmt.Errorf("assign to job object: %w", assignErr)
	}
	if err := resumeProcess(uint32(process.Pid)); err != nil {
		return fmt.Errorf("resume: %w", err)
	}
	return nil
}

// resumeProcess resumes the threads of a process created suspended. os/exec closes the handle of its only thread, so
// the thread is found in a snapshot.
func resumeProcess(pid uint32) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(snapshot) }()

	entry := windows.ThreadEntry32{
		Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{})),
	}
	resumed := 0
	next := windows.Thread32First(snapshot, &entry)
	for ; next == nil; next = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		if err := resumeThread(entry.ThreadID); err != nil {
			return err
		}
		resumed++
	}
	if !errors.Is(next, windows.ERROR_NO_MORE_FILES) {
		return next
	}
	if resumed == 0 {
		return errors.New("no thread found")
	}
	return nil
}

func resumeThread(id uint32) error {
	thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, id)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(thread) }()
	_, err = windows.ResumeThread(thread)
	return err
}
