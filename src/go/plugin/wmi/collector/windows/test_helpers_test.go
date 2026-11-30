// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/pinger"
)

type queryResult struct {
	rows []map[string]any
	err  error
}

type fakeSession struct {
	results map[string]queryResult
	queries []string
	closed  int
}

func (f *fakeSession) Query(_ context.Context, wql string) ([]map[string]any, error) {
	f.queries = append(f.queries, wql)
	result, ok := f.results[wql]
	if !ok {
		return nil, errors.New("unexpected query")
	}
	return result.rows, result.err
}

func (f *fakeSession) Close() { f.closed++ }

type sessionFailure struct{ error }

func (sessionFailure) SessionFailed() bool { return true }

type stalledSession struct{ fakeSession }

func (s *stalledSession) Query(ctx context.Context, wql string) ([]map[string]any, error) {
	s.queries = append(s.queries, wql)
	<-ctx.Done()
	return nil, ctx.Err()
}

// fakePinger answers every probe with its sample and error, or with probe when
// set. It records the configuration it was created with and the probed hosts.
type fakePinger struct {
	sample pinger.Sample
	err    error
	probe  func(ctx context.Context) (pinger.Sample, error)
	config pinger.Config
	hosts  []string
}

func (f *fakePinger) Probe(ctx context.Context, host string) (pinger.Sample, error) {
	f.hosts = append(f.hosts, host)
	if f.probe != nil {
		return f.probe(ctx)
	}
	return f.sample, f.err
}

func (f *fakePinger) ProbeAndTrack(ctx context.Context, host string) (pinger.Sample, error) {
	return f.Probe(ctx, host)
}

func (f *fakePinger) factory(cfg pinger.Config, _ *logger.Logger) (pinger.Client, error) {
	f.config = cfg
	return f, nil
}

// answeredPing is a probe whose three echo requests all got replies.
func answeredPing() pinger.Sample {
	return pinger.Sample{
		Host:        "windows.example.com",
		PacketsSent: 3,
		PacketsRecv: 3,
		RTT: pinger.RTTSummary{
			Valid:  true,
			Min:    1200 * time.Microsecond,
			Max:    2500 * time.Microsecond,
			Avg:    1800 * time.Microsecond,
			StdDev: 500 * time.Microsecond,
		},
	}
}

// notPermitted is the error the pinger returns when the system refuses to
// create a raw ICMP socket.
func notPermitted(errno syscall.Errno) error {
	listen := &net.OpError{
		Op:  "listen",
		Net: "ip4:icmp",
		Err: os.NewSyscallError("socket", errno),
	}
	return &pinger.ProbeError{
		Host:  "windows.example.com",
		Stage: "run",
		Err:   fmt.Errorf("ip %q iface %q: %w", "192.0.2.1", "", listen),
	}
}

// fixturePollerTime is the poller's clock in the fixture collections: 1.5 s
// behind the host's clock in systemRow. It stands still, so every query takes
// no time.
var fixturePollerTime = time.Date(2022, 6, 19, 4, 26, 39, 734567800, time.UTC)

func configuredCollector() *Collector {
	c := New()
	c.queryClock = func() time.Time { return fixturePollerTime }
	c.Host = "windows.example.com"
	c.Auth = "ntlm"
	c.Username = "fixture-account"
	c.Password = "fixture-secret"
	ping := &fakePinger{
		sample: answeredPing(),
	}
	c.newPinger = ping.factory
	return c
}

func fixtureRows(records ...map[string]any) queryResult {
	// WMI property names are case-insensitive. The query client lowercases them.
	rows := make([]map[string]any, 0, len(records))
	for _, record := range records {
		row := make(map[string]any, len(record))
		for key, value := range record {
			row[strings.ToLower(key)] = value
		}
		rows = append(rows, row)
	}
	return queryResult{
		rows: rows,
	}
}

// processorRow is a Processor Information instance with raw times, in 100 ns
// units, per mode.
func processorRow[T uint64 | string](name string, interrupt, user, privileged, dpc, idle T) map[string]any {
	return map[string]any{
		"Name":                  name,
		"PercentInterruptTime":  interrupt,
		"PercentUserTime":       user,
		"PercentPrivilegedTime": privileged,
		"PercentDPCTime":        dpc,
		"PercentIdleTime":       idle,
	}
}

// systemRow is a System counter set instance as DCOM decodes it. The host
// booted 86401.2345678 seconds before the sample, taken at
// 2022-06-19 04:26:41.2345678 UTC by its clock; times are 100 ns ticks.
func systemRow() map[string]any {
	return map[string]any{
		"Processes":             uint32(69),
		"Threads":               uint32(951),
		"ContextSwitchesPersec": uint32(4294967000),
		"ProcessorQueueLength":  uint32(3),
		"SystemUpTime":          uint64(133000000000000000),
		"Timestamp_Object":      uint64(133000864012345678),
		"Frequency_Object":      uint64(10000000),
	}
}

