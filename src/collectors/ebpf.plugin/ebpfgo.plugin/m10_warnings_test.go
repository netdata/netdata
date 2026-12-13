// SPDX-License-Identifier: GPL-3.0-or-later

// M10 test backfill for the ebpfgo plugin public surface.
//
// These tests cover public functions / types that shipped without direct unit
// coverage on the ebpf_nv branch:
//   - rebuildEntriesLocked and the SHM flag round-trip
//   - UpdateSocketApps flag semantics (nil vs non-nil, per-cycle clear)
//   - runSocketPIDCollector and runDNSGlobalCollector start-time guards
//   - DNS fallback loader sequencing (plan builder / flavor selection)
//   - Per-PID socket aggregation API shape (CGO-required)

package main

import (
	"testing"
	"unsafe"

	"github.com/netdata/netdata/src/collectors/ebpf.plugin/ebpfgo.plugin/libbpfloader"
)

// ---- M10: UpdateSocketApps flag semantics / SHM flag round-trip -----------

// TestUpdateSocketApps_SetsFlag verifies that UpdateSocketApps sets the SOCKET
// flag when called with a non-nil, non-empty slice.
func TestUpdateSocketApps_SetsFlag(t *testing.T) {
	store := NewEbpfSharedMemoryStore()
	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: 1}}, 10)
	if store.activeModules&ebpfgoSHMFlagSocket == 0 {
		t.Fatal("UpdateSocketApps did not set the SOCKET flag")
	}
}

// TestUpdateSocketApps_NilDoesNotSetFlag verifies that the failure-path caller
// (clearSocketApps passes nil) does not set the SOCKET flag; the caller is
// responsible for clearing it via MarkSocketInactive before calling here.
func TestUpdateSocketApps_NilDoesNotSetFlag(t *testing.T) {
	store := NewEbpfSharedMemoryStore()
	store.UpdateSocketApps(nil, 0)
	if store.activeModules&ebpfgoSHMFlagSocket != 0 {
		t.Fatal("UpdateSocketApps(nil) set the SOCKET flag; it must not")
	}
}

// TestUpdateSocketApps_NilDoesNotClearExistingFlag verifies that a nil call
// does not disturb a flag that was already set by a prior successful cycle.
// The flag persists until MarkSocketInactive() clears it.
func TestUpdateSocketApps_NilDoesNotClearExistingFlag(t *testing.T) {
	store := NewEbpfSharedMemoryStore()
	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: 1}}, 10)
	store.UpdateSocketApps(nil, 0) // simulate a failed cycle without prior MarkSocketInactive
	if store.activeModules&ebpfgoSHMFlagSocket == 0 {
		t.Fatal("UpdateSocketApps(nil) cleared the SOCKET flag; it must not")
	}
}

func TestSHMFlagRoundTrip_ResetsAfterPublish(t *testing.T) {
	store := NewEbpfSharedMemoryStore()
	// The SOCKET flag is set by UpdateSocketApps when called with real data.
	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{{PID: 1, BytesSent: 100}}, 10)
	store.UpdateApps([]libbpfloader.CachestatAppSnapshot{
		{Pid: 1, Ppid: 1, Ct: 100},
	})
	if store.activeModules&ebpfgoSHMFlagCachestat == 0 {
		t.Fatal("UpdateApps did not set the CACHESTAT flag")
	}
	if store.activeModules&ebpfgoSHMFlagSocket == 0 {
		t.Fatal("UpdateSocketApps flag was lost across UpdateApps")
	}

	// Publish clears the CACHESTAT bit each cycle; the SOCKET bit persists
	// until MarkSocketInactive() is called when the socket goroutine exits.
	if err := store.Publish(nil, ebpfgoSHMFlagCachestat); err != nil {
		t.Fatalf("Publish(nil): %v", err)
	}
	if store.activeModules&ebpfgoSHMFlagCachestat != 0 {
		t.Fatalf("CACHESTAT bit still set after Publish: activeModules = %#x", store.activeModules)
	}
	if store.activeModules&ebpfgoSHMFlagSocket == 0 {
		t.Fatal("SOCKET bit was cleared by Publish; should persist until MarkSocketInactive")
	}

	// MarkSocketInactive clears the SOCKET bit (called on socket goroutine exit).
	store.MarkSocketInactive()
	if store.activeModules != 0 {
		t.Fatalf("activeModules after MarkSocketInactive = %#x, want 0", store.activeModules)
	}
}

