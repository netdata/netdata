//go:build linux && cgo && netdata_ebpf_libbpf

// SPDX-License-Identifier: GPL-3.0-or-later

package pidshm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	fixturePrefix = "/nd_test_pidshm_"
	headerSize    = 24
	rowSize64     = 584
)

type testObjects struct {
	shm string
	sem string
}

func newTestObjects(t *testing.T) testObjects {
	t.Helper()
	prefix := fmt.Sprintf("%s%d_%x", fixturePrefix, os.Getpid(), rand.Uint64())
	names := testObjects{shm: prefix + "_shm", sem: prefix + "_sem"}
	t.Cleanup(func() {
		_ = os.Remove(names.shmPath())
		_ = os.Remove(names.semPath())
	})
	return names
}

func (n testObjects) shmPath() string { return "/dev/shm" + n.shm }
func (n testObjects) semPath() string { return semaphorePathPrefix + strings.TrimPrefix(n.sem, "/") }

func openFixture(t *testing.T, names testObjects) Writer {
	t.Helper()
	writer, err := openNamed(names.shm, names.sem)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(writer.Close)
	return writer
}

func cachestatSnapshot(interval uint32, rows ...CachestatRow) Snapshot {
	snapshot := Snapshot{CachestatInterval: interval}
	for i := range rows {
		snapshot.Rows = append(snapshot.Rows, Row{Cachestat: &rows[i]})
	}
	return snapshot
}

func publish(t *testing.T, writer Writer, snapshot Snapshot) {
	t.Helper()
	if err := writer.Publish(snapshot); err != nil {
		t.Fatal(err)
	}
}

func readPrefix(t *testing.T, reader io.ReaderAt, size int) []byte {
	t.Helper()
	data := make([]byte, size)
	if _, err := reader.ReadAt(data, 0); err != nil {
		t.Fatal(err)
	}
	return data
}

func openSnapshot(t *testing.T, names testObjects) *os.File {
	t.Helper()
	file, err := os.Open(names.shmPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return file
}

func namedFile(t *testing.T, path string) os.FileInfo {
	t.Helper()
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return stat
}

func checkNameGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be removed, got %v", path, err)
	}
}