// timeServiceRow is the Windows Time Service counter set's row as DCOM decodes
// it: the offset as uint64, the round trip and the source count as uint32,
// both times in microseconds. Every value is distinct.
func timeServiceRow() map[string]any {
	return map[string]any{
		"ComputedTimeOffset":       uint64(48271),
		"NTPRoundtripDelay":        uint32(56702),
		"NTPClientTimeSourceCount": uint32(2),
	}
}

// terminalServicesRow is the Terminal Services counter set's row as DCOM
// decodes it: every counter is uint32. Every value is distinct.
func terminalServicesRow() map[string]any {
	return map[string]any{
		"ActiveSessions":   uint32(4),
		"InactiveSessions": uint32(7),
	}
}

// smbServerRow is the Server counter set's row as DCOM decodes it: byte totals
// as uint64, the other counters as uint32. Every value is distinct.
func smbServerRow() map[string]any {
	return map[string]any{
		"BytesReceivedPersec":      uint64(3288867940),
		"BytesTransmittedPersec":   uint64(119347308),
		"ServerSessions":           uint32(3),
		"SessionsLoggedOff":        uint32(8),
		"SessionsTimedOut":         uint32(11),
		"SessionsErroredOut":       uint32(2),
		"SessionsForcedOff":        uint32(1),
		"LogonPersec":              uint32(18),
		"ErrorsLogon":              uint32(4),
		"ErrorsAccessPermissions":  uint32(5),
		"ErrorsGrantedAccess":      uint32(6),
		"FilesOpen":                uint32(7),
		"FilesOpenedTotal":         uint32(20764),
		"ErrorsSystem":             uint32(9),
		"WorkItemShortages":        uint32(10),
		"BlockingRequestsRejected": uint32(12),
		"PoolPagedFailures":        uint32(13),
		"PoolNonpagedFailures":     uint32(14),
	}
}

// smbShareRow is an SMB Server Shares instance as DCOM decodes it: the read
// and write requests as uint32, the other counters as uint64. Every value is
// distinct.
func smbShareRow(name string) map[string]any {
	return map[string]any{
		"Name":                   name,
		"CurrentOpenFileCount":   uint64(15),
		"TreeConnectCount":       uint64(16),
		"ReadRequestsPersec":     uint32(394),
		"WriteRequestsPersec":    uint32(3072),
		"MetadataRequestsPersec": uint64(366),
		"FilesOpenedPersec":      uint64(57),
		"ReceivedBytesPersec":    uint64(3221619890),
		"SentBytesPersec":        uint64(332094),
	}
}

// memoryCountersRow is a Memory counter set instance as DCOM decodes it: byte
// counts as uint64, per-second counters and counts as uint32. Every value is
// distinct; Pages/sec is the sum of the pages read and written.
func memoryCountersRow() map[string]any {
	return map[string]any{
		"PageFaultsPersec":                uint32(575466442),
		"PagesPersec":                     uint32(2304136),
		"AvailableBytes":                  uint64(10437402624),
		"PageReadsPersec":                 uint32(291996),
		"PageWritesPersec":                uint32(5),
		"PagesInputPersec":                uint32(2304130),
		"PagesOutputPersec":               uint32(6),
		"CommittedBytes":                  uint64(2267668480),
		"CommitLimit":                     uint64(14808518656),
		"CacheBytes":                      uint64(85794816),
		"CacheBytesPeak":                  uint64(235356160),
		"SystemCacheResidentBytes":        uint64(81920),
		"FreeAndZeroPageListBytes":        uint64(4500127744),
		"ModifiedPageListBytes":           uint64(191234048),
		"StandbyCacheCoreBytes":           uint64(4096),
		"StandbyCacheNormalPriorityBytes": uint64(2746179584),
		"StandbyCacheReserveBytes":        uint64(3191095296),
		"PoolPagedBytes":                  uint64(346816512),
		"PoolNonpagedBytes":               uint64(87597056),
		"PoolPagedResidentBytes":          uint64(335323136),
		"PoolPagedAllocs":                 uint32(423244),
		"PoolNonpagedAllocs":              uint32(221739),
		"FreeSystemPageTableEntries":      uint32(12302931),
		"SystemCodeResidentBytes":         uint64(8192),
		"SystemCodeTotalBytes":            uint64(12288),
		"SystemDriverResidentBytes":       uint64(29765632),
		"SystemDriverTotalBytes":          uint64(16011264),
		"CacheFaultsPersec":               uint32(49373616),
		"DemandZeroFaultsPersec":          uint32(199225414),
		"TransitionFaultsPersec":          uint32(348256032),
		"WriteCopiesPersec":               uint32(2372610),
		"TransitionPagesRePurposedPersec": uint32(3),
	}
}

