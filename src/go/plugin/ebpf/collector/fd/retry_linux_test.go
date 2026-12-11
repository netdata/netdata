//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

// SPDX-License-Identifier: GPL-3.0-or-later

package fd

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/fd"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/posixshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const (
	retryChildRole = "NETDATA_TEST_FD_WRITER_RETRY_ROLE"
	noChroot       = 77
	retryInterval  = 2

	// v6 paths and 64-bit ABI offsets from pid_shm_v6.h and snapshot_header.h.
	retrySHMPath  = "/dev/shm/netdata_shm_integration_ebpfgo_v6"
	retrySemPath  = posixshm.SemaphorePathPrefix + "netdata_sem_integration_ebpfgo_v6"
	v6HeaderSize  = 24
	v6RowSize     = 584
	v6CommitStamp = 8
	v6FDOffset    = v6HeaderSize + 256
)

func TestManagedFDWriterRetriesAfterContention(t *testing.T) {
	if role := os.Getenv(retryChildRole); role != "" {
		runFDWriterRetryChild(t, role)
		return
	}
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "dev", "shm"), 0o700))
	binaryPath, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	var namespace *syscall.SysProcAttr
	run := func(role string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, binaryPath, "-test.run=^"+t.Name()+"$")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), retryChildRole+"="+role)
		cmd.SysProcAttr = namespace
		return cmd.CombinedOutput()
	}

	output, err := run("seed")
	if chrootUnavailable(err) {
		// A single-ID user namespace supplies CAP_SYS_CHROOT without host root.
		namespace = &syscall.SysProcAttr{
			Cloneflags:  unix.CLONE_NEWUSER,
			UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		}
		output, err = run("seed")
		if chrootUnavailable(err) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EINVAL) ||
			errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EUSERS) {
			t.Skipf("cannot isolate the production v6 paths with chroot or a user namespace: %v\n%s", err, output)
		}
	}
	require.NoError(t, err, "seed abandoned PID writer: %s", output)
	output, err = run("retry")
	require.NoError(t, err, "collect with competing jobs: %s", output)
}

func chrootUnavailable(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == noChroot
}

func runFDWriterRetryChild(t *testing.T, role string) {
	t.Helper()
	require.Contains(t, []string{"seed", "retry"}, role)
	hostRoot, err := os.Stat("/")
	require.NoError(t, err)
	testRoot, err := os.Stat(".")
	require.NoError(t, err)
	require.False(t, os.SameFile(hostRoot, testRoot), "the child must use a private root")
	if err := unix.Chroot("."); errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
		os.Exit(noChroot)
	} else {
		require.NoError(t, err)
	}
	require.NoError(t, os.Chdir("/"))
	_, err = os.Stat("/dev/shm")
	require.NoError(t, err)

	if role == "seed" {
		writer, err := pidshm.Open()
		require.NoError(t, err)
		row := pidshm.CachestatRow{PID: 12, CT: 25, Comm: "old-cache"}
		require.NoError(t, writer.Publish(pidshm.Snapshot{
			CachestatInterval: 4,
			Rows:              []pidshm.Row{{Cachestat: &row}},
		}))
		// Exit with both names still present to leave a dead publisher.
		return
	}

	testFDWriterRetry(t)
}