func TestV6CachestatSnapshotAndCleanReopen(t *testing.T) {
	if strconv.IntSize != 64 {
		t.Skip("v6 offset assertions below describe the 64-bit C ABI")
	}
	names := newTestObjects(t)
	writer := openFixture(t, names)
	shmStat := namedFile(t, names.shmPath())
	if size := shmStat.Size(); size != headerSize+32768*rowSize64 {
		t.Fatalf("mapping size = %d", size)
	}
	semStat := namedFile(t, names.semPath())
	first := openSnapshot(t, names)
	publish(t, writer, cachestatSnapshot(7,
		CachestatRow{
			PID:      11,
			Comm:     "cache\x00discarded",
			CT:       22,
			Ratio:    33,
			Dirty:    -44,
			Hit:      55,
			Miss:     66,
			Current:  Counters{77, 88, 99, 110},
			Previous: Counters{121, 132, 143, 154},
		},
		CachestatRow{PID: 200, Comm: strings.Repeat("x", 100), CT: 1},
	))

	snapshot := readPrefix(t, first, headerSize+2*rowSize64)
	read32 := binary.NativeEndian.Uint32
	read64 := binary.NativeEndian.Uint64
	if read32(snapshot[0:]) != 1 || read32(snapshot[4:]) != 7 || read64(snapshot[8:]) == 0 ||
		read32(snapshot[16:]) != 2 || read32(snapshot[20:]) != uint32(os.Getpid()) {
		t.Fatalf("unexpected v6 snapshot header %x", snapshot[:headerSize])
	}

	row := snapshot[headerSize : headerSize+rowSize64]
	want := make([]byte, rowSize64)
	binary.NativeEndian.PutUint32(want[0:], 11)
	copy(want[4:100], "cache")
	for i, value := range []int64{22, 33, -44, 55, 66} {
		binary.NativeEndian.PutUint64(want[104+i*8:], uint64(value))
	}
	for i, value := range []uint32{77, 88, 99, 110, 121, 132, 143, 154} {
		binary.NativeEndian.PutUint32(want[144+i*4:], value)
	}
	if !bytes.Equal(row, want) {
		t.Fatalf("unexpected v6 cachestat row %x", row[:176])
	}
	second := snapshot[headerSize+rowSize64:]
	if read32(second) != 200 || string(second[4:99]) != strings.Repeat("x", 95) || second[99] != 0 {
		t.Fatalf("unexpected PID or long comm in second row %x", second[:100])
	}

	publish(t, writer, cachestatSnapshot(7, CachestatRow{PID: 300, Comm: "new", CT: 3}))
	snapshot = readPrefix(t, first, headerSize+2*rowSize64)
	if read32(snapshot[16:]) != 1 || read32(snapshot[headerSize:]) != 300 ||
		!bytes.Equal(snapshot[headerSize+rowSize64:], make([]byte, rowSize64)) {
		t.Fatal("snapshot did not replace rows and clear the vacated slot")
	}
	publish(t, writer, cachestatSnapshot(7))
	snapshot = readPrefix(t, first, headerSize)
	if read32(snapshot) != 1 || read32(snapshot[16:]) != 0 || read64(snapshot[8:]) == 0 {
		t.Fatal("empty snapshot must retain the live cachestat flag")
	}
	if err := writer.Publish(cachestatSnapshot(7, CachestatRow{PID: 2}, CachestatRow{PID: 1})); err == nil {
		t.Fatal("unsorted rows must be rejected")
	}
	if !bytes.Equal(snapshot, readPrefix(t, first, headerSize)) {
		t.Fatal("rejecting unsorted rows modified the live header")
	}

	// A reader that already saw the old commit stamp can finish copying this
	// same snapshot while the writer withdraws it, including its nonzero count.
	publish(t, writer, cachestatSnapshot(7, CachestatRow{PID: 400, CT: 4}))
	committed := readPrefix(t, first, headerSize+rowSize64)
	writer.Close()
	checkNameGone(t, names.shmPath())
	checkNameGone(t, names.semPath())
	retired := readPrefix(t, first, len(committed))
	binary.NativeEndian.PutUint64(committed[8:], 0)
	if !bytes.Equal(committed, retired) {
		t.Fatal("withdrawal must invalidate the stamp and preserve the committed row and its header")
	}
	reopened := openFixture(t, names)
	publish(t, reopened, cachestatSnapshot(8, CachestatRow{PID: 11, CT: 2}))
	if os.SameFile(shmStat, namedFile(t, names.shmPath())) ||
		os.SameFile(semStat, namedFile(t, names.semPath())) {
		t.Fatal("reopen reused the original mapping or semaphore")
	}
}

func TestV6MixedSnapshotAndDCStatWithdrawal(t *testing.T) {
	if strconv.IntSize != 64 {
		t.Skip("v6 offset assertions below describe the 64-bit C ABI")
	}
	names := newTestObjects(t)
	writer := openFixture(t, names)
	shmStat := namedFile(t, names.shmPath())
	cache := CachestatRow{PID: 20, Start: 100, Comm: "old-name", CT: 31, Hit: 50}
	dc := DCStatRow{
		PID:      20,
		Start:    100,
		Comm:     "new-name",
		CT:       41,
		Current:  DCStatCounters{1<<34 + 1100, 1<<34 + 260, 1<<34 + 60},
		Previous: DCStatCounters{1<<34 + 1000, 1<<34 + 200, 1<<34 + 50},
	}
	snapshot := Snapshot{CachestatInterval: 2, DCStatInterval: 7, Rows: []Row{{Cachestat: &cache, DCStat: &dc}}}
	file := openSnapshot(t, names)
	publish(t, writer, snapshot)
	data := readPrefix(t, file, headerSize+rowSize64)
	read32, read64 := binary.NativeEndian.Uint32, binary.NativeEndian.Uint64
	if read32(data) != 0x05 || read32(data[4:]) != 7 || read64(data[8:]) == 0 || read32(data[16:]) != 1 {
		t.Fatalf("unexpected mixed v6 header %x", data[:headerSize])
	}
	row := data[headerSize:]
	want := make([]byte, rowSize64)
	binary.NativeEndian.PutUint32(want, 20)
	copy(want[4:100], "new-name")
	binary.NativeEndian.PutUint64(want[104:], 31) // cachestat CT
	binary.NativeEndian.PutUint64(want[128:], 50) // cachestat hit
	for i, value := range []uint64{41, 90, 100, 1<<34 + 1100, 1<<34 + 260, 1<<34 + 60, 1<<34 + 1000, 1<<34 + 200, 1<<34 + 50} {
		binary.NativeEndian.PutUint64(want[176+i*8:], value)
	}
	binary.NativeEndian.PutUint32(want[248:], 7)
	if !bytes.Equal(row, want) {
		t.Fatalf("unexpected v6 mixed row %x", row[:256])
	}

	publish(t, writer, Snapshot{DCStatInterval: 7})
	data = readPrefix(t, file, len(data))
	if read32(data) != 0x04 || read32(data[4:]) != 7 || read64(data[8:]) == 0 || read32(data[16:]) != 0 ||
		!bytes.Equal(data[headerSize:], make([]byte, rowSize64)) {
		t.Fatal("empty dcstat sample should stay live and clear the previous combined row")
	}
	publish(t, writer, cachestatSnapshot(2, cache))
	data = readPrefix(t, file, len(data))
	if read32(data) != 0x01 || read32(data[4:]) != 2 || read32(data[16:]) != 1 ||
		read64(data[headerSize+104:]) != cache.CT || !bytes.Equal(data[headerSize+176:], make([]byte, rowSize64-176)) {
		t.Fatal("dcstat withdrawal should leave cachestat live with its original CT")
	}
	if !os.SameFile(shmStat, namedFile(t, names.shmPath())) {
		t.Fatal("updating the active contributions replaced the shared mapping")
	}
}