// physicalDiskRow is a PhysicalDisk instance as DCOM decodes it: byte counts,
// time integrals and the idle time with its timestamp as uint64, operation
// counts, average timers and their bases as uint32. Each average timer is the
// low 32 bits of its queue-length integral, as Windows reports it.
func physicalDiskRow(name string) map[string]any {
	return map[string]any{
		"Name":                       name,
		"DiskReadBytesPersec":        uint64(8555499008),
		"DiskWriteBytesPersec":       uint64(43681006080),
		"DiskReadsPersec":            uint32(218802),
		"DiskWritesPersec":           uint32(2805931),
		"SplitIOPerSec":              uint32(160491),
		"CurrentDiskQueueLength":     uint32(2),
		"PercentDiskTime":            uint64(111251464098),
		"PercentDiskReadTime":        uint64(6537594026),
		"PercentDiskWriteTime":       uint64(104713870072),
		"PercentIdleTime":            uint64(40333877810720),
		"PercentIdleTime_Base":       uint64(134402530853236929),
		"AvgDisksecPerRead":          uint32(2242626730),
		"AvgDisksecPerRead_Base":     uint32(218802),
		"AvgDiskReadQueueLength":     uint64(6537594026),
		"AvgDisksecPerWrite":         uint32(1634654968),
		"AvgDisksecPerWrite_Base":    uint32(2805931),
		"AvgDiskWriteQueueLength":    uint64(104713870072),
		"AvgDisksecPerTransfer":      uint32(3877281698),
		"AvgDisksecPerTransfer_Base": uint32(3024733),
		"AvgDiskQueueLength":         uint64(111251464098),
		"AvgDiskBytesPerRead":        uint64(8555499008),
		"AvgDiskBytesPerRead_Base":   uint32(218802),
		"AvgDiskBytesPerWrite":       uint64(43681006080),
		"AvgDiskBytesPerWrite_Base":  uint32(2805931),
		"Frequency_PerfTime":         uint64(10000000),
	}
}

// fixtureSystemUUID is the fixture host's SMBIOS system UUID, as Windows
// reports it.
const fixtureSystemUUID = "4C4C4544-0042-3510-8051-B7C04F4E4D32"

// systemUUIDResult is the fixture host's reply to the identity query.
func systemUUIDResult() queryResult {
	return fixtureRows(map[string]any{"UUID": fixtureSystemUUID})
}