// ---- M10: rebuildEntriesLocked direct coverage ---------------------------

func TestRebuildEntries_ZeroesSocketForPIDsGone(t *testing.T) {
	store := NewEbpfSharedMemoryStore()
	// First, populate both cachestat and socket for PID 10.
	store.UpdateApps([]libbpfloader.CachestatAppSnapshot{
		{Pid: 10, Ppid: 1, Ct: 100, MarkPageAccessed: 50},
	})
	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{
		{PID: 10, BytesSent: 1000},
	}, 10)

	// Now UpdateApps with no socket entry for PID 10 (simulating PID exit).
	store.UpdateSocketApps(nil, 0)
	store.UpdateApps([]libbpfloader.CachestatAppSnapshot{
		{Pid: 10, Ppid: 1, Ct: 101, MarkPageAccessed: 55},
	})

	// rebuildEntriesLocked must leave the socket field zero on the existing
	// entry because socketData no longer contains PID 10.
	snap := store.Snapshot()
	if len(snap) != 1 {
		t.Fatalf("Snapshot len = %d, want 1", len(snap))
	}
	if snap[0].socket != (ebpfSocketPublishApps{}) {
		t.Errorf("PID %d socket data after exit = %+v, want zero", snap[0].pid, snap[0].socket)
	}
}

func TestRebuildEntries_AppendsSocketOnlyPIDs(t *testing.T) {
	store := NewEbpfSharedMemoryStore()
	// Cycle 1: establish raw-counter baseline (deltas suppressed on first cycle).
	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{
		{PID: 30, BytesSent: 0, CallUDPSent: 0},
		{PID: 10, BytesReceived: 0, CallTCPReceived: 0},
	}, 10)
	// Cycle 2: delta = cycle2 - cycle1 = the values below.
	store.UpdateSocketApps([]libbpfloader.SocketPIDEntry{
		{PID: 30, BytesSent: 3000, CallUDPSent: 4},
		{PID: 10, BytesReceived: 1000, CallTCPReceived: 2},
	}, 10)

	// No cachestat data; socket data must build entries directly.
	snap := store.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("Snapshot len = %d, want 2", len(snap))
	}
	// Entries are sorted ascending by pid.
	if snap[0].pid != 10 || snap[1].pid != 30 {
		t.Fatalf("pids = %d,%d, want 10,30", snap[0].pid, snap[1].pid)
	}
	if snap[0].socket.BytesReceived != 1000 {
		t.Errorf("PID 10 BytesReceived = %d, want 1000", snap[0].socket.BytesReceived)
	}
	if snap[1].socket.BytesSent != 3000 {
		t.Errorf("PID 30 BytesSent = %d, want 3000", snap[1].socket.BytesSent)
	}
}

// ---- M10: runSocketPIDCollector / runDNSGlobalCollector guards ---------

func TestRunSocketPIDCollector_NilHandleIsNoOp(t *testing.T) {
	// A nil handle must not panic. The function returns immediately.
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("nil handle panicked: %v", r)
		}
	}()
	runSocketPIDCollector(nil, nil, make(chan struct{}), 5, nil, false)
}

func TestRunSocketPIDCollector_NilRuntimeIsNoOp(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("nil runtime panicked: %v", r)
		}
	}()
	runSocketPIDCollector(nil, &SocketLegacyHandle{}, make(chan struct{}), 5, nil, false)
}