func TestV6ModuleCombinations(t *testing.T) {
	if strconv.IntSize != 64 {
		t.Skip("v6 offset assertions below describe the 64-bit C ABI")
	}
	names := newTestObjects(t)
	writer := openFixture(t, names)
	shmStat := namedFile(t, names.shmPath())
	file := openSnapshot(t, names)
	cache := CachestatRow{PID: 20, Start: 100, Comm: "cache", CT: 31, Hit: 50}
	dc := DCStatRow{PID: 20, Start: 100, Comm: "dc", CT: 41}
	fd := FDRow{PID: 20, Start: 100, Comm: "fd", CT: 51, Open: 4, Close: 8, OpenErrors: 11, CloseErrors: 12}
	socket := SocketRow{
		PID: 20, Start: 100, Comm: "socket", CT: 45, WindowSeconds: 13,
		BytesSent: 1<<34 + 1, BytesReceived: 1<<35 + 2,
		TCPSent: 3, TCPReceived: 4, UDPSent: 5, UDPReceived: 6,
		TCPClose: 7, TCPConnectIPv4: 8, TCPConnectIPv6: 9,
	}
	for _, tc := range []struct {
		name        string
		flags       uint32
		interval    uint32
		cache       bool
		dc          bool
		fd          bool
		socket      bool
		reportError bool
	}{
		{name: "fd errors on", flags: 0x18, interval: 3, fd: true, reportError: true},
		{name: "fd errors off", flags: 0x08, interval: 3, fd: true},
		{name: "all errors on", flags: 0x1d, interval: 7, cache: true, dc: true, fd: true, reportError: true},
		{name: "all errors off", flags: 0x0d, interval: 7, cache: true, dc: true, fd: true},
		{name: "socket only", flags: 0x02, interval: 11, socket: true},
		{name: "socket and dc", flags: 0x06, interval: 11, dc: true, socket: true},
		{name: "socket with all other modules", flags: 0x1f, interval: 11, cache: true, dc: true, fd: true, socket: true, reportError: true},
		{name: "cache and fd", flags: 0x09, interval: 3, cache: true, fd: true},
		{name: "dc and fd", flags: 0x1c, interval: 7, dc: true, fd: true, reportError: true},
		{name: "cache and dc", flags: 0x05, interval: 7, cache: true, dc: true, reportError: true},
		{name: "cache", flags: 0x01, interval: 2, cache: true},
		{name: "dc", flags: 0x04, interval: 7, dc: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := Snapshot{FDReportErrors: tc.reportError}
			var row Row
			want := make([]byte, rowSize64)
			put32, put64 := binary.NativeEndian.PutUint32, binary.NativeEndian.PutUint64
			put32(want, 20)
			comm := cache.Comm
			if tc.cache {
				row.Cachestat, snapshot.CachestatInterval = &cache, 2
				put64(want[104:], cache.CT)
				put64(want[128:], uint64(cache.Hit))
			}
			if tc.dc {
				row.DCStat, snapshot.DCStatInterval = &dc, 7
				comm = dc.Comm
				put64(want[176:], dc.CT)
				put32(want[248:], 7)
			}
			if tc.fd {
				row.FD, snapshot.FDInterval = &fd, 3
				comm = fd.Comm
				put64(want[256:], fd.CT)
				put32(want[264:], fd.Open)
				put32(want[268:], fd.Close)
				if tc.reportError {
					put32(want[272:], fd.OpenErrors)
					put32(want[276:], fd.CloseErrors)
				}
				put32(want[280:], 3)
			}
			if tc.socket {
				row.Socket, snapshot.SocketInterval = &socket, 11
				if !tc.fd {
					comm = socket.Comm
				}
				for i, value := range []uint64{1<<34 + 1, 1<<35 + 2, 3, 4, 0, 5, 6, 7, 8, 9} {
					put64(want[392+i*8:], value)
				}
				put32(want[472:], 13)
			}
			copy(want[4:100], comm)
			snapshot.Rows = []Row{row}
			publish(t, writer, snapshot)
			data := readPrefix(t, file, headerSize+rowSize64)
			read32, read64 := binary.NativeEndian.Uint32, binary.NativeEndian.Uint64
			if read32(data) != tc.flags || read32(data[4:]) != tc.interval || read64(data[8:]) == 0 ||
				read32(data[16:]) != 1 || read32(data[20:]) != uint32(os.Getpid()) {
				t.Fatalf("unexpected v6 header %x", data[:headerSize])
			}
			if !bytes.Equal(data[headerSize:], want) {
				t.Fatalf("unexpected v6 row %x", data[headerSize:])
			}
		})
	}
	publish(t, writer, Snapshot{SocketInterval: 11})
	data := readPrefix(t, file, headerSize+rowSize64)
	if binary.NativeEndian.Uint32(data) != 0x02 || binary.NativeEndian.Uint32(data[4:]) != 11 ||
		binary.NativeEndian.Uint32(data[16:]) != 0 || !bytes.Equal(data[headerSize:], make([]byte, rowSize64)) {
		t.Fatal("empty socket sample should stay live and clear the previous row")
	}
	publish(t, writer, Snapshot{FDInterval: 3, FDReportErrors: true})
	data = readPrefix(t, file, headerSize+rowSize64)
	if binary.NativeEndian.Uint32(data) != 0x18 || binary.NativeEndian.Uint32(data[16:]) != 0 ||
		!bytes.Equal(data[headerSize:], make([]byte, rowSize64)) {
		t.Fatal("empty FD sample should stay live and clear the previous row")
	}
	if !os.SameFile(shmStat, namedFile(t, names.shmPath())) {
		t.Fatal("updating the active contributions replaced the shared mapping")
	}
}

