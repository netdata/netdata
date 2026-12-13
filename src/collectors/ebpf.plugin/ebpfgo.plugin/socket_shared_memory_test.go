package main

import (
	"errors"
	"testing"

	"github.com/netdata/netdata/src/collectors/ebpf.plugin/ebpfgo.plugin/libbpfloader"
)

func TestSocketSharedMemorySlowerPublisherCombinesSamples(t *testing.T) {
	store := NewEbpfSharedMemoryStore()
	const socketEvery = 5
	const publishEvery = 10

	store.configureSocketPublication(socketEvery, publishEvery)
	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1}}, socketEvery)
	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: 500}}, socketEvery)
	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: 1000}}, socketEvery)

	rows := store.Snapshot()
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if got, want := rows[0].socket, (ebpfSocketPublishApps{BytesSent: 1000, UpdateEverySec: publishEvery}); got != want {
		t.Fatalf("socket row = %+v, want %+v", got, want)
	}
}

func TestSocketSharedMemorySlowerPublisherNonDivisibleCadences(t *testing.T) {
	store := NewEbpfSharedMemoryStore()
	const socketEvery = 3
	const publishEvery = 10
	store.configureSocketPublication(socketEvery, publishEvery)

	var transmitted uint64
	for second := range 31 {
		if second%socketEvery == 0 {
			store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: uint64(second * 100)}}, socketEvery)
		}
		if second == 0 || second%publishEvery != 0 {
			continue
		}

		want := map[int]uint64{10: 900, 20: 900, 30: 1200}[second]
		err := store.publish(func(rows []ebpfPidStat, flags uint32) (int, error) {
			if len(rows) != 1 || flags&ebpfgoSHMFlagSocket == 0 {
				t.Fatalf("at %ds: got %d rows and flags %#x, want one valid socket row", second, len(rows), flags)
			}
			row := rows[0].socket
			if row.BytesSent != want || row.UpdateEverySec != publishEvery {
				t.Fatalf("at %ds: got %d bytes over %ds, want %d over %ds", second, row.BytesSent, row.UpdateEverySec, want, publishEvery)
			}
			transmitted += row.BytesSent / uint64(row.UpdateEverySec) * publishEvery
			return len(rows), nil
		}, ebpfgoSHMFlagCachestat)
		if err != nil {
			t.Fatal(err)
		}
	}
	if transmitted != 3000 {
		t.Fatalf("integral over three publications = %d bytes, want 3000", transmitted)
	}
}

func TestSocketSharedMemorySlowerPublisherRetainsAnEarlyBurstUntilCommit(t *testing.T) {
	store := NewEbpfSharedMemoryStore()
	const socketEvery = 1
	const publishEvery = 10
	store.configureSocketPublication(socketEvery, publishEvery)

	// A burst in the first sample, followed by idle samples. All ten deltas
	// go through the same accumulation and acknowledgment boundary.
	baseline := []libbpfloader.SocketPIDEntry{{PID: 1}, {PID: 2, BytesSent: 200}}
	activity := []libbpfloader.SocketPIDEntry{{
		PID: 1, BytesSent: 100, BytesReceived: 50, CallTCPSent: 1, CallTCPReceived: 2, Retransmit: 3,
		CallUDPSent: 4, CallUDPReceived: 5, CallClose: 6, CallTCPV4Connection: 7, CallTCPV6Connection: 8,
	}, baseline[1]}
	store.UpdateSocketApps(baseline, socketEvery)
	for range publishEvery {
		store.UpdateSocketApps(activity, socketEvery)
	}
	zero := ebpfSocketPublishApps{UpdateEverySec: publishEvery}
	burst := ebpfSocketPublishApps{
		BytesSent: 100, BytesReceived: 50, CallTCPSent: 1, CallTCPReceived: 2, Retransmit: 3,
		CallUDPSent: 4, CallUDPReceived: 5, CallClose: 6, CallTCPV4Connection: 7, CallTCPV6Connection: 8,
		UpdateEverySec: publishEvery,
	}

	commit := func(want ebpfSocketPublishApps, writeErr error) {
		t.Helper()
		err := store.publish(func(rows []ebpfPidStat, flags uint32) (int, error) {
			t.Helper()
			if len(rows) != 2 || flags&ebpfgoSHMFlagSocket == 0 {
				t.Fatalf("got %d rows and flags %#x, want two valid socket rows", len(rows), flags)
			}
			if rows[0].pid != 1 || rows[0].socket != want || rows[1].pid != 2 || rows[1].socket != zero {
				t.Fatalf("got %+v and %+v, want %+v and %+v", rows[0].socket, rows[1].socket, want, zero)
			}
			if writeErr != nil {
				return 0, writeErr
			}
			return len(rows), nil
		}, ebpfgoSHMFlagCachestat)
		if !errors.Is(err, writeErr) {
			t.Fatalf("Publish failed with %v, want %v", err, writeErr)
		}
	}

	if err := store.Publish(nil, ebpfgoSHMFlagCachestat); err != nil {
		t.Fatal(err)
	}
	commit(burst, errors.New("SHM unavailable"))
	store.UpdateSocketApps(activity, socketEvery)
	commit(burst, nil)
	commit(zero, nil)

	// A subsequent live delta uses the last raw sample, not the pre-commit
	// baseline. The newly seen PID establishes its own zero baseline.
	activity[0].BytesSent += 21
	activity[1].PID = 3
	store.UpdateSocketApps(activity, socketEvery)
	rows := store.Snapshot()
	if len(rows) != 2 || rows[0].socket != (ebpfSocketPublishApps{BytesSent: 21, UpdateEverySec: publishEvery}) ||
		rows[1].pid != 3 || rows[1].socket != zero {
		t.Fatalf("unexpected rows after a new sample: %v", rows)
	}
}

