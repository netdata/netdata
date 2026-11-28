// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// TestCollector_PublishesSharedContexts compares the published charts with the
// other producers' definitions of the same contexts. The oracles of the native
// contexts are the native Windows Agent's
// src/collectors/windows.plugin/perflib-processor.c (system.cpu, cpu.cpu),
// src/collectors/common-contexts/system-ram.h (system.ram),
// src/collectors/windows.plugin/GetSystemRAM.c with
// src/collectors/common-contexts/mem-swap.h (mem.swap),
// src/collectors/windows.plugin/perflib-memory.c with
// src/collectors/common-contexts/mem-available.h and mem-pgfaults.h (the other
// mem.* charts; the swap I/O multiplier is the page size, 4096 on Windows),
// src/collectors/windows.plugin/perflib-pagefile.c (mem.pagefile_usage),
// src/collectors/windows.plugin/perflib-numa.c (mem.numa_node_mem_usage),
// src/collectors/windows.plugin/perflib-processes.c with
// src/collectors/common-contexts/system-processes.h (system.processes,
// system.threads, system.ctxt, system.processor_queue_length),
// src/collectors/windows.plugin/GetSystemUptime.c (system.uptime),
// src/collectors/timex.plugin/plugin_timex.c (system.clock_sync_offset, which
// the native agent does not chart; timex sends microseconds with a divisor of
// 1000, as WMI sends the Windows Time service's computed offset, or
// nanoseconds with a divisor of 1000000 when the kernel reports nanoseconds:
// milliseconds either way),
// src/collectors/windows.plugin/perflib-network.c (system.net, the net.*
// interface charts and the tcppackets and udppackets charts),
// src/collectors/proc.plugin/proc_net_netstat.c (ip.tcpsock, ip.tcpopens,
// ip.tcphandshake, ip.tcperrors and the udperrors charts, the TCP and UDP
// counters the native agent does not chart; only the dimensions Windows counts,
// and titles of the charts for both IP versions without the Linux "IPv4", as
// native ip.tcppackets has) and
// src/collectors/windows.plugin/perflib-storage.c (disk.space) with
// src/collectors/common-contexts/system-io.h and disk-*.h (system.io and the
// physical disk charts; the native disk.split dimension is named discards) and
// src/collectors/windows.plugin/perflib-smb.c (the smb.server_shares_* charts;
// a counts dimension is incremental, the open files and tree connects absolute,
// as perflib_rrddim_add derives them from the counter types) and
// src/collectors/windows.plugin/perflib-terminal-services.c
// (terminal_services.sessions; both session counts are raw counts, so
// perflib_rrddim_add makes them absolute).
// Native average times are sent in microseconds with a divisor of 1000, as
// common_disk_await and common_disk_svctm do. The ping.*
// entries are the wire form of the go.d ping collector's definitions, which
// TestPingChartsMatchPingCollector compares with that collector's template.
// Native CPU dimensions use the percent-of-total-delta algorithm, which this
// collector computes itself, so they arrive as absolute percentages. Native
// net.* and disk.space charts take their family from the interface or drive
// name, which a chart template cannot, so their families are not compared.
func TestCollector_PublishesSharedContexts(t *testing.T) {
	modes := []wireDimension{
		{name: "irq", algorithm: "absolute", multiplier: 1, divisor: 1},
		{name: "user", algorithm: "absolute", multiplier: 1, divisor: 1},
		{name: "system", algorithm: "absolute", multiplier: 1, divisor: 1},
		{name: "dpc", algorithm: "absolute", multiplier: 1, divisor: 1},
		{name: "idle", algorithm: "absolute", multiplier: 1, divisor: 1, hidden: true},
	}
	bandwidth := []wireDimension{
		{name: "received", algorithm: "incremental", multiplier: 8, divisor: 1000},
		{name: "sent", algorithm: "incremental", multiplier: -8, divisor: 1000},
	}
	inboundOutbound := []wireDimension{
		{name: "inbound", algorithm: "incremental", multiplier: 1, divisor: 1},
		{name: "outbound", algorithm: "incremental", multiplier: -1, divisor: 1},
	}
	single := func(name, algorithm string, divisor int) []wireDimension {
		return []wireDimension{{name: name, algorithm: algorithm, multiplier: 1, divisor: divisor}}
	}
	// readsWrites lists the native disk charts' reads and negated writes.
	readsWrites := func(algorithm string, divisor int) []wireDimension {
		return []wireDimension{
			{name: "reads", algorithm: algorithm, multiplier: 1, divisor: divisor},
			{name: "writes", algorithm: algorithm, multiplier: -1, divisor: divisor},
		}
	}
	receivedSent := []wireDimension{
		{name: "received", algorithm: "incremental", multiplier: 1, divisor: 1},
		{name: "sent", algorithm: "incremental", multiplier: -1, divisor: 1},
	}
	// unscaled lists dimensions without a multiplier or divisor.
	unscaled := func(algorithm string, names ...string) []wireDimension {
		var dims []wireDimension
		for _, name := range names {
			dims = append(dims, wireDimension{
				name:       name,
				algorithm:  algorithm,
				multiplier: 1,
				divisor:    1,
			})
		}
		return dims
	}
	native := map[string]wireChart{
		"system.cpu": {
			family:     "cpu",
			title:      "Total CPU Utilization",
			units:      "percentage",
			chartType:  "stacked",
			dimensions: modes,
		},
		"cpu.cpu": {
			family:     "utilization",
			title:      "Core Utilization",
			units:      "percentage",
			chartType:  "stacked",
			dimensions: modes,
		},
		"system.ram": {
			family:    "ram",
			title:     "System RAM",
			units:     "MiB",
			chartType: "stacked",
			dimensions: []wireDimension{
				{name: "free", algorithm: "absolute", multiplier: 1, divisor: 1048576},
				{name: "used", algorithm: "absolute", multiplier: 1, divisor: 1048576},
			},
		},
		"mem.available": {
			family:     "overview",
			title:      "Available RAM for applications",
			units:      "MiB",
			chartType:  "area",
			dimensions: single("avail", "absolute", 1048576),
		},
		"mem.swap": {
			family:    "swap",
			title:     "System Swap",
			units:     "MiB",
			chartType: "stacked",
			dimensions: []wireDimension{
				{name: "free", algorithm: "absolute", multiplier: 1, divisor: 1048576},
				{name: "used", algorithm: "absolute", multiplier: 1, divisor: 1048576},
			},
		},
		"mem.swap_iops": {
			family:    "swap",
			title:     "Swap Operations",
			units:     "operations/s",
			chartType: "stacked",
			dimensions: []wireDimension{
				{name: "read", algorithm: "incremental", multiplier: 1, divisor: 1},
				{name: "write", algorithm: "incremental", multiplier: 1, divisor: -1},
			},
		},
		"mem.swapio": {
			family:    "swap",
			title:     "Swap I/O",
			units:     "KiB/s",
			chartType: "area",
			dimensions: []wireDimension{
				{name: "in", algorithm: "incremental", multiplier: 4096, divisor: 1024},
				{name: "out", algorithm: "incremental", multiplier: -4096, divisor: 1024},
			},
		},
		"mem.committed": {
			family:     "mem",
			title:      "Committed Memory",
			units:      "bytes",
			chartType:  "line",
			dimensions: unscaled("absolute", "committed", "limit"),
		},
		"mem.system_cache": {
			family:     "mem",
			title:      "System Cache Memory",
			units:      "bytes",
			chartType:  "line",
			dimensions: unscaled("absolute", "cache", "peak", "resident"),
		},
		"mem.page_lists": {
			family:     "mem",
			title:      "Memory Page Lists",
			units:      "bytes",
			chartType:  "stacked",
			dimensions: unscaled("absolute", "free", "modified", "standby_core", "standby_normal", "standby_reserve"),
		},
		"mem.system_pool_size": {
			family:     "mem",
			title:      "System Memory Pool",
			units:      "bytes",
			chartType:  "stacked",
			dimensions: unscaled("absolute", "paged", "non-paged"),
		},
		"mem.system_pool_paged": {
			family:     "mem",
			title:      "Paged System Memory Pool",
			units:      "bytes",
			chartType:  "line",
			dimensions: unscaled("absolute", "resident"),
		},
		"mem.system_pool_allocs": {
			family:     "mem",
			title:      "System Pool Allocations",
			units:      "allocations/s",
			chartType:  "line",
			dimensions: unscaled("incremental", "paged", "non-paged"),
		},
		"mem.system_page_table_entries": {
			family:     "mem",
			title:      "Unused page table entries.",
			units:      "pages",
			chartType:  "line",
			dimensions: unscaled("absolute", "free"),
		},
		"mem.system_code": {
			family:     "mem",
			title:      "System Code Memory",
			units:      "bytes",
			chartType:  "line",
			dimensions: unscaled("absolute", "resident", "total"),
		},
		"mem.system_drivers": {
			family:     "mem",
			title:      "System Driver Memory",
			units:      "bytes",
			chartType:  "line",
			dimensions: unscaled("absolute", "resident", "total"),
		},
		"mem.pgfaults": {
			family:    "page faults",
			title:     "Memory Page Faults",
			units:     "faults/s",
			chartType: "line",
			dimensions: []wireDimension{
				{name: "minor", algorithm: "incremental", multiplier: 1, divisor: 1},
				{name: "major", algorithm: "incremental", multiplier: -1, divisor: 1},
			},
		},
		"mem.page_faults_breakdown": {
			family:     "page faults",
			title:      "Memory Page Fault Breakdown",
			units:      "faults/s",
			chartType:  "line",
			dimensions: unscaled("incremental", "cache", "demand_zero", "transition", "write_copies"),
		},
		"mem.transition_repurposed": {
			family:     "page faults",
			title:      "Transition Pages Repurposed",
			units:      "pages/s",
			chartType:  "line",
			dimensions: unscaled("incremental", "repurposed"),
		},
		"mem.pagefile_usage": {
			family:     "pagefile",
			title:      "Paging file usage",
			units:      "bytes",
			chartType:  "stacked",
			dimensions: unscaled("absolute", "free", "used"),
		},
		"mem.numa_node_mem_usage": {
			family:    "numa",
			title:     "NUMA Node Memory Usage",
			units:     "bytes",
			chartType: "line",
			dimensions: []wireDimension{
				{name: "free", algorithm: "absolute", multiplier: 1048576, divisor: 1},
				{name: "standby", algorithm: "absolute", multiplier: 1048576, divisor: 1},
			},
		},
		"system.processes": {
			family:     "processes",
			title:      "System Processes",
			units:      "processes",
			chartType:  "line",
			dimensions: single("running", "absolute", 1),
		},
		"system.threads": {
			family:     "processes",
			title:      "Threads",
			units:      "threads",
			chartType:  "line",
			dimensions: single("threads", "absolute", 1),
		},
		"system.ctxt": {
			family:     "processes",
			title:      "CPU Context Switches",
			units:      "context switches/s",
			chartType:  "line",
			dimensions: single("switches", "incremental", 1),
		},
		"system.processor_queue_length": {
			family:     "system",
			title:      "The number of threads in the processor queue.",
			units:      "threads",
			chartType:  "line",
			dimensions: single("threads", "absolute", 1),
		},
		"system.uptime": {
			family:     "uptime",
			title:      "System Uptime",
			units:      "seconds",
			chartType:  "line",
			dimensions: single("uptime", "absolute", 1000),
		},
		"system.clock_sync_offset": {
			family:     "clock synchronization",
			title:      "Computed Time Offset Between Local System and Reference Clock",
			units:      "milliseconds",
			chartType:  "line",
			dimensions: single("offset", "absolute", 1000),
		},
		"system.net": {
			family:     "network",
			title:      "Physical Network Interfaces Aggregated Bandwidth",
			units:      "kilobits/s",
			chartType:  "area",
			dimensions: bandwidth,
		},
		"net.net": {
			title:      "Bandwidth",
			units:      "kilobits/s",
			chartType:  "area",
			dimensions: bandwidth,
			variables:  []string{"nic_speed_max"},
		},
		"net.packets": {
			title:     "Packets",
			units:     "packets/s",
			chartType: "line",
			dimensions: []wireDimension{
				{name: "received", algorithm: "incremental", multiplier: 1, divisor: 1},
				{name: "sent", algorithm: "incremental", multiplier: -1, divisor: 1},
			},
		},
		"net.speed": {
			title:      "Interface Speed",
			units:      "kilobits/s",
			chartType:  "line",
			dimensions: single("speed", "absolute", 1000),
		},
		"net.errors": {
			title:      "Interface Errors",
			units:      "errors/s",
			chartType:  "line",
			dimensions: inboundOutbound,
		},
		"net.drops": {
			title:      "Interface Drops",
			units:      "drops/s",
			chartType:  "line",
			dimensions: inboundOutbound,
		},
		"net.unknown_protocol_packets": {
			title:      "Packets Received with Unknown Protocol",
			units:      "packets/s",
			chartType:  "line",
			dimensions: single("inbound", "incremental", 1),
		},
		"net.queue_length": {
			title:      "Interface Output Queue Length",
			units:      "packets",
			chartType:  "line",
			dimensions: single("length", "absolute", 1),
		},
		"net.rsc_connections": {
			title:      "Active TCP Connections Offloaded by RSC",
			units:      "connections",
			chartType:  "line",
			dimensions: single("connections", "absolute", 1),
		},
		"net.rsc_packets": {
			title:      "TCP RSC Coalesced Packets",
			units:      "packets/s",
			chartType:  "line",
			dimensions: single("packets", "incremental", 1),
		},
		"net.rsc_exceptions": {
			title:      "TCP RSC Exceptions",
			units:      "exceptions/s",
			chartType:  "line",
			dimensions: single("exceptions", "incremental", 1),
		},
		"net.rsc_average_packet_size": {
			title:      "TCP RSC Average Packet Size",
			units:      "bytes",
			chartType:  "line",
			dimensions: single("average", "absolute", 1),
		},
		"net.chimney_connections": {
			title:      "Active TCP Connections Offloaded with Chimney",
			units:      "connections",
			chartType:  "line",
			dimensions: single("connections", "absolute", 1),
		},
		"disk.space": {
			title:     "Disk Space Usage",
			units:     "GiB",
			chartType: "stacked",
			dimensions: []wireDimension{
				{name: "avail", algorithm: "absolute", multiplier: 1, divisor: 1073741824},
				{name: "used", algorithm: "absolute", multiplier: 1, divisor: 1073741824},
			},
		},
		"system.io": {
			family:    "disk",
			title:     "Disk I/O",
			units:     "KiB/s",
			chartType: "area",
			dimensions: []wireDimension{
				{name: "reads", algorithm: "incremental", multiplier: 1, divisor: 1024},
				{name: "writes", algorithm: "incremental", multiplier: -1, divisor: 1024},
			},
		},
		"disk.io": {
			family:    "io",
			title:     "Disk I/O Bandwidth",
			units:     "KiB/s",
			chartType: "area",
			dimensions: []wireDimension{
				{name: "reads", algorithm: "incremental", multiplier: 1, divisor: 1024},
				{name: "writes", algorithm: "incremental", multiplier: -1, divisor: 1024},
			},
		},
		"disk.ops": {
			family:     "ops",
			title:      "Disk Completed I/O Operations",
			units:      "operations/s",
			chartType:  "line",
			dimensions: readsWrites("incremental", 1),
		},
		"disk.util": {
			family:     "utilization",
			title:      "Disk Utilization Time",
			units:      "% of time working",
			chartType:  "area",
			dimensions: single("utilization", "absolute", 1),
		},
		"disk.busy": {
			family:     "utilization",
			title:      "Disk Busy Time",
			units:      "milliseconds",
			chartType:  "area",
			dimensions: single("busy", "incremental", 1),
		},
		"disk.iotime": {
			family:     "utilization",
			title:      "Disk Total I/O Time",
			units:      "milliseconds/s",
			chartType:  "area",
			dimensions: readsWrites("incremental", 1),
		},
		"disk.qops": {
			family:     "ops",
			title:      "Disk Current I/O Operations",
			units:      "operations",
			chartType:  "line",
			dimensions: single("operations", "absolute", 1),
		},
		"disk.await": {
			family:     "latency",
			title:      "Average Completed I/O Operation Time",
			units:      "milliseconds/operation",
			chartType:  "line",
			dimensions: readsWrites("absolute", 1000),
		},
		"disk.svctm": {
			family:     "latency",
			title:      "Average Service Time",
			units:      "milliseconds/operation",
			chartType:  "line",
			dimensions: single("svctm", "absolute", 1000),
		},
		"disk.avgsz": {
			family:     "io",
			title:      "Average Completed I/O Operation Bandwidth",
			units:      "KiB/operation",
			chartType:  "area",
			dimensions: readsWrites("absolute", 1024),
		},
		"disk.split": {
			family:     "iops",
			title:      "Split I/O Operations",
			units:      "operations/s",
			chartType:  "line",
			dimensions: single("discards", "incremental", 1),
		},
		"ip.tcppackets": {
			family:     "tcp",
			title:      "TCP Packets",
			units:      "packets/s",
			chartType:  "area",
			dimensions: receivedSent,
		},
		"ipv4.tcppackets": {
			family:     "tcp",
			title:      "IPv4 TCP Packets",
			units:      "packets/s",
			chartType:  "area",
			dimensions: receivedSent,
		},
		"ipv6.tcppackets": {
			family:     "tcp6",
			title:      "IPv6 TCP Packets",
			units:      "packets/s",
			chartType:  "area",
			dimensions: receivedSent,
		},
		"ipv4.udppackets": {
			family:     "udp",
			title:      "IPv4 UDP Packets",
			units:      "packets/s",
			chartType:  "area",
			dimensions: receivedSent,
		},
		"ipv6.udppackets": {
			family:     "udp6",
			title:      "IPv6 UDP Packets",
			units:      "packets/s",
			chartType:  "area",
			dimensions: receivedSent,
		},
		"ip.tcpsock": {
			family:     "tcp",
			title:      "TCP Connections",
			units:      "active connections",
			chartType:  "line",
			dimensions: single("connections", "absolute", 1),
		},
		"ip.tcpopens": {
			family:     "tcp",
			title:      "TCP Opens",
			units:      "connections/s",
			chartType:  "line",
			dimensions: unscaled("incremental", "active", "passive"),
		},
		"ip.tcphandshake": {
			family:     "tcp",
			title:      "TCP Handshake Issues",
			units:      "events/s",
			chartType:  "line",
			dimensions: unscaled("incremental", "EstabResets", "AttemptFails"),
		},
		"ip.tcperrors": {
			family:    "tcp",
			title:     "TCP Errors",
			units:     "packets/s",
			chartType: "line",
			dimensions: []wireDimension{
				{name: "RetransSegs", algorithm: "incremental", multiplier: -1, divisor: 1},
			},
		},
		"ipv4.udperrors": {
			family:     "udp",
			title:      "IPv4 UDP Errors",
			units:      "events/s",
			chartType:  "line",
			dimensions: unscaled("incremental", "InErrors", "NoPorts"),
		},
		"ipv6.udperrors": {
			family:     "udp6",
			title:      "IPv6 UDP Errors",
			units:      "events/s",
			chartType:  "line",
			dimensions: unscaled("incremental", "InErrors", "NoPorts"),
		},
		"smb.server_shares_current_open_file_count": {
			family:     "shares",
			title:      "Current open file count on the SMB share",
			units:      "files",
			chartType:  "line",
			dimensions: single("open", "absolute", 1),
		},
		"smb.server_shares_write_requests": {
			family:     "shares",
			title:      "Write requests on the SMB share",
			units:      "requests/s",
			chartType:  "line",
			dimensions: single("writes", "incremental", 1),
		},
		"smb.server_shares_read_requests": {
			family:     "shares",
			title:      "Read requests on the SMB share",
			units:      "requests/s",
			chartType:  "line",
			dimensions: single("reads", "incremental", 1),
		},
		"smb.server_shares_metadata_requests": {
			family:     "shares",
			title:      "Metadata requests on the SMB share",
			units:      "requests/s",
			chartType:  "line",
			dimensions: single("metadata", "incremental", 1),
		},
		"smb.server_shares_files_opened": {
			family:     "shares",
			title:      "Files opened on the SMB share",
			units:      "files/s",
			chartType:  "line",
			dimensions: single("opened", "incremental", 1),
		},
		"smb.server_shares_tree_connects": {
			family:     "shares",
			title:      "Tree connects on the SMB share",
			units:      "connections",
			chartType:  "line",
			dimensions: single("connects", "absolute", 1),
		},
		"smb.server_shares_traffic": {
			family:     "shares",
			title:      "Traffic on the SMB share",
			units:      "bytes/s",
			chartType:  "area",
			dimensions: receivedSent,
		},
		"terminal_services.sessions": {
			family:     "sessions",
			title:      "Terminal Services sessions",
			units:      "sessions",
			chartType:  "stacked",
			dimensions: unscaled("absolute", "active", "inactive"),
		},
		"ping.host_rtt": {
			family:    "latency",
			title:     "Ping round-trip time",
			units:     "milliseconds",
			chartType: "area",
			dimensions: []wireDimension{
				{name: "min", algorithm: "absolute", multiplier: 1, divisor: 1000},
				{name: "max", algorithm: "absolute", multiplier: 1, divisor: 1000},
				{name: "avg", algorithm: "absolute", multiplier: 1, divisor: 1000},
			},
		},
		"ping.host_std_dev_rtt": {
			family:    "latency",
			title:     "Ping round-trip time standard deviation",
			units:     "milliseconds",
			chartType: "line",
			dimensions: []wireDimension{
				{name: "std_dev", algorithm: "absolute", multiplier: 1, divisor: 1000},
			},
		},
		"ping.host_packet_loss": {
			family:    "packet loss",
			title:     "Ping packet loss",
			units:     "percentage",
			chartType: "line",
			dimensions: []wireDimension{
				{name: "loss", algorithm: "absolute", multiplier: 1, divisor: 1000},
			},
		},
	}
	instance := func(context string, labels map[string]string) wireChart {
		chart := native[context]
		chart.context = context
		chart.labels = labels
		return chart
	}

	// One chart per instance in the fixture. Ethernet and Ethernet#1 report
	// only their byte totals; the interface without traffic has none, and the
	// adapters that are also interfaces are charted once, as real. Label
	// values carry slashes for backslashes, as the Agent stores the native
	// pagefile label.
	want := []wireChart{
		instance("system.cpu", map[string]string{}),
		instance("cpu.cpu", map[string]string{"cpu": "cpu0"}),
		instance("cpu.cpu", map[string]string{"cpu": "cpu1"}),
		instance("system.ram", map[string]string{}),
		instance("mem.pagefile_usage", map[string]string{"pagefile": "C:/pagefile.sys"}),
		instance("mem.pagefile_usage", map[string]string{"pagefile": "D:/pagefile.sys"}),
		instance("mem.numa_node_mem_usage", map[string]string{"node": "0"}),
		instance("mem.numa_node_mem_usage", map[string]string{"node": "1"}),
		instance("system.processes", map[string]string{}),
		instance("system.threads", map[string]string{}),
		instance("system.ctxt", map[string]string{}),
		instance("system.processor_queue_length", map[string]string{}),
		instance("system.uptime", map[string]string{}),
		instance("system.clock_sync_offset", map[string]string{}),
		instance("terminal_services.sessions", map[string]string{}),
		instance("system.net", map[string]string{}),
		instance("net.net", map[string]string{"device": "Ethernet", "interface_type": "real"}),
		instance("net.net", map[string]string{"device": "Ethernet#1", "interface_type": "real"}),
		instance("disk.space", map[string]string{
			"mount_point":   "C:",
			"drive_type":    "fixed",
			"filesystem":    "NTFS",
			"rw_mode":       "rw",
			"serial_number": "0xBEF3E296",
		}),
		instance("disk.space", map[string]string{
			"mount_point":   "D:",
			"drive_type":    "fixed",
			"filesystem":    "unknown",
			"rw_mode":       "rw",
			"serial_number": "0xABCD",
		}),
		instance("system.io", map[string]string{}),
		instance("ping.host_rtt", map[string]string{"host": "windows.example.com"}),
		instance("ping.host_std_dev_rtt", map[string]string{"host": "windows.example.com"}),
		instance("ping.host_packet_loss", map[string]string{"host": "windows.example.com"}),
	}
	for context := range native {
		if strings.HasPrefix(context, "ip.") || strings.HasPrefix(context, "ipv4.") ||
			strings.HasPrefix(context, "ipv6.") {
			want = append(want, instance(context, map[string]string{}))
		}
		if strings.HasPrefix(context, "mem.") && context != "mem.pagefile_usage" &&
			context != "mem.numa_node_mem_usage" {
			want = append(want, instance(context, map[string]string{}))
		}
		if strings.HasPrefix(context, "net.") {
			want = append(want,
				instance(context, map[string]string{"device": "Uplink", "interface_type": "real"}),
				instance(context, map[string]string{"device": "Team Member", "interface_type": "virtual"}),
			)
		}
		// The native agent labels each share with its instance name too; the
		// plugin protocol sends its backslashes as slashes, and the Agent then
		// stores the share labels of both as //_/C_ and //_/IPC_.
		if strings.HasPrefix(context, "smb.") {
			want = append(want,
				instance(context, map[string]string{"share": "//*/C$"}),
				instance(context, map[string]string{"share": "//*/IPC$"}),
			)
		}
		// The native agent labels the device ID with slashes for backslashes
		// too, and leaves out the empty mount point of a disk without a
		// lettered volume (string_strdupz returns NULL for an empty string).
		if strings.HasPrefix(context, "disk.") && context != "disk.space" {
			want = append(want,
				instance(context, map[string]string{
					"device":      "Disk 0",
					"mount_point": "C:",
					"model":       "QEMU HARDDISK",
					"device_id":   "//./PHYSICALDRIVE0",
				}),
				instance(context, map[string]string{
					"device":    "Disk 1",
					"model":     "Virtual Disk",
					"device_id": "//./PHYSICALDRIVE1",
				}),
			)
		}
	}
	// WMI's own contexts have no other producer to compare with;
	// TestCollector_JobV2ClockOffset and
	// TestCollector_TimeServiceCountersReachCharts cover the clock ones.
	published := slices.DeleteFunc(publishedCharts(t), func(chart wireChart) bool {
		return strings.HasPrefix(chart.context, "wmi.")
	})
	for i, chart := range published {
		if strings.HasPrefix(chart.context, "net.") || chart.context == "disk.space" {
			published[i].family = ""
		}
	}
	assert.ElementsMatch(t, want, published)
}

