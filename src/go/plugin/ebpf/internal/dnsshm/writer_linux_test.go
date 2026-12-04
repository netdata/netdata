//go:build linux && cgo && netdata_ebpf_libbpf

// SPDX-License-Identifier: GPL-3.0-or-later

package dnsshm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/posixshm"
)

const (
	fixturePrefix = "/nd_test_dnsshm_"
	headerSize    = 24
	rowSize       = 320
	mappingSize   = headerSize + 1000*rowSize
)

type testNames struct {
	shm string
	sem string
}

func newTestNames(t *testing.T) testNames {
	t.Helper()
	prefix := fmt.Sprintf("%s%d_%x", fixturePrefix, os.Getpid(), rand.Uint64())
	names := testNames{shm: prefix + "_shm", sem: prefix + "_sem"}
	t.Cleanup(func() {
		_ = os.Remove(names.shmPath())
		_ = os.Remove(names.semPath())
	})
	return names
}

func (n testNames) shmPath() string { return "/dev/shm" + n.shm }
func (n testNames) semPath() string { return posixshm.SemaphorePathPrefix + n.sem[1:] }

func openTestWriter(t *testing.T, names testNames, interval int) *Writer {
	t.Helper()
	w, err := openNamed(interval, names.shm, names.sem)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)
	return w
}