func TestLivePublisherIsUntouched(t *testing.T) {
	names := newTestObjects(t)
	writer := openFixture(t, names)
	publish(t, writer, cachestatSnapshot(2, CachestatRow{PID: 16, CT: 23}))
	shmStat := namedFile(t, names.shmPath())
	semStat := namedFile(t, names.semPath())
	first := openSnapshot(t, names)
	header := readPrefix(t, first, headerSize)

	other, err := openNamed(names.shm, names.sem)
	if other != nil {
		other.Close()
		t.Fatal("opened while a publisher was alive")
	}
	if !errors.Is(err, syscall.EBUSY) {
		t.Fatalf("live publisher error = %v", err)
	}
	if !os.SameFile(shmStat, namedFile(t, names.shmPath())) ||
		!os.SameFile(semStat, namedFile(t, names.semPath())) ||
		!bytes.Equal(header, readPrefix(t, first, headerSize)) {
		t.Fatal("second open changed a live generation")
	}
	publish(t, writer, cachestatSnapshot(2))
}

func TestAmbiguousObjectsAreUntouched(t *testing.T) {
	names := newTestObjects(t)
	staleSem := []byte("unidentified")
	if err := os.WriteFile(names.semPath(), staleSem, 0o600); err != nil {
		t.Fatal(err)
	}
	other, err := openNamed(names.shm, names.sem)
	if other != nil {
		other.Close()
		t.Fatal("opened despite an unidentified semaphore")
	}
	if !errors.Is(err, syscall.EEXIST) || !strings.Contains(err.Error(), "clean IPC namespace") {
		t.Fatalf("orphaned semaphore error = %v", err)
	}
	if data, err := os.ReadFile(names.semPath()); err != nil || !bytes.Equal(data, staleSem) {
		t.Fatalf("unidentified semaphore changed: %q, %v", data, err)
	}
	checkNameGone(t, names.shmPath())

	if err := os.WriteFile(names.shmPath(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	other, err = openNamed(names.shm, names.sem)
	if other != nil {
		other.Close()
		t.Fatal("opened despite a zero-length segment")
	}
	if !errors.Is(err, syscall.EINVAL) || namedFile(t, names.shmPath()).Size() != 0 {
		t.Fatalf("ambiguous segment was accepted or modified: %v", err)
	}
}

func TestIncompletePublisherCannotClaimExistingSemaphore(t *testing.T) {
	names, unrelated := newTestObjects(t), newTestObjects(t)
	openFixture(t, unrelated)
	if err := os.Link(unrelated.semPath(), names.semPath()); err != nil {
		t.Fatal(err)
	}
	// A crash can leave only the publisher PID, before sem_open established
	// whether this process owned the semaphore already present at the name.
	child := exec.Command("true")
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	header := make([]byte, headerSize)
	binary.NativeEndian.PutUint32(header[20:], uint32(child.Process.Pid))
	if err := os.WriteFile(names.shmPath(), header, 0o600); err != nil {
		t.Fatal(err)
	}
	shm := namedFile(t, names.shmPath())
	sem := namedFile(t, names.semPath())
	writer, err := openNamed(names.shm, names.sem)
	if writer != nil {
		writer.Close()
		t.Fatal("replaced a semaphore without evidence of publisher ownership")
	}
	if !errors.Is(err, syscall.EEXIST) ||
		!os.SameFile(shm, namedFile(t, names.shmPath())) || !os.SameFile(sem, namedFile(t, names.semPath())) {
		t.Fatalf("ambiguous IPC objects changed or unexpected error: %v", err)
	}
}

// A reaped publisher's file lock can briefly survive its PID. Release both
// contenders only after this inode is available for recovery.
func waitForRecoveryLock(t *testing.T, file *os.File) {
	t.Helper()
	fd := int(file.Fd())
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			t.Fatalf("waiting for recovery lock: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	if err := syscall.Flock(fd, syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
}

func TestDeadPublisherHasOneReplacement(t *testing.T) {
	names := newTestObjects(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestAbandonGenerationFixture$")
	cmd.Env = append(os.Environ(), "NETDATA_TEST_PIDSHM_SHM="+names.shm, "NETDATA_TEST_PIDSHM_SEM="+names.sem)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create stale generation: %v\n%s", err, output)
	}

	first := openSnapshot(t, names)
	oldStamp := binary.NativeEndian.Uint64(readPrefix(t, first, headerSize)[8:])
	if oldStamp == 0 {
		t.Fatal("fixture did not leave a published snapshot")
	}
	shmStat := namedFile(t, names.shmPath())
	semStat := namedFile(t, names.semPath())
	waitForRecoveryLock(t, first)
	start := make(chan struct{})
	type result struct {
		writer Writer
		err    error
	}
	results := make(chan result, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for range 2 {
		go func() {
			ready.Done()
			<-start
			writer, err := openNamed(names.shm, names.sem)
			results <- result{writer, err}
		}()
	}
	ready.Wait()
	close(start)

	var replacement Writer
	for range 2 {
		outcome := <-results
		if outcome.writer != nil {
			t.Cleanup(outcome.writer.Close)
			if replacement != nil {
				t.Fatal("both writers claimed the dead publisher's generation")
			}
			replacement = outcome.writer
		} else {
			t.Logf("competing opener rejected: %v", outcome.err)
		}
	}
	if replacement == nil {
		t.Fatal("no writer recovered the dead publisher")
	}
	publish(t, replacement, cachestatSnapshot(4, CachestatRow{PID: 40, CT: 52}))
	if os.SameFile(shmStat, namedFile(t, names.shmPath())) ||
		os.SameFile(semStat, namedFile(t, names.semPath())) {
		t.Fatal("dead publisher recovery failed to rotate both names")
	}
	if binary.NativeEndian.Uint64(readPrefix(t, first, headerSize)[8:]) != 0 {
		t.Fatal("retained mapping still identifies dead publisher's snapshot as live")
	}
	fresh := readPrefix(t, openSnapshot(t, names), headerSize+4)
	if binary.NativeEndian.Uint64(fresh[8:]) <= oldStamp || binary.NativeEndian.Uint32(fresh[16:]) != 1 ||
		binary.NativeEndian.Uint32(fresh[20:]) != uint32(os.Getpid()) || binary.NativeEndian.Uint32(fresh[headerSize:]) != 40 {
		t.Fatalf("replacement did not publish its new row: %x", fresh)
	}
}

func TestAbandonGenerationFixture(t *testing.T) {
	names := testObjects{shm: os.Getenv("NETDATA_TEST_PIDSHM_SHM"), sem: os.Getenv("NETDATA_TEST_PIDSHM_SEM")}
	if !strings.HasPrefix(names.shm, fixturePrefix) || !strings.HasPrefix(names.sem, fixturePrefix) {
		return
	}
	writer, err := openNamed(names.shm, names.sem)
	if err != nil {
		t.Fatal(err)
	}
	publish(t, writer, cachestatSnapshot(4, CachestatRow{PID: 12, CT: 25}))
	// Process exit deliberately leaves both names and the committed snapshot behind.
}

func TestRecoverDeadSemaphoreHolder(t *testing.T) {
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("a C compiler is needed for the independent POSIX semaphore fixture")
	}
	helper := filepath.Join(t.TempDir(), "abandon-semaphore")
	cmd := exec.Command(compiler, "-o", helper, "testdata/abandon_semaphore.c", "-pthread", "-lrt")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build POSIX semaphore fixture: %v\n%s", err, output)
	}

	names := newTestObjects(t)
	writer := openFixture(t, names)
	cache := CachestatRow{PID: 10, CT: 11}
	dc := DCStatRow{PID: 20, CT: 21}
	before := Snapshot{CachestatInterval: 2, DCStatInterval: 7, Rows: []Row{{Cachestat: &cache}, {DCStat: &dc}}}
	publish(t, writer, before)
	first := openSnapshot(t, names)
	committed := readPrefix(t, first, headerSize)
	shmStat := namedFile(t, names.shmPath())
	semStat := namedFile(t, names.semPath())
	if output, err := exec.Command(helper, names.sem).CombinedOutput(); err != nil {
		t.Fatalf("abandon semaphore: %v\n%s", err, output)
	}
	candidate := Snapshot{DCStatInterval: 7, Rows: []Row{{DCStat: &dc}}}
	for range 2 {
		if err := writer.Publish(candidate); !errors.Is(err, syscall.ETIMEDOUT) {
			t.Fatalf("expected semaphore timeout, got %v", err)
		}
		if !os.SameFile(shmStat, namedFile(t, names.shmPath())) ||
			!os.SameFile(semStat, namedFile(t, names.semPath())) ||
			!bytes.Equal(committed, readPrefix(t, first, headerSize)) {
			t.Fatal("timeout changed the published generation")
		}
	}
	publish(t, writer, candidate)
	if os.SameFile(shmStat, namedFile(t, names.shmPath())) ||
		os.SameFile(semStat, namedFile(t, names.semPath())) {
		t.Fatal("semaphore recovery must rotate both names")
	}
	if binary.NativeEndian.Uint64(readPrefix(t, first, headerSize)[8:]) != 0 {
		t.Fatal("old mapping still claims liveness after semaphore recovery")
	}
	header := readPrefix(t, openSnapshot(t, names), headerSize)
	if binary.NativeEndian.Uint32(header) != 0x04 || binary.NativeEndian.Uint32(header[16:]) != 1 {
		t.Fatal("replacement generation did not publish the peer-only snapshot")
	}
}
