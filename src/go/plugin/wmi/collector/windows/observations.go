// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"math"
)

// observations holds one poll's values: raw counters and processor times as
// the counter sets' readers decode them, sizes in bytes and other units as each
// field's type states (such as MiB for NUMA nodes, milliseconds for uptime, a
// duration for the clock offset), and the interval values the poll derives from
// the previous poll's samples (CPU shares, disk utilization and latencies).
type observations struct {
	cpuTimes   cpuSample
	cpu        cpuUtilization
	memoryFree sample
	memoryUsed sample
	// swapFree and swapUsed are the available commit and the commit charge.
	swapFree         sample
	swapUsed         sample
	memoryCounters   [len(memoryCounters)]sample
	pageFaults       pageFaults
	pagingFiles      []pagingFile
	numaNodes        []numaNode
	system           systemCounters
	terminalServices [len(terminalServicesCounters)]sample
	timeService      [len(timeServiceCounters)]sample
	interfaces       []networkInterface
	// netTotalReceived and netTotalSent sum the byte totals of the Network
	// Interface instances; physicalInterfaces names them.
	netTotalReceived   sample
	netTotalSent       sample
	physicalInterfaces map[string]bool
	tcp                [ipVersions][len(tcpCounters)]sample
	udp                [ipVersions][len(udpCounters)]sample
	drives             []diskSpace
	physicalDisks      []physicalDisk
	// physicalDisksRead marks a usable PhysicalDisk reply.
	physicalDisksRead bool
	// diskTotalRead and diskTotalWritten are the PhysicalDisk counter set's
	// _Total byte counts.
	diskTotalRead    sample
	diskTotalWritten sample
	smbServer        [len(smbServerCounters)]sample
	smbShares        []smbShare
}

// sample distinguishes a reported zero from a missing or malformed value.
type sample struct {
	value uint64
	valid bool
}

func used(total, free sample) sample {
	if total.valid && free.valid && total.value >= free.value {
		return sample{
			value: total.value - free.value,
			valid: true,
		}
	}
	return sample{}
}

func kibToBytes(s sample) sample {
	if !s.valid || s.value > math.MaxUint64/1024 {
		return sample{}
	}
	return sample{
		value: s.value * 1024,
		valid: true,
	}
}

func accumulate(total *sample, s sample) {
	if s.valid {
		total.value += s.value
		total.valid = true
	}
}
