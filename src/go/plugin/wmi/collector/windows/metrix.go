// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	meter            metrix.SnapshotMeter
	cpuTotal         [len(cpuModes)]metrix.SnapshotGauge
	cpuCore          [len(cpuModes)]metrix.SnapshotGauge
	memoryFree       metrix.SnapshotGauge
	memoryUsed       metrix.SnapshotGauge
	swapFree         metrix.SnapshotGauge
	swapUsed         metrix.SnapshotGauge
	memoryCounters   [len(memoryCounters)]counterInstrument
	pageFaultsMinor  metrix.SnapshotCounter
	pageFaultsMajor  metrix.SnapshotCounter
	pagefileFree     metrix.SnapshotGauge
	pagefileUsed     metrix.SnapshotGauge
	numaFree         metrix.SnapshotGauge
	numaStandby      metrix.SnapshotGauge
	processes        metrix.SnapshotGauge
	threads          metrix.SnapshotGauge
	contextSwitches  metrix.SnapshotCounter
	processorQueue   metrix.SnapshotGauge
	uptime           metrix.SnapshotGauge
	clockOffset      metrix.SnapshotGauge
	terminalServices [len(terminalServicesCounters)]counterInstrument
	timeService      [len(timeServiceCounters)]counterInstrument
	netInterface     [len(interfaceCounters)]counterInstrument
	netSpeedKbps     metrix.SnapshotGauge
	netTotalReceived metrix.SnapshotCounter
	netTotalSent     metrix.SnapshotCounter
	tcp              [len(tcpCounters)]protocolInstruments
	udp              [len(udpCounters)]protocolInstruments
	diskAvail        metrix.SnapshotGauge
	diskUsed         metrix.SnapshotGauge
	diskTotalRead    metrix.SnapshotCounter
	diskTotalWritten metrix.SnapshotCounter
	disk             [len(diskCounters)]counterInstrument
	diskUtilization  metrix.SnapshotGauge
	diskReadAwait    metrix.SnapshotGauge
	diskWriteAwait   metrix.SnapshotGauge
	diskServiceTime  metrix.SnapshotGauge
	diskReadSize     metrix.SnapshotGauge
	diskWriteSize    metrix.SnapshotGauge
	smbServer        [len(smbServerCounters)]counterInstrument
	smbShare         [len(smbShareCounters)]counterInstrument
	pingRTTMin       metrix.SnapshotGauge
	pingRTTMax       metrix.SnapshotGauge
	pingRTTAvg       metrix.SnapshotGauge
	pingRTTDev       metrix.SnapshotGauge
	pingLoss         metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	m := store.Write().SnapshotMeter("")
	metrics := collectorMetrics{
		meter:            m,
		memoryFree:       m.Gauge("memory_free_bytes"),
		memoryUsed:       m.Gauge("memory_used_bytes"),
		swapFree:         m.Gauge("memory_swap_free_bytes"),
		swapUsed:         m.Gauge("memory_swap_used_bytes"),
		pageFaultsMinor:  m.Counter("memory_page_faults_minor"),
		pageFaultsMajor:  m.Counter("memory_page_faults_major"),
		pagefileFree:     m.Gauge("pagefile_free_bytes"),
		pagefileUsed:     m.Gauge("pagefile_used_bytes"),
		numaFree:         m.Gauge("numa_node_free_and_zero_mebibytes"),
		numaStandby:      m.Gauge("numa_node_standby_mebibytes"),
		processes:        m.Gauge("system_processes"),
		threads:          m.Gauge("system_threads"),
		contextSwitches:  m.Counter("system_context_switches"),
		processorQueue:   m.Gauge("system_processor_queue_length"),
		uptime:           m.Gauge("system_uptime_milliseconds"),
		clockOffset:      m.Gauge("system_clock_offset_microseconds"),
		netTotalReceived: m.Counter("network_total_received_bytes"),
		netTotalSent:     m.Counter("network_total_sent_bytes"),
		diskAvail:        m.Gauge("disk_avail_bytes"),
		diskUsed:         m.Gauge("disk_used_bytes"),
		diskTotalRead:    m.Counter("disk_total_read_bytes"),
		diskTotalWritten: m.Counter("disk_total_written_bytes"),
		diskUtilization:  m.Gauge("disk_utilization_percent"),
		diskReadAwait:    m.Gauge("disk_read_await_microseconds"),
		diskWriteAwait:   m.Gauge("disk_write_await_microseconds"),
		diskServiceTime:  m.Gauge("disk_service_time_microseconds"),
		diskReadSize:     m.Gauge("disk_read_average_bytes"),
		diskWriteSize:    m.Gauge("disk_write_average_bytes"),
		pingRTTMin:       m.Gauge("ping_rtt_min"),
		pingRTTMax:       m.Gauge("ping_rtt_max"),
		pingRTTAvg:       m.Gauge("ping_rtt_avg"),
		pingRTTDev:       m.Gauge("ping_rtt_std_dev"),
		pingLoss:         m.Gauge("ping_packet_loss"),
	}
	for i, mode := range cpuModes {
		metrics.cpuTotal[i] = m.Gauge("cpu_total_"+mode+"_percent", metrix.WithFloat(true))
		metrics.cpuCore[i] = m.Gauge("cpu_core_"+mode+"_percent", metrix.WithFloat(true))
	}
	for i, counter := range memoryCounters {
		metrics.memoryCounters[i] = newCounterInstrument(m, counter.metric, counter.total)
	}
	for i, counter := range terminalServicesCounters {
		metrics.terminalServices[i] = newCounterInstrument(m, counter.metric, counter.total)
	}
	for i, counter := range timeServiceCounters {
		metrics.timeService[i] = newCounterInstrument(m, counter.metric, counter.total)
	}
	for i, counter := range interfaceCounters {
		metrics.netInterface[i] = newCounterInstrument(m, counter.metric, counter.total)
	}
	for i, counter := range tcpCounters {
		metrics.tcp[i] = newProtocolInstruments(m, counter)
	}
	for i, counter := range udpCounters {
		metrics.udp[i] = newProtocolInstruments(m, counter)
	}
	for i, counter := range diskCounters {
		metrics.disk[i] = newCounterInstrument(m, counter.metric, counter.total)
	}
	for i, counter := range smbServerCounters {
		metrics.smbServer[i] = newCounterInstrument(m, counter.metric, counter.total)
	}
	for i, counter := range smbShareCounters {
		metrics.smbShare[i] = newCounterInstrument(m, counter.metric, counter.total)
	}
	// Chart variables are sent unscaled, so the speed variable has its own gauge.
	metrics.netSpeedKbps = m.Gauge("network_speed_kilobits_per_second", metrix.WithFloat(true))
	return metrics
}