func testFDWriterRetry(t *testing.T) {
	old, oldSHM := openRetryObject(t, retrySHMPath)
	// Keep both old inodes pinned so a new generation cannot reuse their numbers.
	_, oldSem := openRetryObject(t, retrySemPath)
	oldSnapshot := readRetrySnapshot(t, old)
	require.NotZero(t, binary.NativeEndian.Uint64(oldSnapshot[v6CommitStamp:]))

	// A reaped fixture can still hold its native flock. Wait for the lock
	// to be ours before making both jobs encounter it.
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		assert.NoError(check, unix.Flock(int(old.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	}, 5*time.Second, time.Millisecond)

	var stamp atomic.Uint64
	stamp.Store(101)
	contenders := []*fdWriterContender{
		newFDWriterContender(t, "fd-first", &stamp),
		newFDWriterContender(t, "fd-second", &stamp),
	}
	for _, contender := range contenders {
		require.ErrorIs(t, contender.collect(t), unix.EWOULDBLOCK, "%s", contender.name)
	}
	require.True(t, os.SameFile(oldSHM, retryFileInfo(t, retrySHMPath)))
	require.True(t, os.SameFile(oldSem, retryFileInfo(t, retrySemPath)))
	require.Equal(t, oldSnapshot, readRetrySnapshot(t, old))
	require.NoError(t, unix.Flock(int(old.Fd()), unix.LOCK_UN))

	stamp.Store(102)
	for i, contender := range contenders {
		contender.reader.counts.Open += uint64(5 + i)
		contender.reader.counts.Close += 4
		contender.reader.counts.OpenErrors += 2
		contender.reader.counts.CloseErrors++
	}
	winner, loser := contenders[0], contenders[1]
	require.NoError(t, winner.collect(t), "first collection after lock release")

	active, activeSHM := openRetryObject(t, retrySHMPath)
	_, activeSem := openRetryObject(t, retrySemPath)
	require.False(t, os.SameFile(oldSHM, activeSHM), "SHM name retained the old generation")
	require.False(t, os.SameFile(oldSem, activeSem), "semaphore name retained the old generation")
	binary.NativeEndian.PutUint64(oldSnapshot[v6CommitStamp:], 0)
	require.Equal(t, oldSnapshot, readRetrySnapshot(t, old), "takeover only invalidates the old commit stamp")

	current := readRetrySnapshot(t, active)
	read32, read64 := binary.NativeEndian.Uint32, binary.NativeEndian.Uint64
	require.EqualValues(t, 0x18, read32(current[0:]), "FD calls and errors flags")
	require.EqualValues(t, retryInterval, read32(current[4:]))
	require.NotZero(t, read64(current[v6CommitStamp:]))
	require.EqualValues(t, 1, read32(current[16:]), "committed row count")
	require.EqualValues(t, os.Getpid(), read32(current[20:]), "publisher PID")
	require.EqualValues(t, 7, read32(current[v6HeaderSize:]))
	comm, _, _ := bytes.Cut(current[v6HeaderSize+4:v6HeaderSize+100], []byte{0})
	require.Equal(t, winner.name, string(comm))
	fd := current[v6FDOffset:]
	require.EqualValues(t, 102, read64(fd[0:]), "second collection stamp")
	require.EqualValues(t, 5, read32(fd[8:]), "open calls")
	require.EqualValues(t, 4, read32(fd[12:]), "close calls")
	require.EqualValues(t, 2, read32(fd[16:]), "open errors")
	require.EqualValues(t, 1, read32(fd[20:]), "close errors")
	require.EqualValues(t, retryInterval, read32(fd[24:]), "FD row interval")

	// Compare against the winner's own commit after each losing collection.
	for _, sampleStamp := range []uint64{102, 103} {
		stamp.Store(sampleStamp)
		loser.reader.counts.Open++
		require.ErrorIs(t, loser.collect(t), unix.EBUSY)
		reopened, reopenedSHM := openRetryObject(t, retrySHMPath)
		require.True(t, os.SameFile(activeSHM, reopenedSHM))
		require.True(t, os.SameFile(activeSem, retryFileInfo(t, retrySemPath)))
		require.Equal(t, current, readRetrySnapshot(t, reopened), "loser changed the committed snapshot")
	}

	for _, contender := range contenders {
		require.Nil(t, contender.job.Run.Failure())
		require.Zero(t, contender.reader.CloseCount(), "%s stopped during retry", contender.name)
	}
}

type fdWriterContender struct {
	name      string
	reader    *controlledPIDMap
	job       *ebpftest.Job[native.Snapshot]
	publishes <-chan error
}

func newFDWriterContender(t *testing.T, name string, stamp *atomic.Uint64) *fdWriterContender {
	t.Helper()
	reader := &controlledPIDMap{
		Reader: ebpftest.NewReader[native.Snapshot](t.Context()),
		counts: native.Snapshot{Open: 37, Close: 20, OpenErrors: 6, CloseErrors: 3},
	}
	c := New(pidpublish.New())
	c.CollectPIDs, c.ReportErrors, c.UpdateEvery = true, true, retryInterval
	c.open = func(pids bool) (native.Reader, error) {
		if !pids {
			return nil, errors.New("PID collection is disabled")
		}
		return reader, nil
	}
	c.pidSources = pidtracker.Sources{
		Task: func(uint32) taskidentity.Stat {
			return taskidentity.Stat{Start: 5, Comm: name, Present: true}
		},
		PublicationTime: func() (uint64, error) { return stamp.Load(), nil },
	}

	publishes := make(chan error, 4)
	startPIDs := c.startPIDs
	c.startPIDs = func(interval int, reportErrors bool) (pidOutput, error) {
		output, err := startPIDs(interval, reportErrors)
		if err != nil {
			return nil, err
		}
		return observedFDWriter{pidOutput: output, publishes: publishes}, nil
	}
	job := ebpftest.NewJob[native.Snapshot](t, name, c, retryInterval)
	job.Start()
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())
	return &fdWriterContender{name: name, reader: reader, job: job, publishes: publishes}
}

// Observe native results while keeping the real service and writer on the collection path.
type observedFDWriter struct {
	pidOutput
	publishes chan<- error
}

func (w observedFDWriter) Publish(rows []pidshm.FDRow) error {
	err := w.pidOutput.Publish(rows)
	w.publishes <- err
	return err
}

func (c *fdWriterContender) collect(t *testing.T) error {
	t.Helper()
	wire := c.job.Collect(c.reader.Reader, readResult{Snapshot: c.reader.counts})
	require.Contains(t, wire, "SET 'success' = 1", "%s", c.name)
	return ebpftest.Receive(t, c.publishes)
}

func openRetryObject(t *testing.T, path string) (*os.File, os.FileInfo) {
	t.Helper()
	file, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = file.Close() })
	info, err := file.Stat()
	require.NoError(t, err)
	return file, info
}

func retryFileInfo(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info
}

func readRetrySnapshot(t *testing.T, file *os.File) []byte {
	t.Helper()
	data := make([]byte, v6HeaderSize+v6RowSize)
	_, err := file.ReadAt(data, 0)
	require.NoError(t, err)
	return data
}