func TestSocketSharedMemorySlowerPublisherHandlesMissingPIDsAndFailedSamples(t *testing.T) {
	store := NewEbpfSharedMemoryStore()
	const socketEvery = 1
	const publishEvery = 10
	store.configureSocketPublication(socketEvery, publishEvery)

	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: 10}}, socketEvery)
	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: 20}}, socketEvery)

	store.MarkSocketInactive()
	store.UpdateSocketApps(nil, 0)
	if err := store.publish(func(rows []ebpfPidStat, flags uint32) (int, error) {
		if len(rows) != 0 || flags&ebpfgoSHMFlagSocket != 0 {
			t.Fatalf("unavailable socket data yielded %d rows and flags %#x", len(rows), flags)
		}
		return len(rows), nil
	}, ebpfgoSHMFlagCachestat); err != nil {
		t.Fatal(err)
	}

	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: 30}}, socketEvery)
	rows := store.Snapshot()
	if len(rows) != 1 || rows[0].socket.BytesSent != 20 {
		t.Fatalf("recovered socket data = %v, want 20 pending bytes", rows)
	}

	// A successful empty native snapshot carries a positive collector interval.
	store.UpdateSocketApps(nil, socketEvery)
	if rows := store.Snapshot(); len(rows) != 0 {
		t.Fatalf("empty sample retained %d socket rows", len(rows))
	}
	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: 10000}}, socketEvery)
	rows = store.Snapshot()
	if len(rows) != 1 || rows[0].socket != (ebpfSocketPublishApps{UpdateEverySec: publishEvery}) {
		t.Fatalf("a reappearing PID inherited socket deltas from its earlier lifetime: %v", rows)
	}
}

func TestSocketSharedMemorySlowerPublisherAcknowledgesOnlyCopiedPIDs(t *testing.T) {
	store := NewEbpfSharedMemoryStore()
	const socketEvery = 5
	const publishEvery = 10
	store.configureSocketPublication(socketEvery, publishEvery)

	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1}, {PID: 2}}, socketEvery)
	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: 100}, {PID: 2, BytesSent: 200}}, socketEvery)
	if err := store.publish(func(rows []ebpfPidStat, _ uint32) (int, error) {
		if len(rows) != 2 || rows[0].pid != 1 || rows[1].pid != 2 {
			t.Fatalf("unexpected sorted publication rows: %v", rows)
		}
		return 1, nil // The segment held only the first row.
	}, ebpfgoSHMFlagCachestat); err != nil {
		t.Fatal(err)
	}

	// A raw counter reset does not discard activity already buffered.
	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 2, BytesSent: 10}}, socketEvery)
	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 2, BytesSent: 90}}, socketEvery)
	rows := store.Snapshot()
	if len(rows) != 1 || rows[0].pid != 2 || rows[0].socket.BytesSent != 280 {
		t.Fatalf("one surviving PID dropped deltas that were clipped before it could publish: %v", rows)
	}
}

func TestSocketSharedMemorySocketOrFasterPublisherKeepsLatestSample(t *testing.T) {
	const socketEvery = 5
	for _, publishEvery := range []uint32{0, 3, 5} {
		store := NewEbpfSharedMemoryStore()
		store.configureSocketPublication(socketEvery, publishEvery)
		store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1}}, socketEvery)
		store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: 100}}, socketEvery)
		store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: 150}}, socketEvery)

		for range 2 {
			err := store.publish(func(rows []ebpfPidStat, _ uint32) (int, error) {
				if len(rows) != 1 || rows[0].socket != (ebpfSocketPublishApps{BytesSent: 50, UpdateEverySec: socketEvery}) {
					t.Fatalf("owner %ds: legacy latest-sample rows = %v", publishEvery, rows)
				}
				return len(rows), nil
			}, ebpfgoSHMFlagCachestat)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestSocketSharedMemoryEmptySnapshotAvailability(t *testing.T) {
	const socketEvery = 5
	for _, publishEvery := range []uint32{0, 3, 5} {
		store := NewEbpfSharedMemoryStore()
		store.configureSocketPublication(socketEvery, publishEvery)
		owner := uint32(ebpfgoSHMFlagSocket)
		if publishEvery != 0 {
			owner = ebpfgoSHMFlagCachestat
		}
		checkEmpty := func(stage string, available bool) {
			t.Helper()
			err := store.publish(func(rows []ebpfPidStat, flags uint32) (int, error) {
				if len(rows) != 0 || (flags&ebpfgoSHMFlagSocket != 0) != available {
					t.Fatalf("owner %ds at %s: got %d rows and flags %#x, want no rows and socket availability %t",
						publishEvery, stage, len(rows), flags, available)
				}
				return len(rows), nil
			}, owner)
			if err != nil {
				t.Fatal(err)
			}
		}

		// SnapshotPerPID returns nil, nil when no PIDs are present.
		store.UpdateSocketApps(nil, socketEvery)
		checkEmpty("startup", true)
		store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: 100}}, socketEvery)
		store.MarkSocketInactive()
		store.UpdateSocketApps(nil, 0)
		checkEmpty("read failure", false)
		store.UpdateSocketApps(nil, socketEvery)
		checkEmpty("idle recovery", true)

		store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: 500}}, socketEvery)
		if rows := store.Snapshot(); len(rows) != 1 || rows[0].socket.BytesSent != 0 {
			t.Fatalf("owner %ds: reappearing PID inherited a stale baseline: %v", publishEvery, rows)
		}
	}
}
