// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/pinger"
)

// Chart label keys and fixed values of the native Windows Agent's charts.
const (
	cpuLabel           = "cpu"
	deviceLabel        = "device"
	interfaceTypeLabel = "interface_type"
	mountPointLabel    = "mount_point"
	driveTypeLabel     = "drive_type"
	fileSystemLabel    = "filesystem"
	readWriteModeLabel = "rw_mode"
	serialNumberLabel  = "serial_number"
	pagefileLabel      = "pagefile"
	modelLabel         = "model"
	deviceIDLabel      = "device_id"
	numaNodeLabel      = "node"
	shareLabel         = "share"
	// The go.d ping collector's label: the target as configured.
	hostLabel = "host"

	realInterface    = "real"
	virtualInterface = "virtual"
	// The disk query reads fixed drives only and leaves out read-only ones.
	fixedDrive    = "fixed"
	readWriteMode = "rw"
)

// write records the valid samples. Label sets are built per poll, so a
// processor, paging file, NUMA node, interface, drive, disk or share that
// disappears stops being observed. Raw totals are counters: Netdata computes
// their rate over each collection interval.
func (m collectorMetrics) write(snapshot observations) {
	if snapshot.cpu.hasTotal {
		observeShares(m.cpuTotal, snapshot.cpu.total)
	}
	for cpu, shares := range snapshot.cpu.cores {
		labels := m.meter.LabelSet(metrix.Label{
			Key:   cpuLabel,
			Value: cpu,
		})
		observeShares(m.cpuCore, shares, labels)
	}
	observe(m.memoryFree, snapshot.memoryFree)
	observe(m.memoryUsed, snapshot.memoryUsed)
	observe(m.swapFree, snapshot.swapFree)
	observe(m.swapUsed, snapshot.swapUsed)
	for i, s := range snapshot.memoryCounters {
		m.memoryCounters[i].observe(s)
	}
	observeTotal(m.pageFaultsMinor, snapshot.pageFaults.minor)
	observeTotal(m.pageFaultsMajor, snapshot.pageFaults.major)
	for _, file := range snapshot.pagingFiles {
		labels := m.meter.LabelSet(metrix.Label{
			Key:   pagefileLabel,
			Value: file.path,
		})
		observe(m.pagefileFree, file.free, labels)
		observe(m.pagefileUsed, file.used, labels)
	}
	for _, node := range snapshot.numaNodes {
		labels := m.meter.LabelSet(metrix.Label{
			Key:   numaNodeLabel,
			Value: node.name,
		})
		observe(m.numaFree, node.free, labels)
		observe(m.numaStandby, node.standby, labels)
	}
	observe(m.processes, snapshot.system.processes)
	observe(m.threads, snapshot.system.threads)
	observeTotal(m.contextSwitches, snapshot.system.contextSwitches)
	observe(m.processorQueue, snapshot.system.processorQueue)
	observe(m.uptime, snapshot.system.uptime)
	if offset := snapshot.system.clockOffset; offset.valid {
		m.clockOffset.Observe(float64(offset.value.Microseconds()))
	}
	for i, s := range snapshot.terminalServices {
		m.terminalServices[i].observe(s)
	}
	for i, s := range snapshot.timeService {
		m.timeService[i].observe(s)
	}
	observeTotal(m.netTotalReceived, snapshot.netTotalReceived)
	observeTotal(m.netTotalSent, snapshot.netTotalSent)
	for _, nic := range snapshot.interfaces {
		interfaceType := realInterface
		if nic.virtual {
			interfaceType = virtualInterface
		}
		labels := m.meter.LabelSet(
			metrix.Label{
				Key:   deviceLabel,
				Value: nic.device,
			},
			metrix.Label{
				Key:   interfaceTypeLabel,
				Value: interfaceType,
			},
		)
		for i, s := range nic.values {
			m.netInterface[i].observe(s, labels)
		}
		if speed := nic.values[currentBandwidth]; speed.valid {
			m.netSpeedKbps.Observe(float64(speed.value)/1000, labels)
		}
	}
	for i := range tcpCounters {
		m.tcp[i].observe([ipVersions]sample{
			ipv4: snapshot.tcp[ipv4][i],
			ipv6: snapshot.tcp[ipv6][i],
		})
	}
	for i := range udpCounters {
		m.udp[i].observe([ipVersions]sample{
			ipv4: snapshot.udp[ipv4][i],
			ipv6: snapshot.udp[ipv6][i],
		})
	}
	for _, drive := range snapshot.drives {
		labels := m.meter.LabelSet(drive.labels()...)
		observe(m.diskAvail, drive.avail, labels)
		observe(m.diskUsed, drive.used, labels)
	}
	observeTotal(m.diskTotalRead, snapshot.diskTotalRead)
	observeTotal(m.diskTotalWritten, snapshot.diskTotalWritten)
	for _, disk := range snapshot.physicalDisks {
		labels := m.meter.LabelSet(disk.labels()...)
		for i, s := range disk.values {
			m.disk[i].observe(s, labels)
		}
		observe(m.diskUtilization, disk.interval.utilization, labels)
		observe(m.diskReadAwait, disk.interval.readAwait, labels)
		observe(m.diskWriteAwait, disk.interval.writeAwait, labels)
		observe(m.diskServiceTime, disk.interval.serviceTime, labels)
		observe(m.diskReadSize, disk.interval.readSize, labels)
		observe(m.diskWriteSize, disk.interval.writeSize, labels)
	}
	for i, s := range snapshot.smbServer {
		m.smbServer[i].observe(s)
	}
	for _, share := range snapshot.smbShares {
		labels := m.meter.LabelSet(metrix.Label{
			Key:   shareLabel,
			Value: share.name,
		})
		for i, s := range share.values {
			m.smbShare[i].observe(s, labels)
		}
	}
}