func validQueryResults() map[string]queryResult {
	return map[string]queryResult{
		querySystemUUID: systemUUIDResult(),
		// Instances come in no particular order; "1,0" is the first processor
		// of the second NUMA node.
		queryCPU: fixtureRows(
			processorRow[uint64]("_Total", 10, 100, 50, 5, 1000),
			processorRow[uint64]("0,_Total", 10, 100, 50, 5, 1000),
			processorRow[uint64]("1,0", 5, 5, 5, 5, 5),
			processorRow[uint64]("0,1", 0, 0, 0, 0, 0),
			processorRow[uint64]("0,0", 0, 100, 0, 0, 900),
		),
		queryMemory: fixtureRows(map[string]any{
			"TotalVisibleMemorySize": "8388608",
			"FreePhysicalMemory":     uint64(2097152),
			"TotalVirtualMemorySize": uint64(12582912),
			"FreeVirtualMemory":      "9437184",
		}),
		queryMemoryCounters: fixtureRows(memoryCountersRow()),
		// Paging files carry the NT prefix; WinRM reports the numbers as text.
		queryPagingFiles: fixtureRows(
			map[string]any{
				"Name":              `\??\C:\pagefile.sys`,
				"PercentUsage":      uint32(88040),
				"PercentUsage_Base": uint32(475136),
			},
			map[string]any{"Name": `\??\D:\pagefile.sys`, "PercentUsage": "1024", "PercentUsage_Base": "262144"},
			map[string]any{"Name": "_Total", "PercentUsage": uint32(89064), "PercentUsage_Base": uint32(737280)},
		),
		queryNUMANodes: fixtureRows(
			map[string]any{"Name": "0", "FreeAndZeroPageListMBytes": uint32(4304), "StandbyListMBytes": uint32(5662)},
			map[string]any{"Name": "1", "FreeAndZeroPageListMBytes": "1157", "StandbyListMBytes": "6598"},
			map[string]any{
				"Name":                      "_Total",
				"FreeAndZeroPageListMBytes": uint32(5461),
				"StandbyListMBytes":         uint32(12260),
			},
		),
		querySystem:           fixtureRows(systemRow()),
		queryTerminalServices: fixtureRows(terminalServicesRow()),
		queryTimeService:      fixtureRows(timeServiceRow()),
		queryNetworkInterfaces: fixtureRows(
			map[string]any{"Name": "Ethernet", "BytesReceivedPersec": uint64(190), "BytesSentPersec": uint64(30)},
			map[string]any{"Name": "Ethernet#1", "BytesReceivedPersec": uint64(0), "BytesSentPersec": "70"},
			map[string]any{"Name": "isatap.example.com", "BytesReceivedPersec": uint64(0), "BytesSentPersec": "0"},
		),
		// The TCP and UDP counter sets have one row per IP version; WinRM
		// reports the numbers as text.
		queryTCPv4: fixtureRows(map[string]any{
			"SegmentsReceivedPersec":      uint32(1130775),
			"SegmentsSentPersec":          uint32(1406820),
			"ConnectionsEstablished":      uint32(6),
			"ConnectionsActive":           uint32(5194),
			"ConnectionsPassive":          uint32(3548),
			"ConnectionsReset":            uint32(168),
			"ConnectionFailures":          uint32(208),
			"SegmentsRetransmittedPersec": uint32(6689),
		}),
		queryTCPv6: fixtureRows(map[string]any{
			"SegmentsReceivedPersec":      uint32(1572),
			"SegmentsSentPersec":          uint32(1599),
			"ConnectionsEstablished":      uint32(0),
			"ConnectionsActive":           uint32(76),
			"ConnectionsPassive":          uint32(49),
			"ConnectionsReset":            uint32(0),
			"ConnectionFailures":          uint32(74),
			"SegmentsRetransmittedPersec": uint32(32),
		}),
		queryUDPv4: fixtureRows(map[string]any{
			"DatagramsReceivedPersec": uint32(187524),
			"DatagramsSentPersec":     uint32(203100),
			"DatagramsReceivedErrors": uint32(0),
			"DatagramsNoPortPersec":   uint32(86178),
		}),
		queryUDPv6: fixtureRows(map[string]any{
			"DatagramsReceivedPersec": "1745",
			"DatagramsSentPersec":     "1411",
			"DatagramsReceivedErrors": "0",
			"DatagramsNoPortPersec":   "822",
		}),
		// The Network Adapter counter set lists the interfaces again, under the
		// same names, plus adapters without a TCP/IP binding.
		queryNetworkAdapters: fixtureRows(
			map[string]any{"Name": "Ethernet", "BytesReceivedPersec": uint64(190), "BytesSentPersec": uint64(30)},
			map[string]any{"Name": "Ethernet#1", "BytesReceivedPersec": uint64(0), "BytesSentPersec": "70"},
			map[string]any{"Name": "isatap.example.com", "BytesReceivedPersec": uint64(0), "BytesSentPersec": "0"},
			map[string]any{"Name": "Team Member", "BytesReceivedPersec": uint64(400), "BytesSentPersec": uint64(5)},
			map[string]any{
				"Name":                "Teredo Tunneling Pseudo-Interface",
				"BytesReceivedPersec": "0",
				"BytesSentPersec":     "0",
			},
		),
		queryDisk: fixtureRows(
			map[string]any{
				"DeviceID":           "C:",
				"Size":               uint64(500000000000),
				"FreeSpace":          uint64(420000000000),
				"FileSystem":         "NTFS",
				"VolumeSerialNumber": "BEF3E296",
			},
			map[string]any{
				"DeviceID":           "D:",
				"Size":               "4294967296",
				"FreeSpace":          "0",
				"VolumeSerialNumber": "0000ABCD",
			},
		),
		// Disk 1 has no volume with a drive letter.
		queryPhysicalDisks: fixtureRows(
			physicalDiskRow("0 C:"),
			physicalDiskRow("1"),
			map[string]any{
				"Name":                 "_Total",
				"DiskReadBytesPersec":  uint64(2 * 8555499008),
				"DiskWriteBytesPersec": uint64(2 * 43681006080),
			},
		),
		queryDiskDrives: fixtureRows(
			map[string]any{"Index": uint32(1), "Model": "Virtual Disk", "DeviceID": `\\.\PHYSICALDRIVE1`},
			map[string]any{"Index": uint32(0), "Model": "QEMU HARDDISK", "DeviceID": `\\.\PHYSICALDRIVE0`},
		),
		querySMBServer: fixtureRows(smbServerRow()),
		// Shares under the counter set's instance names; WinRM reports the
		// numbers as text. _Total is not a share.
		querySMBShares: fixtureRows(
			smbShareRow(`\\*\C$`),
			map[string]any{
				"Name":                   `\\*\IPC$`,
				"CurrentOpenFileCount":   "0",
				"TreeConnectCount":       "2",
				"ReadRequestsPersec":     "0",
				"WriteRequestsPersec":    "0",
				"MetadataRequestsPersec": "13",
				"FilesOpenedPersec":      "0",
				"ReceivedBytesPersec":    "1494",
				"SentBytesPersec":        "1392",
			},
			map[string]any{"Name": "_Total", "CurrentOpenFileCount": uint64(15), "TreeConnectCount": uint64(18)},
		),
	}
}