func openReader(t *testing.T, names testNames) *os.File {
	t.Helper()
	f, err := os.Open(names.shmPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func readPrefix(t *testing.T, f *os.File, n int) []byte {
	t.Helper()
	data := make([]byte, n)
	if _, err := f.ReadAt(data, 0); err != nil {
		t.Fatal(err)
	}
	return data
}

func stat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func publish(t *testing.T, w *Writer, flows ...dns.Flow) {
	t.Helper()
	if err := w.Publish(flows); err != nil {
		t.Fatal(err)
	}
}

func checkLiveHeader(t *testing.T, header []byte, interval, count uint32) {
	t.Helper()
	if binary.NativeEndian.Uint32(header) != 0 ||
		binary.NativeEndian.Uint32(header[4:]) != interval ||
		binary.NativeEndian.Uint64(header[8:]) == 0 ||
		binary.NativeEndian.Uint32(header[16:]) != count ||
		binary.NativeEndian.Uint32(header[20:]) != uint32(os.Getpid()) {
		t.Fatalf("unexpected live DNS v2 header %x", header)
	}
}

func TestWireSnapshotAndEmptyHeartbeat(t *testing.T) {
	names := newTestNames(t)
	writer := openTestWriter(t, names, 20)
	reader := openReader(t, names)
	shm := stat(t, names.shmPath())
	sem := stat(t, names.semPath())
	if shm.Size() != mappingSize || shm.Mode().Perm() != 0o640 || sem.Mode().Perm() != 0o660 {
		t.Fatalf("unexpected DNS SHM size %d or permissions %o/%o", shm.Size(), shm.Mode().Perm(), sem.Mode().Perm())
	}
	if stamp := binary.NativeEndian.Uint64(readPrefix(t, reader, headerSize)[8:]); stamp != 0 {
		t.Fatalf("mapping became live before publish: %d", stamp)
	}
	publish(t, writer)
	checkLiveHeader(t, readPrefix(t, reader, headerSize), 20, 0)

	v4 := dns.Flow{
		TimestampUsec: 700000, LatencyUsec: 8900, ServerIP: [16]byte{192, 0, 2, 53, 25},
		ClientIP: [16]byte{198, 51, 100, 26}, Domain: "first.example\x00ignored",
		ClientPort: 50001, QueryType: 1, RCode: 3, Protocol: 17, IPVersion: 4,
	}
	v6 := dns.Flow{
		TimestampUsec: 800000, ServerIP: [16]byte{0x20, 1, 0xd, 0xb8, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 53},
		ClientIP: [16]byte{0x20, 1, 0xd, 0xb8, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 1},
		Domain:   strings.Repeat("x", 256), ClientPort: 50002, QueryType: 28, Protocol: 6, IPVersion: 6,
		TimedOut: true,
	}
	publish(t, writer, v4, v6)
	data := readPrefix(t, reader, headerSize+2*rowSize)
	checkLiveHeader(t, data[:headerSize], 20, 2)

	first := data[headerSize : headerSize+rowSize]
	if binary.NativeEndian.Uint64(first) != v4.TimestampUsec ||
		binary.NativeEndian.Uint64(first[8:]) != v4.LatencyUsec ||
		!bytes.Equal(first[16:32], []byte{192, 0, 2, 53, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}) ||
		!bytes.Equal(first[32:48], v4.ClientIP[:]) ||
		!bytes.Equal(bytes.TrimRight(first[48:304], "\x00"), []byte("first.example")) ||
		binary.NativeEndian.Uint16(first[304:]) != v4.ClientPort ||
		binary.NativeEndian.Uint16(first[306:]) != v4.QueryType ||
		binary.NativeEndian.Uint16(first[308:]) != v4.RCode ||
		!bytes.Equal(first[310:], []byte{17, 4, 0, 0, 0, 0, 0, 0, 0, 0}) {
		t.Fatalf("unexpected IPv4 DNS row %x", first)
	}
	second := data[headerSize+rowSize:]
	if binary.NativeEndian.Uint64(second) != v6.TimestampUsec ||
		binary.NativeEndian.Uint64(second[8:]) != 0 ||
		!bytes.Equal(second[16:32], v6.ServerIP[:]) ||
		!bytes.Equal(second[32:48], v6.ClientIP[:]) ||
		!bytes.Equal(second[48:303], []byte(v6.Domain[:255])) || second[303] != 0 ||
		binary.NativeEndian.Uint16(second[304:]) != v6.ClientPort ||
		binary.NativeEndian.Uint16(second[306:]) != v6.QueryType ||
		binary.NativeEndian.Uint16(second[308:]) != 0 ||
		!bytes.Equal(second[310:], []byte{6, 6, 1, 0, 0, 0, 0, 0, 0, 0}) {
		t.Fatalf("unexpected IPv6 DNS row %x", second)
	}

	if err := writer.Publish(make([]dns.Flow, 1001)); err == nil {
		t.Fatal("accepted a snapshot larger than the v2 ring")
	}
	if got := readPrefix(t, reader, len(data)); !bytes.Equal(got, data) {
		t.Fatal("rejected publication modified the committed snapshot")
	}
	publish(t, writer)
	data = readPrefix(t, reader, len(data))
	checkLiveHeader(t, data[:headerSize], 20, 0)
	if !bytes.Equal(data[headerSize:], make([]byte, 2*rowSize)) {
		t.Fatal("withdrawing rows left the previous wire data behind")
	}
	writer.Close()
	writer.Close()
	if err := writer.Publish(nil); err == nil {
		t.Fatal("published to a closed writer")
	}
	if stamp := binary.NativeEndian.Uint64(readPrefix(t, reader, headerSize)[8:]); stamp != 0 {
		t.Fatalf("retained mapping still shows the retired generation as live: %d", stamp)
	}
	for _, path := range []string{names.shmPath(), names.semPath()} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("closed generation still has a named object at %s: %v", path, err)
		}
	}
	replacement := openTestWriter(t, names, 1)
	publish(t, replacement)
	checkLiveHeader(t, readPrefix(t, openReader(t, names), headerSize), 1, 0)
	if os.SameFile(shm, stat(t, names.shmPath())) {
		t.Fatal("reopened publisher reused the retired mapping")
	}
}

func TestLivePublisherIsUntouched(t *testing.T) {
	for _, name := range []string{"native", "stock header without flock"} {
		t.Run(name, func(t *testing.T) {
			names := newTestNames(t)
			if name == "native" {
				w := openTestWriter(t, names, 10)
				publish(t, w)
			} else {
				// The shipped publisher keeps the same ABI and does not flock.
				data := make([]byte, mappingSize)
				binary.NativeEndian.PutUint32(data[4:], 10)
				binary.NativeEndian.PutUint64(data[8:], 6000)
				binary.NativeEndian.PutUint32(data[20:], uint32(os.Getpid()))
				if err := os.WriteFile(names.shmPath(), data, 0o640); err != nil {
					t.Fatal(err)
				}
			}
			shm := stat(t, names.shmPath())
			reader := openReader(t, names)
			before := readPrefix(t, reader, headerSize)
			w, err := openNamed(10, names.shm, names.sem)
			if w != nil {
				w.Close()
				t.Fatal("opened while a publisher was alive")
			}
			if !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("live publisher error: %v", err)
			}
			if !os.SameFile(shm, stat(t, names.shmPath())) ||
				!bytes.Equal(before, readPrefix(t, reader, headerSize)) {
				t.Fatal("competing opener changed the live generation")
			}
		})
	}
}

