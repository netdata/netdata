package main

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
)

// runSocketPIDCollector samples per-PID data and the arena loss counter.
// When shouldPublish is true, the collector also owns the shared segment.
func runSocketPIDCollector(api *netdataapi.API, handle *SocketLegacyHandle, stop <-chan struct{}, updateEvery int, store *ebpfSharedMemoryStore, shouldPublish bool) {
	if handle == nil || handle.Runtime == nil {
		return
	}

	if updateEvery <= 0 {
		updateEvery = socketDefaultUpdateEvery
	}
	if handle.Plan.Flavor == ObjectFlavorArena {
		createArenaDropsChart(api, "socket", updateEvery)
	}

	if store != nil {
		// Clear the SOCKET SHM flag when this goroutine exits so the C consumer
		// stops gating on socket_ok after the module shuts down.
		defer store.MarkSocketInactive()
	}

	// SHM publisher: opened lazily inside collectAndPublish so that a transient
	// EEXIST backoff on the first cycle does not permanently prevent publishing.
	// Matches the lazy-open pattern used by cachestat_global.go.
	var shmPublisher *SharedPidMemoryPublisher
	defer func() {
		if shmPublisher != nil {
			shmPublisher.Close()
		}
	}()

	clearSocketApps := func() {
		if store == nil {
			return
		}

		// ORDERING REQUIREMENT: callers MUST call store.MarkSocketInactive()
		// before calling clearSocketApps.  Publish() reads activeModules to
		// stamp the SHM header flags; the SOCKET bit must already be cleared
		// before Publish runs, or the consumer will see socket_ok = true
		// alongside zero data arrays.  UpdateSocketApps(nil) does not set the
		// SOCKET bit (nil signals a failed cycle), so the bit stays cleared.
		store.UpdateSocketApps(nil, 0)
		if shmPublisher != nil {
			if err := store.Publish(shmPublisher, ebpfgoSHMFlagSocket); err != nil {
				logPluginErr("socket.publish", "socket", "shared memory publish", err)
			}
		}
	}

	collectAndPublish := func(sample netdataapi.SampleTime) {
		if handle.Plan.Flavor == ObjectFlavorArena {
			publishArenaDrops(api, "socket", handle.Runtime.ArenaDropped(), sample)
		}
		if shmPublisher == nil && shouldPublish && store != nil {
			p, perr := NewSharedPidMemoryPublisher(productionSHMName, productionSEMName, handle.PidTableSize, uint32(updateEvery))
			if perr != nil {
				logPluginErr("socket.shm_open", "socket", "shared memory open", perr)
			} else {
				shmPublisher = p
			}
		}

		if store != nil {
			pidEntries, pidErr := handle.Runtime.SnapshotPerPID()
			if pidErr != nil {
				logPluginErr("socket.snapshot_per_pid", "socket", "per-PID snapshot", pidErr)
				// Clear the flag so the consumer skips this cycle's update.
				store.MarkSocketInactive()
				clearSocketApps()
			} else {
				store.UpdateSocketApps(pidEntries, uint32(updateEvery))
				if shmPublisher != nil {
					if err := store.Publish(shmPublisher, ebpfgoSHMFlagSocket); err != nil {
						logPluginErr("socket.publish", "socket", "shared memory publish", err)
					}
				}
			}
		}
	}

	collectAndPublish(netdataapi.NewSampleTime(time.Now()))

	ticker := time.NewTicker(time.Duration(updateEvery) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}

		collectAndPublish(netdataapi.NewSampleTime(time.Now()))
	}
}