// writePing records a probe in the go.d ping collector's units, which the
// chart template scales: round-trip times in microseconds and loss in
// thousandths of a percent. Round-trip times exist only when a reply arrived.
func (m collectorMetrics) writePing(host string, s pinger.Sample) {
	labels := m.meter.LabelSet(metrix.Label{
		Key:   hostLabel,
		Value: host,
	})
	m.pingLoss.Observe(s.PacketLossPct*1000, labels)
	if !s.RTT.Valid {
		return
	}
	m.pingRTTMin.Observe(float64(s.RTT.Min.Microseconds()), labels)
	m.pingRTTMax.Observe(float64(s.RTT.Max.Microseconds()), labels)
	m.pingRTTAvg.Observe(float64(s.RTT.Avg.Microseconds()), labels)
	m.pingRTTDev.Observe(float64(s.RTT.StdDev.Microseconds()), labels)
}

func (d diskSpace) labels() []metrix.Label {
	return []metrix.Label{
		{
			Key:   mountPointLabel,
			Value: d.mountPoint,
		},
		{
			Key:   driveTypeLabel,
			Value: fixedDrive,
		},
		{
			Key:   fileSystemLabel,
			Value: d.fileSystem,
		},
		{
			Key:   readWriteModeLabel,
			Value: readWriteMode,
		},
		{
			Key:   serialNumberLabel,
			Value: d.serialNumber,
		},
	}
}

// labels are the native Windows Agent's physical disk labels, each left out
// when its value is empty, as the native agent does: the mount point for a
// disk without a lettered volume, the model and device ID for a disk Windows
// does not list among its disk drives.
func (d physicalDisk) labels() []metrix.Label {
	labels := []metrix.Label{
		{
			Key:   deviceLabel,
			Value: d.device,
		},
	}
	if d.mountPoint != "" {
		labels = append(labels, metrix.Label{
			Key:   mountPointLabel,
			Value: d.mountPoint,
		})
	}
	if d.drive.model != "" {
		labels = append(labels, metrix.Label{
			Key:   modelLabel,
			Value: d.drive.model,
		})
	}
	if d.drive.deviceID != "" {
		labels = append(labels, metrix.Label{
			Key:   deviceIDLabel,
			Value: d.drive.deviceID,
		})
	}
	return labels
}

func observeShares(gauges [len(cpuModes)]metrix.SnapshotGauge, shares cpuShares, labels ...metrix.LabelSet) {
	for i, share := range shares {
		gauges[i].Observe(share, labels...)
	}
}

func observe(gauge metrix.SnapshotGauge, s sample, labels ...metrix.LabelSet) {
	if s.valid {
		gauge.Observe(float64(s.value), labels...)
	}
}

func observeTotal(counter metrix.SnapshotCounter, s sample, labels ...metrix.LabelSet) {
	if s.valid {
		counter.ObserveTotal(float64(s.value), labels...)
	}
}