func TestMalformedAndOrphanedObjectsAreUntouched(t *testing.T) {
	names := newTestNames(t)
	malformed := make([]byte, headerSize+rowSize)
	binary.NativeEndian.PutUint32(malformed[20:], uint32(os.Getpid()))
	if err := os.WriteFile(names.shmPath(), malformed, 0o640); err != nil {
		t.Fatal(err)
	}
	shm := stat(t, names.shmPath())
	w, err := openNamed(10, names.shm, names.sem)
	if w != nil {
		w.Close()
		t.Fatal("accepted a partial DNS mapping")
	}
	if !errors.Is(err, syscall.EINVAL) || !os.SameFile(shm, stat(t, names.shmPath())) {
		t.Fatalf("malformed mapping changed or unexpected failure: %v", err)
	}
	if err := os.Remove(names.shmPath()); err != nil {
		t.Fatal(err)
	}

	// Reproduce a creator's orderly stock shutdown: SHM name removed, real
	// semaphore left behind. The next opener cannot verify the pair.
	previous := openTestWriter(t, names, 10)
	publish(t, previous)
	if err := os.Remove(names.shmPath()); err != nil {
		t.Fatal(err)
	}
	previous.Close()
	sem := stat(t, names.semPath())
	w, err = openNamed(10, names.shm, names.sem)
	if w != nil {
		w.Close()
		t.Fatal("adopted an orphaned semaphore")
	}
	if !errors.Is(err, syscall.EEXIST) || !strings.Contains(err.Error(), "clean IPC namespace") ||
		!os.SameFile(sem, stat(t, names.semPath())) {
		t.Fatalf("orphaned semaphore changed or unexpected failure: %v", err)
	}
	if _, err := os.Stat(names.shmPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed startup left a new SHM name: %v", err)
	}
}

func TestDeadPublisherGenerationIsReplaced(t *testing.T) {
	names := newTestNames(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestAbandonGenerationFixture$")
	cmd.Env = append(os.Environ(), "NETDATA_TEST_DNSSHM_SHM="+names.shm, "NETDATA_TEST_DNSSHM_SEM="+names.sem)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create stale generation: %v\n%s", err, output)
	}

	reader := openReader(t, names)
	shm := stat(t, names.shmPath())
	semFile, err := os.Open(names.semPath())
	if err != nil {
		t.Fatal(err)
	}
	defer semFile.Close()
	sem := stat(t, names.semPath())
	if stamp := binary.NativeEndian.Uint64(readPrefix(t, reader, headerSize)[8:]); stamp == 0 {
		t.Fatal("fixture did not leave a committed generation")
	}
	writer := openTestWriter(t, names, 10)
	publish(t, writer)
	if os.SameFile(shm, stat(t, names.shmPath())) || os.SameFile(sem, stat(t, names.semPath())) {
		t.Fatal("dead publisher recovery failed to rotate both names")
	}
	if stamp := binary.NativeEndian.Uint64(readPrefix(t, reader, headerSize)[8:]); stamp != 0 {
		t.Fatalf("retained mapping still shows the dead generation as live: %d", stamp)
	}
	checkLiveHeader(t, readPrefix(t, openReader(t, names), headerSize), 10, 0)
}

func TestAbandonGenerationFixture(t *testing.T) {
	names := testNames{shm: os.Getenv("NETDATA_TEST_DNSSHM_SHM"), sem: os.Getenv("NETDATA_TEST_DNSSHM_SEM")}
	if !strings.HasPrefix(names.shm, fixturePrefix) || !strings.HasPrefix(names.sem, fixturePrefix) {
		return
	}
	writer, err := openNamed(10, names.shm, names.sem)
	if err != nil {
		t.Fatal(err)
	}
	publish(t, writer)
	// Process exit deliberately leaves both names and the committed snapshot.
}
