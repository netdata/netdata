// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package process

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestScopedNativeLifecycle(t *testing.T) {
	worker := os.Getenv("NETDATA_EBPF_TEST_SCOPED_PROCESS_WORKER")
	if worker == "" {
		t.Skip("set NETDATA_EBPF_TEST_SCOPED_PROCESS_WORKER in a disposable writable cgroup v2 guest")
	}
	launcher := makeTestCgroup(t, "launcher")
	initial := makeTestCgroup(t, "initial")
	final := makeTestCgroup(t, "final")

	reader, err := OpenScoped(true)
	require.NoError(t, err)
	defer reader.Close()
	before, err := reader.Read()
	require.NoError(t, err)

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var pidns unix.Stat_t
	require.NoError(t, unix.Stat("/proc/thread-self/ns/pid", &pidns))
	source := ProcReader{PIDNamespace: uint32(pidns.Ino), TID: uint32(unix.Gettid())}
	require.NoError(t, reader.SetWitnessReader(source))

	// The launcher attempts a failing clone before its first IPC message.
	// Put it in a known cgroup from its first wake.
	launcherFD, err := os.Open(launcher)
	require.NoError(t, err)
	defer launcherFD.Close()
	cmd, stdin, output := startScopeWorker(t, worker, initial, &syscall.SysProcAttr{
		UseCgroupFD: true,
		CgroupFD:    int(launcherFD.Fd()),
	})
	require.True(t, output.Scan(), "clone3 worker did not report its child PID")
	childPID, err := strconv.Atoi(output.Text())
	require.NoError(t, err)
	proc := fmt.Sprintf("/proc/%d", childPID)
	comm, err := os.ReadFile(filepath.Join(proc, "comm"))
	require.NoError(t, err)
	var start, end unix.Timespec
	require.NoError(t, unix.ClockGettime(unix.CLOCK_MONOTONIC, &start))
	_, err = os.ReadFile(filepath.Join(proc, "stat"))
	require.NoError(t, err)
	require.NoError(t, unix.ClockGettime(unix.CLOCK_MONOTONIC, &end))

	observed := drainUntil(t, reader, func(events []Event) bool {
		return len(eventsOf(events, ProcWitness, uint32(childPID))) > 0
	})
	witness := eventsOf(observed, ProcWitness, uint32(childPID))[0]
	require.Equal(t, uint32(childPID), witness.SubjectPID)
	require.Equal(t, source, witness.Reader)
	require.GreaterOrEqual(t, witness.TimeNS, uint64(start.Nano()))
	require.LessOrEqual(t, witness.TimeNS, uint64(end.Nano()))
	require.NotZero(t, witness.Process.StartBootNS)
	starts := eventsOf(observed, ProcessStart, uint32(childPID))
	require.Len(t, starts, 1)
	require.Equal(t, witness.Process, starts[0].Process)
	require.Equal(t, witness.ImageID, starts[0].ImageID)
	require.Equal(t, inode(t, initial), starts[0].CgroupID)
	failed := eventsOf(observed, FailedCreate, uint32(cmd.Process.Pid))
	require.Len(t, failed, 1)
	require.Equal(t, inode(t, launcher), failed[0].CgroupID)

	finalID := inode(t, final)
	require.NoError(t, os.WriteFile(filepath.Join(final, "cgroup.procs"), []byte(strconv.Itoa(childPID)), 0))
	_, err = stdin.Write([]byte("x"))
	require.NoError(t, err)
	require.True(t, output.Scan(), "new image did not reach user space")
	require.Equal(t, "exec-ready", output.Text())
	newComm, err := os.ReadFile(filepath.Join(proc, "comm"))
	require.NoError(t, err)
	require.Equal(t, comm, newComm)
	_, err = os.ReadFile(filepath.Join(proc, "stat"))
	require.NoError(t, err)
	_, err = stdin.Write([]byte("y"))
	require.NoError(t, err)
	require.True(t, output.Scan(), "exec worker did not leave its child as a zombie")
	require.Equal(t, "zombie", output.Text())
	observed = drainUntil(t, reader, func(events []Event) bool {
		return len(eventsOf(events, TaskExit, uint32(childPID))) == 2
	})
	exits := eventsOf(observed, TaskExit, uint32(childPID))
	threads := eventsOf(observed, ThreadStart, uint32(childPID))
	observation := eventsOf(observed, ProcWitness, uint32(childPID))
	require.NotEmpty(t, observation)
	newImage := observation[0]
	require.Equal(t, witness.Process, newImage.Process)
	require.Equal(t, witness.ImageID+1, newImage.ImageID)
	require.Len(t, threads, 1)
	require.Equal(t, witness.Process, threads[0].Process)
	require.Equal(t, witness.ImageID, threads[0].ImageID)
	require.Equal(t, finalID, threads[0].CgroupID)
	require.NotEqual(t, exits[0].ExitID, exits[1].ExitID)
	for _, event := range exits {
		require.Equal(t, witness.Process, event.Process)
		require.NotZero(t, event.ExitID.Sequence)
		require.Equal(t, finalID, event.CgroupID)
	}
	require.ElementsMatch(t, []uint64{witness.ImageID, newImage.ImageID}, []uint64{exits[0].ImageID, exits[1].ImageID})
	releases := eventsOf(observed, TaskRelease, uint32(childPID))
	require.LessOrEqual(t, len(releases), 1)

	// The final child has exited, but its parent has deliberately not reaped it.
	require.NoError(t, os.Remove(final))
	_, err = stdin.Write([]byte("w"))
	require.NoError(t, err)
	require.NoError(t, cmd.Wait())
	observed = drainUntil(t, reader, func(events []Event) bool {
		return len(releases)+len(eventsOf(events, TaskRelease, uint32(childPID))) == 2
	})
	releases = append(releases, eventsOf(observed, TaskRelease, uint32(childPID))...)
	images := map[ExitIdentity]uint64{exits[0].ExitID: exits[0].ImageID, exits[1].ExitID: exits[1].ImageID}
	for _, event := range releases {
		require.Equal(t, finalID, event.CgroupID)
		require.Equal(t, witness.Process, event.Process)
		require.Equal(t, images[event.ExitID], event.ImageID)
	}
	require.ElementsMatch(t, []ExitIdentity{exits[0].ExitID, exits[1].ExitID},
		[]ExitIdentity{releases[0].ExitID, releases[1].ExitID})

	after, err := reader.Read()
	require.NoError(t, err)
	require.GreaterOrEqual(t, after.Processes-before.Processes, uint64(2))
	require.GreaterOrEqual(t, after.Threads-before.Threads, uint64(1))
	require.GreaterOrEqual(t, after.Exited-before.Exited, uint64(2))
	require.GreaterOrEqual(t, after.Released-before.Released, uint64(2))
	require.GreaterOrEqual(t, after.Failed-before.Failed, uint64(1))
	checkExecutingProcWitness(t, reader, worker)
	reader.Close()

	host, err := Open(true)
	require.NoError(t, err)
	defer host.Close()
	before, err = host.Read()
	require.NoError(t, err)
	require.NoError(t, exec.Command(worker, "exit").Run())
	after, err = host.Read()
	require.NoError(t, err)
	require.Greater(t, after.Processes, before.Processes)
}

