// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package dns

/*
int nd_dns_attach_filter(int socket_fd, const char **operation);
*/
import "C"

import (
	"errors"
	"fmt"
	"math/bits"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/kernelbtf"
)

const (
	pollTimeoutMS  = 100
	packetsPerPump = 64
)

type Reader struct {
	fd    int
	frame []byte

	mu               sync.Mutex
	flows            tracker
	lastSocketSample socketStatsClockSample
}

// Open creates one capture socket. The socket receives no traffic until the
// filter is attached and the socket is bound.
func Open() (*Reader, error) {
	if err := kernelbtf.Require(); err != nil {
		return nil, fmt.Errorf("dns: %w", err)
	}

	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open DNS packet socket (requires CAP_NET_RAW): %w", err)
	}
	var operation *C.char
	if status := C.nd_dns_attach_filter(C.int(fd), &operation); status != 0 {
		unix.Close(fd)
		return nil, fmt.Errorf("dns: %s: %w", C.GoString(operation), syscall.Errno(-status))
	}
	socketStart := sampleSocketStatsClock()
	// The protocol is a network-order value on the supported little-endian architectures.
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: bits.ReverseBytes16(unix.ETH_P_ALL)}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("bind DNS packet socket: %w", err)
	}
	return &Reader{
		fd:               fd,
		frame:            make([]byte, maxFrameSize+1),
		lastSocketSample: socketStart,
	}, nil
}

// Pump waits for a bounded interval and reads at most one batch. Only one
// goroutine may call Pump, and it may run concurrently with Snapshot.
func (r *Reader) Pump() error {
	if r.frame == nil {
		return errors.New("DNS reader is closed")
	}

	fds := [1]unix.PollFd{{Fd: int32(r.fd), Events: unix.POLLIN}}
	ready, err := unix.Poll(fds[:], pollTimeoutMS)
	if errors.Is(err, unix.EINTR) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("poll DNS packet socket: %w", err)
	}
	if ready == 0 {
		return r.advance(nil)
	}
	if fds[0].Revents&unix.POLLIN == 0 {
		return fmt.Errorf("DNS packet socket returned poll events %#x", fds[0].Revents)
	}

	for range packetsPerPump {
		n, err := unix.Read(r.fd, r.frame)
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read DNS packet socket: %w", err)
		}
		// The buffer has one spare byte. A full buffer cannot be a
		// supported frame, regardless of whether the kernel truncated it.
		if n == 0 || n == len(r.frame) {
			continue
		}
		if err := r.advance(r.frame[:n]); err != nil {
			return err
		}
	}
	return nil
}

// A nil frame advances pending expiry during idle capture.
func (r *Reader) advance(frame []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	now, err := monotonicUsec()
	if err != nil {
		return err
	}
	r.flows.observeFrame(frame, now)
	return nil
}

// SetHistorySink enables or disables recording for future questions.
// Checkpoints follow all events due at the sampled Snapshot time. Callbacks run
// with the reader lock held and must return without blocking or calling Reader.
func (r *Reader) SetHistorySink(sink HistorySink) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flows.setHistorySink(sink, wallUsec)
}

// Snapshot advances pending deadlines even when the capture socket is idle.
func (r *Reader) Snapshot() (Snapshot, error) {
	if r.frame == nil {
		return Snapshot{}, errors.New("DNS reader is closed")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var before socketStatsClockSample
	history := r.flows.history
	if history != nil {
		// The expiry cutoff must be sampled after the wall checkpoint.
		before = sampleSocketStatsClock()
	}
	now, err := monotonicUsec()
	if err != nil {
		return Snapshot{}, err
	}
	// Reading PACKET_STATISTICS resets the socket counters.
	packetStats, err := unix.GetsockoptTpacketStats(r.fd, unix.SOL_PACKET, unix.PACKET_STATISTICS)
	if err != nil {
		return Snapshot{}, fmt.Errorf("read DNS packet socket statistics: %w", err)
	}
	wall := before.wall.UnixMicro()
	proofCut, statsThrough := wall, wall
	if history != nil {
		if packetStats.Drops != 0 {
			proofCut, statsThrough = socketStatsWallBounds(r.lastSocketSample, before, sampleSocketStatsClock())
		}
		r.lastSocketSample = before
	}
	r.flows.stats.SocketDrops += uint64(packetStats.Drops)
	rows := r.flows.snapshot(now)
	if history != nil {
		checkpoint := r.flows.historyCheckpoint(wall, statsThrough)
		checkpoint.VerifiedThroughUsec = min(checkpoint.VerifiedThroughUsec, proofCut)
		history.sink.Checkpoint(checkpoint)
	}
	return Snapshot{Flows: rows, Stats: r.flows.stats}, nil
}

// Close releases capture after the last Pump and Snapshot have finished.
func (r *Reader) Close() {
	if r.frame != nil {
		unix.Close(r.fd)
		r.frame = nil
	}
}

func monotonicUsec() (uint64, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0, fmt.Errorf("read DNS monotonic clock: %w", err)
	}
	return uint64(ts.Sec)*1_000_000 + uint64(ts.Nsec)/1_000, nil
}

func sampleSocketStatsClock() socketStatsClockSample {
	// Bracket the realtime reading so scheduling between clock reads
	// does not look like a backwards offset.
	begin := time.Now()
	wall := time.Now()
	return socketStatsClockSample{wall: wall, begin: begin, end: time.Now()}
}

func wallUsec() int64 {
	return time.Now().UnixMicro()
}