// counterInstrument records one raw performance counter: a count since the
// counter started, or a current value.
type counterInstrument struct {
	total metrix.SnapshotCounter
	gauge metrix.SnapshotGauge
}

func newCounterInstrument(m metrix.SnapshotMeter, metric string, total bool) counterInstrument {
	if total {
		return counterInstrument{
			total: m.Counter(metric),
		}
	}
	return counterInstrument{
		gauge: m.Gauge(metric),
	}
}

func (i counterInstrument) observe(s sample, labels ...metrix.LabelSet) {
	if i.total != nil {
		observeTotal(i.total, s, labels...)
	} else {
		observe(i.gauge, s, labels...)
	}
}

// protocolInstruments records a TCP or UDP counter as its protocolCounter
// selects: per IP version, for both versions summed, or both.
type protocolInstruments struct {
	counter  protocolCounter
	versions [ipVersions]counterInstrument
	summed   counterInstrument
}

func newProtocolInstruments(m metrix.SnapshotMeter, counter protocolCounter) protocolInstruments {
	p := protocolInstruments{
		counter: counter,
	}
	if counter.perVersion {
		for version, prefix := range ipVersionPrefixes {
			p.versions[version] = newCounterInstrument(m, prefix+counter.metric, counter.total)
		}
	}
	if counter.summed {
		p.summed = newCounterInstrument(m, counter.metric, counter.total)
	}
	return p
}

func (p protocolInstruments) observe(values [ipVersions]sample) {
	if p.counter.perVersion {
		for version, s := range values {
			p.versions[version].observe(s)
		}
	}
	if p.counter.summed {
		p.summed.observe(bothVersions(values))
	}
}