func checkExecutingProcWitness(t *testing.T, reader ScopedReader, worker string) {
	t.Helper()
	cmd, stdin, output := startScopeWorker(t, worker, "trace-exec", nil)
	require.True(t, output.Scan(), "waiting for the ptrace exec stop")
	pid, err := strconv.Atoi(output.Text())
	require.NoError(t, err)
	_, err = os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	require.NoError(t, err)
	var observation Event
	drainUntil(t, reader, func(events []Event) bool {
		for _, event := range events {
			if event.Kind == ProcWitness && event.SubjectPID == uint32(pid) {
				observation = event
				return true
			}
		}
		return false
	})
	require.Zero(t, observation.Process.TGID)
	_, err = stdin.Write([]byte("x"))
	require.NoError(t, err)
	require.NoError(t, cmd.Wait())
}

func TestScopedNativePIDNamespaceAndReuse(t *testing.T) {
	worker := os.Getenv("NETDATA_EBPF_TEST_SCOPED_PROCESS_WORKER")
	if worker == "" {
		t.Skip("set NETDATA_EBPF_TEST_SCOPED_PROCESS_WORKER in a disposable guest")
	}
	reader, err := OpenScoped(false)
	require.NoError(t, err)
	defer reader.Close()
	child, input, output := startScopeWorker(t, worker, "namespace", &syscall.SysProcAttr{
		Cloneflags: unix.CLONE_NEWPID | unix.CLONE_NEWNS,
	})
	require.True(t, output.Scan(), "waiting for the worker's PID namespace")
	pidns, err := strconv.ParseUint(output.Text(), 10, 32)
	require.NoError(t, err)
	identity := ProcReader{PIDNamespace: uint32(pidns), TID: 1}
	require.NoError(t, reader.SetWitnessReader(identity))
	_, err = input.Write([]byte("x"))
	require.NoError(t, err)
	require.NoError(t, child.Wait())
	observed := drainUntil(t, reader, func(events []Event) bool {
		return len(eventsOf(events, ProcWitness, uint32(child.Process.Pid))) > 0
	})
	witness := eventsOf(observed, ProcWitness, uint32(child.Process.Pid))[0]
	require.Equal(t, uint32(1), witness.SubjectPID)
	require.Equal(t, identity, witness.Reader)
	require.NotEqual(t, witness.SubjectPID, witness.Process.TGID)

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var hostPIDNS unix.Stat_t
	require.NoError(t, unix.Stat("/proc/thread-self/ns/pid", &hostPIDNS))
	require.NoError(t, reader.SetWitnessReader(ProcReader{PIDNamespace: uint32(hostPIDNS.Ino), TID: uint32(unix.Gettid())}))
	reuser, input, output := startScopeWorker(t, worker, "reuse", nil)
	var generations [2]ProcessIdentity
	for i := range generations {
		require.True(t, output.Scan(), "waiting for a reused PID")
		pid, err := strconv.Atoi(output.Text())
		require.NoError(t, err)
		_, err = os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		require.NoError(t, err)
		events := drainUntil(t, reader, func(events []Event) bool {
			return len(eventsOf(events, ProcWitness, uint32(pid))) > 0
		})
		generations[i] = eventsOf(events, ProcWitness, uint32(pid))[0].Process
		_, err = input.Write([]byte("x"))
		require.NoError(t, err)
	}
	require.NoError(t, reuser.Wait())
	require.Equal(t, generations[0].TGID, generations[1].TGID)
	require.NotEqual(t, generations[0].StartBootNS, generations[1].StartBootNS)
}