// timedQueryResults are valid results whose processors have spent a quarter
// of the time since the epoch in user mode and the rest idle.
func timedQueryResults() map[string]queryResult {
	results := validQueryResults()
	now := uint64(time.Now().UnixNano() / 100)
	user, idle := now/4, now/4*3
	results[queryCPU] = fixtureRows(
		processorRow("_Total", 0, user, 0, 0, idle),
		processorRow("0,0", 0, user, 0, 0, idle),
		processorRow("0,1", 0, user, 0, 0, idle),
	)
	// Uplink and the virtual Team Member report every counter, the other
	// interfaces only their byte totals.
	interfaces := slices.Concat(
		results[queryNetworkInterfaces].rows,
		fixtureRows(nativeInterfaceRow("Uplink", 1000)).rows,
	)
	results[queryNetworkInterfaces] = queryResult{
		rows: interfaces,
	}
	results[queryNetworkAdapters] = queryResult{
		rows: slices.Concat(interfaces, fixtureRows(nativeInterfaceRow("Team Member", 2000)).rows),
	}
	disk0, disk1 := timedDiskRow("0 C:", 1), timedDiskRow("1", 2)
	results[queryPhysicalDisks] = fixtureRows(disk0, disk1, map[string]any{
		"Name":                 "_Total",
		"DiskReadBytesPersec":  disk0["DiskReadBytesPersec"].(uint64) + disk1["DiskReadBytesPersec"].(uint64),
		"DiskWriteBytesPersec": disk0["DiskWriteBytesPersec"].(uint64) + disk1["DiskWriteBytesPersec"].(uint64),
	})
	return results
}

// timedDiskRow is a PhysicalDisk instance whose counters have grown at fixed
// rates since the host started a day ago: per second, 20,000 reads of
// scale * 4 KiB taking scale ms each, 2,000 writes of scale * 64 KiB taking
// scale * 4 ms each and 7 split I/Os, with the disk idle 3/5 of the time at
// scale 1 and 1/5 at scale 2. The performance counter runs at 10 MHz, so each
// 32-bit average timer is the low half of its 100 ns queue-length integral. In
// a 30-second interval the read time wraps it more than once, and the read,
// write and total times differ by more than 2^31 ticks, so each timer needs its
// own integral to count its wraps.
func timedDiskRow(name string, scale uint64) map[string]any {
	uptime := uint64(time.Now().Unix()%1000000) + 86400
	reads, writes := 20000*uptime, 2000*uptime
	readTime, writeTime := reads*10000*scale, writes*40000*scale
	idleFifths := map[uint64]uint64{1: 3, 2: 1}[scale]
	return map[string]any{
		"Name":                       name,
		"DiskReadBytesPersec":        reads * 4096 * scale,
		"DiskWriteBytesPersec":       writes * 65536 * scale,
		"DiskReadsPersec":            uint32(reads),
		"DiskWritesPersec":           uint32(writes),
		"SplitIOPerSec":              uint32(7 * uptime),
		"CurrentDiskQueueLength":     uint32(3),
		"PercentDiskTime":            readTime + writeTime,
		"PercentDiskReadTime":        readTime,
		"PercentDiskWriteTime":       writeTime,
		"PercentIdleTime":            uptime * 10000000 * idleFifths / 5,
		"PercentIdleTime_Base":       133000000000000000 + uptime*10000000,
		"AvgDisksecPerRead":          uint32(readTime),
		"AvgDisksecPerRead_Base":     uint32(reads),
		"AvgDiskReadQueueLength":     readTime,
		"AvgDisksecPerWrite":         uint32(writeTime),
		"AvgDisksecPerWrite_Base":    uint32(writes),
		"AvgDiskWriteQueueLength":    writeTime,
		"AvgDisksecPerTransfer":      uint32(readTime + writeTime),
		"AvgDisksecPerTransfer_Base": uint32(reads + writes),
		"AvgDiskQueueLength":         readTime + writeTime,
		"AvgDiskBytesPerRead":        reads * 4096 * scale,
		"AvgDiskBytesPerRead_Base":   uint32(reads),
		"AvgDiskBytesPerWrite":       writes * 65536 * scale,
		"AvgDiskBytesPerWrite_Base":  uint32(writes),
		"Frequency_PerfTime":         uint64(10000000),
	}
}

type nativeDimension struct {
	context   string
	dimension string
}