// runDNSGlobalCollector is harder to exercise without a real DNS runtime;
// the start-time nil-check is the most valuable guard. Mirrored here.
func TestRunDNSGlobalCollector_NilHandleIsNoOp(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("nil DNS handle panicked: %v", r)
		}
	}()
	runDNSGlobalCollector(nil, make(chan struct{}), 5)
}

// ---- M10: DNS fallback loader sequencing (per-query flag plumbing) ------

func TestBuildDNSLegacyPlan_FlavorAndSelectorInvariantToPerQuery(t *testing.T) {
	// PerQueryTracking must not affect the plan — only the runtime attach
	// decides whether to open the AF_PACKET capture socket.
	cases := []DNSLegacyConfig{
		defaultDNSLegacyConfig(),
		func() DNSLegacyConfig {
			c := defaultDNSLegacyConfig()
			c.KernelVersion = 328704 // 5.4
			c.ObjectFlavor = "buffer"
			return c
		}(),
		func() DNSLegacyConfig {
			c := defaultDNSLegacyConfig()
			c.KernelVersion = 330240 // 5.10
			c.ObjectFlavor = "buffer"
			return c
		}(),
		func() DNSLegacyConfig {
			c := defaultDNSLegacyConfig()
			c.KernelVersion = 396288 // 6.12
			c.IsDebian = true
			c.ObjectFlavor = "arena"
			return c
		}(),
	}

	for i := range cases {
		perQuery := cases[i]
		perQuery.PerQueryTracking = true
		noPerQuery := cases[i]
		noPerQuery.PerQueryTracking = false

		got1 := BuildDNSLegacyPlan(perQuery)
		got2 := BuildDNSLegacyPlan(noPerQuery)
		if got1 != got2 {
			t.Fatalf("case %d: plan differs between PerQueryTracking=true and false\n"+
				"perQuery: %+v\nnoPerQuery: %+v", i, got1, got2)
		}
	}
}

func TestDNSLegacyConfig_DefaultEnablesPerQuery(t *testing.T) {
	c := defaultDNSLegacyConfig()
	if !c.PerQueryTracking {
		t.Fatal("defaultDNSLegacyConfig().PerQueryTracking = false, want true (dns-queries function requires it)")
	}
}

// ---- M10: Per-PID socket aggregation API shape ----------------------------

// TestSocketPIDEntryLayout pins the Go-side per-PID socket entry struct layout
// against struct netdata_socket_per_pid_entry in socket_libbpf.c.  Any field
// addition, removal, or type change in SocketPIDEntry must be mirrored in the
// C aggregator or the decode will produce garbage values at runtime.
func TestSocketPIDEntryLayout(t *testing.T) {
	// PID uint32 (4) + 4 bytes alignment padding + 10 × uint64 (80) = 88 bytes.
	const wantSize = uintptr(4 + 4 + 10*8)
	if got := unsafe.Sizeof(libbpfloader.SocketPIDEntry{}); got != wantSize {
		t.Fatalf("unsafe.Sizeof(SocketPIDEntry{}) = %d, want %d; "+
			"socket_libbpf.c and socket_types.go are out of sync",
			got, wantSize)
	}
	// PID must be first so the C-produced entry decodes at the expected offset.
	if got := unsafe.Offsetof(libbpfloader.SocketPIDEntry{}.PID); got != 0 {
		t.Fatalf("unsafe.Offsetof(SocketPIDEntry.PID) = %d, want 0", got)
	}
	// BytesSent is the second field; the 4-byte pad after PID must be present.
	if got, want := unsafe.Offsetof(libbpfloader.SocketPIDEntry{}.BytesSent), uintptr(8); got != want {
		t.Fatalf("unsafe.Offsetof(SocketPIDEntry.BytesSent) = %d, want %d", got, want)
	}
}