func startScopeWorker(t *testing.T, path, mode string, attrs *syscall.SysProcAttr) (*exec.Cmd, io.WriteCloser, *bufio.Scanner) {
	t.Helper()
	cmd := exec.Command(path, mode)
	cmd.SysProcAttr = attrs
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = stdin.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return cmd, stdin, bufio.NewScanner(stdout)
}

func TestScopedNativeRingLoss(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_SCOPED_PROCESS_WORKER") == "" {
		t.Skip("run in a disposable BTF-enabled guest")
	}
	reader, err := OpenScoped(true)
	require.NoError(t, err)
	defer reader.Close()
	before, err := reader.Read()
	require.NoError(t, err)

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var pidns unix.Stat_t
	require.NoError(t, unix.Stat("/proc/thread-self/ns/pid", &pidns))
	require.NoError(t, reader.SetWitnessReader(ProcReader{PIDNamespace: uint32(pidns.Ino), TID: uint32(unix.Gettid())}))
	const burst = 20_000 // This burst exceeds the 1 MiB ring without draining.
	for i := 0; i < burst; i++ {
		if _, err := os.ReadFile("/proc/self/stat"); err != nil {
			t.Fatal(err)
		}
	}
	witnessLoss, err := reader.ReadScopeLoss()
	require.NoError(t, err)
	require.NotZero(t, witnessLoss.AppIdentity)
	witnesses := drainFence(t, reader)
	require.Equal(t, witnessLoss.AppIdentity, witnesses.WitnessLoss)
	require.Equal(t, uint64(burst), witnesses.WitnessLoss+uint64(len(eventsOf(witnesses.Events, ProcWitness, uint32(os.Getpid())))))
	require.NoError(t, reader.SetWitnessReader(ProcReader{}))

	for i := 0; i < burst; i++ {
		if _, _, errno := unix.Syscall(unix.SYS_CLONE3, 0, 0, 0); errno != unix.EINVAL {
			t.Fatalf("clone3 with zero-sized arguments: got %v, want EINVAL", errno)
		}
	}
	activityLoss, err := reader.ReadScopeLoss()
	require.NoError(t, err)
	require.Greater(t, activityLoss.Activity, witnessLoss.Activity)
	require.Equal(t, witnessLoss.AppIdentity, activityLoss.AppIdentity)
	lifecycle := drainFence(t, reader)
	require.GreaterOrEqual(t, lifecycle.Loss, activityLoss.Activity)
	failed := eventsOf(lifecycle.Events, FailedCreate, uint32(os.Getpid()))
	require.Less(t, len(failed), burst)
	require.Equal(t, witnesses.WitnessLoss, lifecycle.WitnessLoss)
	after, err := reader.Read()
	require.NoError(t, err)
	releaseLoss := lifecycle.ReleaseLoss - witnesses.ReleaseLoss
	lifecycleLoss := lifecycle.Loss - witnesses.Loss
	require.LessOrEqual(t, releaseLoss, after.Released-before.Released)
	require.LessOrEqual(t, releaseLoss, lifecycleLoss)
	require.GreaterOrEqual(t, lifecycleLoss-releaseLoss, uint64(burst-len(failed)))
	t.Logf("failed-create burst lost %d lifecycle events, including %d release publications", lifecycleLoss, releaseLoss)
	require.GreaterOrEqual(t, after.Failed-before.Failed, uint64(burst))
}