// The ping charts share the go.d ping collector's contexts, and the Agent
// merges every instance of a context into one definition, so each chart must
// keep that collector's definition. Its chart template is the oracle.
func TestPingChartsMatchPingCollector(t *testing.T) {
	type dimension struct {
		name       string
		multiplier int
		divisor    int
		hidden     bool
	}
	type chart struct {
		title      string
		family     string
		units      string
		chartType  string
		dimensions []dimension
	}
	compile := func(templateYAML []byte) map[string]chart {
		t.Helper()
		spec, err := charttpl.DecodeYAML(templateYAML)
		require.NoError(t, err)
		program, err := chartengine.Compile(spec, 1)
		require.NoError(t, err)
		charts := make(map[string]chart)
		for _, compiled := range program.Charts() {
			def := chart{
				title:     compiled.Meta.Title,
				family:    compiled.Meta.Family,
				units:     compiled.Meta.Units,
				chartType: string(compiled.Meta.Type),
			}
			for _, dim := range compiled.Dimensions {
				def.dimensions = append(def.dimensions, dimension{
					name:       dim.NameTemplate.Raw,
					multiplier: dim.Multiplier,
					divisor:    dim.Divisor,
					hidden:     dim.Hidden,
				})
			}
			charts[compiled.Meta.Context] = def
		}
		return charts
	}
	pingTemplate, err := os.ReadFile("../../../go.d/collector/ping/charts.yaml")
	require.NoError(t, err)
	oracle := compile(pingTemplate)

	var shared int
	for context, published := range compile([]byte(chartTemplateYAML)) {
		if !strings.HasPrefix(context, "ping.") {
			continue
		}
		shared++
		want, ok := oracle[context]
		require.True(t, ok, "%s is not a ping collector context", context)
		assert.Equal(t, want, published, context)
	}
	assert.Positive(t, shared)
}