// nativeInterfaceCounters maps the WMI property of each counter the native
// Windows Agent reads for an interface to the chart context and dimension it
// feeds there (src/collectors/windows.plugin/perflib-network.c,
// network_interface_init and do_network_interface).
var nativeInterfaceCounters = map[string]nativeDimension{
	"BytesReceivedPersec":          {"net.net", "received"},
	"BytesSentPersec":              {"net.net", "sent"},
	"PacketsReceivedPersec":        {"net.packets", "received"},
	"PacketsSentPersec":            {"net.packets", "sent"},
	"CurrentBandwidth":             {"net.speed", "speed"},
	"PacketsReceivedErrors":        {"net.errors", "inbound"},
	"PacketsOutboundErrors":        {"net.errors", "outbound"},
	"PacketsReceivedDiscarded":     {"net.drops", "inbound"},
	"PacketsOutboundDiscarded":     {"net.drops", "outbound"},
	"PacketsReceivedUnknown":       {"net.unknown_protocol_packets", "inbound"},
	"OutputQueueLength":            {"net.queue_length", "length"},
	"TCPActiveRSCConnections":      {"net.rsc_connections", "connections"},
	"TCPRSCCoalescedPacketsPersec": {"net.rsc_packets", "packets"},
	"TCPRSCExceptionsPersec":       {"net.rsc_exceptions", "exceptions"},
	"TCPRSCAveragePacketSize":      {"net.rsc_average_packet_size", "average"},
	"OffloadedConnections":         {"net.chimney_connections", "connections"},
}

// nativeInterfaceRow gives every counter of nativeInterfaceCounters a distinct
// value from base up, in property name order.
func nativeInterfaceRow(name string, base uint64) map[string]any {
	row := map[string]any{"Name": name}
	for i, property := range slices.Sorted(maps.Keys(nativeInterfaceCounters)) {
		row[property] = base + uint64(i)
	}
	return row
}

func metricQueries(queries []string) []string {
	var metrics []string
	for _, query := range queries {
		switch query {
		case queryCPU,
			queryMemory,
			queryMemoryCounters,
			queryPagingFiles,
			queryNUMANodes,
			querySystem,
			queryTerminalServices,
			queryTimeService,
			queryNetworkInterfaces,
			queryNetworkAdapters,
			queryTCPv4,
			queryTCPv6,
			queryUDPv4,
			queryUDPv6,
			queryDisk,
			queryPhysicalDisks,
			queryDiskDrives,
			querySMBServer,
			querySMBShares:
			metrics = append(metrics, query)
		}
	}
	return metrics
}

type wireOutput chan string

func (w wireOutput) Write(p []byte) (int, error) {
	select {
	case w <- string(p):
	default:
	}
	return len(p), nil
}

// startJob runs the collector as a V2 job, inside a synctest bubble, and
// returns a function that ticks the job and returns that tick's output.
func startJob(t *testing.T, c *Collector, vnode vnodes.VirtualNode) func(clock int) string {
	t.Helper()
	out := make(wireOutput, 1024)
	job := jobruntime.NewJobV2(jobruntime.JobV2Config{
		PluginName:  "wmi",
		Name:        "fixture",
		ModuleName:  "windows",
		FullName:    "windows_fixture",
		Module:      c,
		Out:         out,
		UpdateEvery: c.UpdateEvery,
		Vnode:       vnode,
		VnodeName:   vnode.Name,
	})
	require.NoError(t, job.AutoDetectionManaged(t.Context()))
	assert.Equal(t, 0, job.AutoDetectionEvery())

	run := jobruntime.NewManagedRun(t.Context(), nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		job.StartManaged(run)
	}()
	t.Cleanup(func() {
		run.Stop(nil)
		<-done
		job.Cleanup()
	})
	<-run.StartupDone()
	require.NoError(t, run.StartupErr())

	return func(clock int) string {
		t.Helper()
		synctest.Wait()
		job.Tick(clock)
		synctest.Wait()
		var output strings.Builder
		for len(out) > 0 {
			output.WriteString(<-out)
		}
		return output.String()
	}
}

type wireDimension struct {
	name       string
	algorithm  string
	multiplier int
	divisor    int
	hidden     bool
}

type wireChart struct {
	context    string
	family     string
	title      string
	units      string
	chartType  string
	labels     map[string]string
	dimensions []wireDimension
	// variables are the chart variables the definition declares.
	variables []string
}

var protocolField = regexp.MustCompile(`'([^']*)'|(\S+)`)