func drainFence(t *testing.T, reader ScopedReader) Batch {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	first, err := reader.Drain()
	require.NoError(t, err)
	batch := first
	for batch.Consumed < first.Produced && time.Now().Before(deadline) {
		next, err := reader.Drain()
		require.NoError(t, err)
		empty := len(next.Events) == 0
		next.Events = append(batch.Events, next.Events...)
		batch = next
		if empty {
			time.Sleep(time.Millisecond)
		}
	}
	require.GreaterOrEqual(t, batch.Consumed, first.Produced)
	return batch
}

func makeTestCgroup(t *testing.T, name string) string {
	t.Helper()
	path := fmt.Sprintf("/sys/fs/cgroup/netdata-process-test-%d-%s", os.Getpid(), name)
	require.NoError(t, os.Mkdir(path, 0755))
	t.Cleanup(func() {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Errorf("remove test cgroup %s: %v", path, err)
		}
	})
	return path
}

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	var info syscall.Stat_t
	require.NoError(t, syscall.Stat(path, &info))
	return info.Ino
}

func eventsOf(events []Event, kind EventKind, tgid uint32) []Event {
	var selected []Event
	for _, event := range events {
		if event.Kind == kind && event.Process.TGID == tgid {
			selected = append(selected, event)
		}
	}
	return selected
}

func drainUntil(t *testing.T, reader ScopedReader, done func([]Event) bool) []Event {
	t.Helper()
	var events []Event
	deadline := time.Now().Add(10 * time.Second)
	var fence uint64
	for first := true; time.Now().Before(deadline); first = false {
		batch, err := reader.Drain()
		require.NoError(t, err)
		require.Zero(t, batch.Loss)
		require.Zero(t, batch.WitnessLoss)
		if first {
			fence = batch.Produced
		}
		events = append(events, batch.Events...)
		if batch.Consumed >= fence && done(events) {
			return events
		}
		if len(batch.Events) == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	t.Fatalf("timed out draining scoped events: %+v", events)
	return nil
}