// parseCharts reads the chart definitions from plugin protocol output, by
// chart ID. Labels the Agent's protocol reserves (a leading underscore) are
// left out.
func parseCharts(t *testing.T, output string) map[string]*wireChart {
	t.Helper()
	charts := make(map[string]*wireChart)
	var current *wireChart
	for line := range strings.Lines(output) {
		var fields []string
		for _, match := range protocolField.FindAllStringSubmatch(line, -1) {
			fields = append(fields, match[1]+match[2])
		}
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "CHART":
			// CHART type.id name title units family context type priority ...
			require.GreaterOrEqual(t, len(fields), 8, line)
			current = charts[fields[1]]
			if current == nil {
				current = &wireChart{
					labels: make(map[string]string),
				}
				charts[fields[1]] = current
			}
			current.title, current.units, current.family = fields[3], fields[4], fields[5]
			current.context, current.chartType = fields[6], fields[7]
		case "DIMENSION":
			// DIMENSION id name algorithm multiplier divisor options
			require.NotNil(t, current, line)
			require.Len(t, fields, 7, line)
			multiplier, err := strconv.Atoi(fields[4])
			require.NoError(t, err)
			divisor, err := strconv.Atoi(fields[5])
			require.NoError(t, err)
			dim := wireDimension{
				name:       fields[2],
				algorithm:  fields[3],
				multiplier: multiplier,
				divisor:    divisor,
				hidden:     slices.Contains(strings.Fields(fields[6]), "hidden"),
			}
			if i := slices.IndexFunc(current.dimensions, func(d wireDimension) bool { return d.name == dim.name }); i >= 0 {
				current.dimensions[i] = dim
			} else {
				current.dimensions = append(current.dimensions, dim)
			}
		case "CLABEL":
			require.NotNil(t, current, line)
			require.GreaterOrEqual(t, len(fields), 3, line)
			if !strings.HasPrefix(fields[1], "_") {
				current.labels[fields[1]] = fields[2]
			}
		case "VARIABLE":
			// VARIABLE CHART name = value; a definition declares each one once.
			require.Len(t, fields, 5, line)
			if current != nil && !slices.Contains(current.variables, fields[2]) {
				current.variables = append(current.variables, fields[2])
			}
		case "BEGIN":
			// Updates follow; a VARIABLE line there carries a value.
			current = nil
		}
	}
	return charts
}

// parseSamples reads the collected values from plugin protocol output, by
// chart ID and dimension name, or by $name for a chart variable.
func parseSamples(t *testing.T, output string) map[string]map[string]float64 {
	t.Helper()
	samples := make(map[string]map[string]float64)
	var current map[string]float64
	for line := range strings.Lines(output) {
		var fields []string
		for _, match := range protocolField.FindAllStringSubmatch(line, -1) {
			fields = append(fields, match[1]+match[2])
		}
		switch {
		case len(fields) >= 2 && fields[0] == "BEGIN":
			current = make(map[string]float64)
			samples[fields[1]] = current
		case len(fields) >= 1 && fields[0] == "END":
			current = nil
		case len(fields) == 4 && fields[0] == "SET" && current != nil:
			value, err := strconv.ParseInt(fields[3], 10, 64)
			require.NoError(t, err, line)
			current[fields[1]] = float64(value)
		case len(fields) == 5 && fields[0] == "VARIABLE" && current != nil:
			value, err := strconv.ParseFloat(fields[4], 64)
			require.NoError(t, err, line)
			current["$"+fields[2]] = value
		}
	}
	return samples
}

// fixtureNode is the configured node of the fixture jobs. A job with a
// configured node reads neither the host's system UUID nor its inventory.
var fixtureNode = vnodes.VirtualNode{
	Name:     "fixture",
	Hostname: "fixture",
	GUID:     "245dea48-ae2a-4697-a22e-050e7e358afb",
}

// startFixtureJob starts c as a job on fixtureNode through the real V2 job path
// and returns its collect function. Call it inside a synctest bubble.
func startFixtureJob(t *testing.T, c *Collector) func(clock int) string {
	t.Helper()
	c.Vnode = fixtureNode.Name
	return startJob(t, c, fixtureNode)
}

// dimensionValues returns the samples of the charts whose context keep
// accepts, by chart instance and native dimension. A chart's instance is the
// concatenation of its values of instanceLabels: empty for a host-wide chart.
func dimensionValues(
	charts map[string]*wireChart,
	samples map[string]map[string]float64,
	keep func(context string) bool,
	instanceLabels ...string,
) map[string]map[nativeDimension]float64 {
	values := make(map[string]map[nativeDimension]float64)
	for id, chart := range charts {
		if !keep(chart.context) {
			continue
		}
		var instance string
		for _, label := range instanceLabels {
			instance += chart.labels[label]
		}
		if values[instance] == nil {
			values[instance] = make(map[nativeDimension]float64)
		}
		for dimension, value := range samples[id] {
			values[instance][nativeDimension{chart.context, dimension}] = value
		}
	}
	return values
}

// collectFixture runs a fixture job for the given number of collections (at
// least one), update_every apart, every session answering from results(), and
// returns the charts defined in all of them and the samples of the last one,
// by chart ID.
func collectFixture(
	t *testing.T,
	results func() map[string]queryResult,
	collections int,
) (map[string]*wireChart, map[string]map[string]float64) {
	t.Helper()
	var charts map[string]*wireChart
	var samples map[string]map[string]float64
	synctest.Test(t, func(t *testing.T) {
		c := configuredCollector()
		c.newSession = func(context.Context) (querySession, error) {
			return &fakeSession{
				results: results(),
			}, nil
		}
		collect := startFixtureJob(t, c)
		var all, last string
		for clock := c.UpdateEvery; clock <= collections*c.UpdateEvery; clock += c.UpdateEvery {
			if clock > c.UpdateEvery {
				time.Sleep(time.Duration(c.UpdateEvery) * time.Second)
			}
			last = collect(clock)
			all += last
		}
		charts, samples = parseCharts(t, all), parseSamples(t, last)
	})
	return charts, samples
}

// publishedCharts runs two collections through the V2 job path, so the CPU
// charts have an interval, and returns every chart the job defined.
func publishedCharts(t *testing.T) []wireChart {
	t.Helper()
	var charts []wireChart
	defined, _ := collectFixture(t, timedQueryResults, 2)
	for _, chart := range defined {
		// The job runtime's own collection charts are not the collector's.
		if !strings.HasPrefix(chart.context, "netdata.") {
			charts = append(charts, *chart)
		}
	}
	return charts
}

// counterValues places samples, by WMI property, where the counter set's
// reader stores them. It panics on a property the counter set does not have.
func counterValues(counters []rawCounter, values map[string]sample) []sample {
	samples := make([]sample, len(counters))
	for property, value := range values {
		i := slices.IndexFunc(counters, func(c rawCounter) bool { return c.property == property })
		if i < 0 {
			panic("no counter reads property " + property)
		}
		samples[i] = value
	}
	return samples
}

// fixtureNumber reads a fixture's counter value as DCOM (unsigned integers) or
// WinRM (decimal text) returns it.
func fixtureNumber(t *testing.T, value any) float64 {
	t.Helper()
	switch v := value.(type) {
	case uint32:
		return float64(v)
	case uint64:
		return float64(v)
	case string:
		n, err := strconv.ParseUint(v, 10, 64)
		require.NoError(t, err)
		return float64(n)
	}
	require.Failf(t, "unexpected fixture value", "%T", value)
	return 0
}

// withMemoryCounters adds the metrics of memoryCountersRow and of the paging
// files and NUMA nodes of validQueryResults to a collection's metrics.
func withMemoryCounters(metrics map[string]metrix.SampleValue) map[string]metrix.SampleValue {
	for metric, value := range map[string]metrix.SampleValue{
		"memory_page_faults_minor":                    573162306,
		"memory_page_faults_major":                    2304136,
		"memory_available_bytes":                      10437402624,
		"memory_page_reads":                           291996,
		"memory_page_writes":                          5,
		"memory_pages_input":                          2304130,
		"memory_pages_output":                         6,
		"memory_committed_bytes":                      2267668480,
		"memory_commit_limit_bytes":                   14808518656,
		"memory_system_cache_bytes":                   85794816,
		"memory_system_cache_peak_bytes":              235356160,
		"memory_system_cache_resident_bytes":          81920,
		"memory_free_and_zero_page_list_bytes":        4500127744,
		"memory_modified_page_list_bytes":             191234048,
		"memory_standby_cache_core_bytes":             4096,
		"memory_standby_cache_normal_priority_bytes":  2746179584,
		"memory_standby_cache_reserve_bytes":          3191095296,
		"memory_pool_paged_bytes":                     346816512,
		"memory_pool_nonpaged_bytes":                  87597056,
		"memory_pool_paged_resident_bytes":            335323136,
		"memory_pool_paged_allocations":               423244,
		"memory_pool_nonpaged_allocations":            221739,
		"memory_free_system_page_table_entries":       12302931,
		"memory_system_code_resident_bytes":           8192,
		"memory_system_code_total_bytes":              12288,
		"memory_system_driver_resident_bytes":         29765632,
		"memory_system_driver_total_bytes":            16011264,
		"memory_cache_faults":                         49373616,
		"memory_demand_zero_faults":                   199225414,
		"memory_transition_faults":                    348256032,
		"memory_write_copy_faults":                    2372610,
		"memory_transition_pages_repurposed":          3,
		`numa_node_free_and_zero_mebibytes{node="0"}`: 4304,
		`numa_node_standby_mebibytes{node="0"}`:       5662,
		`numa_node_free_and_zero_mebibytes{node="1"}`: 1157,
		`numa_node_standby_mebibytes{node="1"}`:       6598,
		// 88040 of 475136 and 1024 of 262144 pages of 4 KiB in use.
		`pagefile_used_bytes{pagefile="C:\\pagefile.sys"}`: 360611840,
		`pagefile_free_bytes{pagefile="C:\\pagefile.sys"}`: 1585545216,
		`pagefile_used_bytes{pagefile="D:\\pagefile.sys"}`: 4194304,
		`pagefile_free_bytes{pagefile="D:\\pagefile.sys"}`: 1069547520,
	} {
		metrics[metric] = value
	}
	return metrics
}

// withAnsweredPing adds the metrics of answeredPing to a collection's metrics.
func withAnsweredPing(metrics map[string]metrix.SampleValue) map[string]metrix.SampleValue {
	const host = `{host="windows.example.com"}`
	metrics["ping_packet_loss"+host] = 0
	metrics["ping_rtt_min"+host] = 1200
	metrics["ping_rtt_max"+host] = 2500
	metrics["ping_rtt_avg"+host] = 1800
	metrics["ping_rtt_std_dev"+host] = 500
	return metrics
}
