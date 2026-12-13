// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/wmi/collector/windows/internal/wmiquery"
)

// Label sets of the physical disks of validQueryResults.
const (
	disk0Labels = `{device="Disk 0",device_id="\\\\.\\PHYSICALDRIVE0",model="QEMU HARDDISK",mount_point="C:"}`
	disk1Labels = `{device="Disk 1",device_id="\\\\.\\PHYSICALDRIVE1",model="Virtual Disk"}`
)

// withDiskCounters adds the raw counter metrics of the physical disks and the
// disk totals of validQueryResults to a collection's metrics; times arrive in
// whole milliseconds.
func withDiskCounters(metrics map[string]metrix.SampleValue) map[string]metrix.SampleValue {
	for _, labels := range []string{disk0Labels, disk1Labels} {
		for metric, value := range map[string]metrix.SampleValue{
			"disk_read_bytes":              8555499008,
			"disk_written_bytes":           43681006080,
			"disk_reads":                   218802,
			"disk_writes":                  2805931,
			"disk_split_io":                160491,
			"disk_queue_length":            2,
			"disk_busy_milliseconds":       11125146,
			"disk_read_time_milliseconds":  653759,
			"disk_write_time_milliseconds": 10471387,
		} {
			metrics[metric+labels] = value
		}
	}
	metrics["disk_total_read_bytes"] = 2 * 8555499008
	metrics["disk_total_written_bytes"] = 2 * 43681006080
	return metrics
}

// withProtocolCounters adds the TCP and UDP metrics of validQueryResults to a
// collection's metrics: TCP segments per IP version, every TCP counter for
// both versions summed, and every UDP counter per version.
func withProtocolCounters(metrics map[string]metrix.SampleValue) map[string]metrix.SampleValue {
	for metric, value := range map[string]metrix.SampleValue{
		"ipv4_tcp_segments_received":     1130775,
		"ipv4_tcp_segments_sent":         1406820,
		"ipv6_tcp_segments_received":     1572,
		"ipv6_tcp_segments_sent":         1599,
		"tcp_segments_received":          1130775 + 1572,
		"tcp_segments_sent":              1406820 + 1599,
		"tcp_established_connections":    6,
		"tcp_active_opens":               5194 + 76,
		"tcp_passive_opens":              3548 + 49,
		"tcp_established_resets":         168,
		"tcp_failed_connection_attempts": 208 + 74,
		"tcp_retransmitted_segments":     6689 + 32,
		"ipv4_udp_datagrams_received":    187524,
		"ipv4_udp_datagrams_sent":        203100,
		"ipv4_udp_receive_errors":        0,
		"ipv4_udp_no_port_datagrams":     86178,
		"ipv6_udp_datagrams_received":    1745,
		"ipv6_udp_datagrams_sent":        1411,
		"ipv6_udp_receive_errors":        0,
		"ipv6_udp_no_port_datagrams":     822,
	} {
		metrics[metric] = value
	}
	return metrics
}

// Label sets of the shares of validQueryResults.
const (
	shareC   = `{share="\\\\*\\C$"}`
	shareIPC = `{share="\\\\*\\IPC$"}`
)

// withSMBCounters adds the metrics of smbServerRow and of the shares of
// validQueryResults to a collection's metrics.
func withSMBCounters(metrics map[string]metrix.SampleValue) map[string]metrix.SampleValue {
	for metric, value := range map[string]metrix.SampleValue{
		"smb_server_received_bytes":              3288867940,
		"smb_server_sent_bytes":                  119347308,
		"smb_server_sessions":                    3,
		"smb_server_sessions_logged_off":         8,
		"smb_server_sessions_timed_out":          11,
		"smb_server_sessions_errored_out":        2,
		"smb_server_sessions_forced_off":         1,
		"smb_server_logons":                      18,
		"smb_server_logon_errors":                4,
		"smb_server_access_permission_errors":    5,
		"smb_server_granted_access_errors":       6,
		"smb_server_open_files":                  7,
		"smb_server_files_opened":                20764,
		"smb_server_system_errors":               9,
		"smb_server_work_item_shortages":         10,
		"smb_server_blocking_requests_rejected":  12,
		"smb_server_paged_pool_failures":         13,
		"smb_server_nonpaged_pool_failures":      14,
		"smb_share_open_files" + shareC:          15,
		"smb_share_tree_connects" + shareC:       16,
		"smb_share_read_requests" + shareC:       394,
		"smb_share_write_requests" + shareC:      3072,
		"smb_share_metadata_requests" + shareC:   366,
		"smb_share_files_opened" + shareC:        57,
		"smb_share_received_bytes" + shareC:      3221619890,
		"smb_share_sent_bytes" + shareC:          332094,
		"smb_share_open_files" + shareIPC:        0,
		"smb_share_tree_connects" + shareIPC:     2,
		"smb_share_read_requests" + shareIPC:     0,
		"smb_share_write_requests" + shareIPC:    0,
		"smb_share_metadata_requests" + shareIPC: 13,
		"smb_share_files_opened" + shareIPC:      0,
		"smb_share_received_bytes" + shareIPC:    1494,
		"smb_share_sent_bytes" + shareIPC:        1392,
	} {
		metrics[metric] = value
	}
	return metrics
}

// withTimeServiceCounters adds the metrics of timeServiceRow to a collection's
// metrics.
func withTimeServiceCounters(metrics map[string]metrix.SampleValue) map[string]metrix.SampleValue {
	metrics["time_service_offset_microseconds"] = 48271
	metrics["time_service_ntp_roundtrip_delay_microseconds"] = 56702
	metrics["time_service_ntp_sources"] = 2
	return metrics
}

// withTerminalServicesCounters adds the metrics of terminalServicesRow to a
// collection's metrics.
func withTerminalServicesCounters(metrics map[string]metrix.SampleValue) map[string]metrix.SampleValue {
	metrics["terminal_services_active_sessions"] = 4
	metrics["terminal_services_inactive_sessions"] = 7
	return metrics
}

func TestCollector_Collect(t *testing.T) {
	c := configuredCollector()
	sessions := []*fakeSession{
		{results: validQueryResults()},
		{results: validQueryResults()},
		{results: validQueryResults()},
	}
	// These source readings distinguish absent properties, malformed numbers,
	// valid zero, and entities missing from a successful table response.
	sessions[1].results[queryCPU] = queryResult{
		err: errors.New("fixture-secret"),
	}
	sessions[1].results[queryMemory] = fixtureRows(map[string]any{"FreePhysicalMemory": uint64(0)})
	// WinRM text, a malformed value, more pages than faults and a valid zero.
	sessions[1].results[queryMemoryCounters] = fixtureRows(map[string]any{
		"AvailableBytes":   "6596587520",
		"CommittedBytes":   "malformed",
		"PageFaultsPersec": "100",
		"PagesPersec":      "120",
		"PoolPagedAllocs":  uint32(0),
	})
	sessions[1].results[queryPagingFiles] = queryResult{
		err: errors.New("invalid class"),
	}
	sessions[1].results[queryNUMANodes] = fixtureRows(map[string]any{
		"Name":                      "0",
		"FreeAndZeroPageListMBytes": "malformed",
		"StandbyListMBytes":         "0",
	})
	// WinRM text, a 32-bit counter that wrapped, a valid zero and no uptime.
	sessions[1].results[querySystem] = fixtureRows(map[string]any{
		"Processes":             "70",
		"Threads":               "malformed",
		"ContextSwitchesPersec": "200",
		"ProcessorQueueLength":  "0",
	})
	// WinRM text, a valid zero and a missing counter.
	sessions[1].results[queryTerminalServices] = fixtureRows(map[string]any{"ActiveSessions": "0"})
	// WinRM text, a valid zero, a malformed value and a missing counter.
	sessions[1].results[queryTimeService] = fixtureRows(map[string]any{
		"ComputedTimeOffset":       "0",
		"NTPClientTimeSourceCount": "malformed",
	})
	sessions[1].results[queryNetworkInterfaces] = fixtureRows(
		map[string]any{"Name": "Ethernet", "BytesReceivedPersec": "250", "BytesSentPersec": "malformed"},
		map[string]any{"Name": "_Total", "BytesReceivedPersec": uint32(30)},
		map[string]any{"BytesSentPersec": uint64(20)},
	)
	// Ethernet#1 is missing from this poll's interfaces, so its adapter is virtual.
	sessions[1].results[queryNetworkAdapters] = fixtureRows(
		map[string]any{"Name": "Ethernet", "BytesReceivedPersec": "250", "BytesSentPersec": "malformed"},
		map[string]any{"Name": "Ethernet#1", "BytesReceivedPersec": uint64(0), "BytesSentPersec": "80"},
	)
	// Without the IPv6 counters there are no sums for both versions; a reply
	// that is not one row leaves the UDPv4 charts without values.
	sessions[1].results[queryTCPv4] = fixtureRows(map[string]any{
		"SegmentsReceivedPersec": "1130900",
		"SegmentsSentPersec":     "malformed",
		"ConnectionsEstablished": "0",
	})
	sessions[1].results[queryTCPv6] = queryResult{
		err: errors.New("invalid class"),
	}
	sessions[1].results[queryUDPv4] = fixtureRows(
		map[string]any{"DatagramsReceivedPersec": uint32(1)},
		map[string]any{"DatagramsReceivedPersec": uint32(2)},
	)
	// Each processor's share of the time all its modes accumulated since the
	// first sample; WinRM reports the numbers as text.
	sessions[2].results[queryCPU] = fixtureRows(
		processorRow[uint64]("_Total", 20, 300, 150, 15, 1680),
		processorRow("0,1", "10", "0", "40", "10", "940"),
		processorRow[uint64]("0,0", 0, 600, 0, 0, 1400),
		// A counter that went back leaves the processor without a value.
		processorRow[uint64]("1,0", 5, 5, 5, 5, 4),
	)
	sessions[1].results[queryDisk] = fixtureRows(
		map[string]any{
			"DeviceID":           "C:",
			"Size":               uint64(300),
			"FreeSpace":          uint64(300),
			"FileSystem":         "NTFS",
			"VolumeSerialNumber": "BEF3E296",
		},
		map[string]any{"DeviceID": "D:", "Size": uint64(500)},
	)
	sessions[1].results[queryPhysicalDisks] = queryResult{
		err: errors.New("invalid class"),
	}
	// WinRM text, a malformed value and missing counters; a share without a
	// usable value and an unnamed instance are left out.
	sessions[1].results[querySMBServer] = fixtureRows(map[string]any{
		"BytesReceivedPersec": "3288900000",
		"ServerSessions":      "0",
		"ErrorsLogon":         "malformed",
	})
	sessions[1].results[querySMBShares] = fixtureRows(
		map[string]any{"Name": `\\*\C$`, "CurrentOpenFileCount": "0", "ReadRequestsPersec": "malformed",
			"SentBytesPersec": "332500"},
		map[string]any{"Name": `\\*\ADMIN$`, "TreeConnectCount": "malformed"},
		map[string]any{"TreeConnectCount": uint64(1)},
		map[string]any{"Name": "_Total", "TreeConnectCount": uint64(1)},
	)

	next := 0
	c.newSession = func(ctx context.Context) (querySession, error) {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		assert.Positive(t, time.Until(deadline))
		assert.LessOrEqual(t, time.Until(deadline), 15*time.Second)
		require.Less(t, next, len(sessions))
		session := sessions[next]
		next++
		return session, nil
	}
	require.NoError(t, c.Init(t.Context()))

	// No CPU value yet: an interval needs a previous sample.
	first, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	const (
		ethernet  = `{device="Ethernet",interface_type="real"}`
		ethernet1 = `{device="Ethernet#1",interface_type="real"}`
		member    = `{device="Team Member",interface_type="virtual"}`
		driveC    = `{drive_type="fixed",filesystem="NTFS",mount_point="C:",rw_mode="rw",serial_number="0xBEF3E296"}`
		driveD    = `{drive_type="fixed",filesystem="unknown",mount_point="D:",rw_mode="rw",serial_number="0xABCD"}`
	)
	assert.Equal(
		t,
		withTerminalServicesCounters(withTimeServiceCounters(withSMBCounters(
			withProtocolCounters(withDiskCounters(withMemoryCounters(withAnsweredPing(map[string]metrix.SampleValue{
				"memory_used_bytes":                  6 * 1024 * 1024 * 1024,
				"memory_free_bytes":                  2 * 1024 * 1024 * 1024,
				"memory_swap_used_bytes":             3 * 1024 * 1024 * 1024,
				"memory_swap_free_bytes":             9 * 1024 * 1024 * 1024,
				"system_processes":                   69,
				"system_threads":                     951,
				"system_context_switches":            4294967000,
				"system_processor_queue_length":      3,
				"system_uptime_milliseconds":         86401234,
				"system_clock_offset_microseconds":   1500000,
				"network_received_bytes" + ethernet:  190,
				"network_received_bytes" + ethernet1: 0,
				"network_sent_bytes" + ethernet:      30,
				"network_sent_bytes" + ethernet1:     70,
				"network_received_bytes" + member:    400,
				"network_sent_bytes" + member:        5,
				"network_total_received_bytes":       190,
				"network_total_sent_bytes":           100,
				"disk_used_bytes" + driveC:           80000000000,
				"disk_avail_bytes" + driveC:          420000000000,
				"disk_used_bytes" + driveD:           4294967296,
				"disk_avail_bytes" + driveD:          0,
			})))),
		))),
		first,
	)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	second, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, withAnsweredPing(map[string]metrix.SampleValue{
		"memory_free_bytes":                     0,
		"memory_available_bytes":                6596587520,
		"memory_page_faults_minor":              0,
		"memory_page_faults_major":              120,
		"memory_pool_paged_allocations":         0,
		`numa_node_standby_mebibytes{node="0"}`: 0,
		"system_processes":                      70,
		"system_context_switches":               200,
		"system_processor_queue_length":         0,
		"time_service_offset_microseconds":      0,
		"network_received_bytes" + ethernet:     250,
		"network_total_received_bytes":          250,
		`network_received_bytes{device="Ethernet#1",interface_type="virtual"}`: 0,
		`network_sent_bytes{device="Ethernet#1",interface_type="virtual"}`:     80,
		"ipv4_tcp_segments_received":                                           1130900,
		"ipv6_udp_datagrams_received":                                          1745,
		"ipv6_udp_datagrams_sent":                                              1411,
		"ipv6_udp_receive_errors":                                              0,
		"ipv6_udp_no_port_datagrams":                                           822,
		"disk_used_bytes" + driveC:                                             0,
		"disk_avail_bytes" + driveC:                                            300,
		"smb_server_received_bytes":                                            3288900000,
		"smb_server_sessions":                                                  0,
		"smb_share_open_files" + shareC:                                        0,
		"smb_share_sent_bytes" + shareC:                                        332500,
		"terminal_services_active_sessions":                                    0,
	}), second)

	// The failed CPU query keeps the first sample, so the shares span both
	// intervals. The failed physical disk query leaves the disks without a
	// previous sample, so they have no interval values yet.
	recovered, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	for metric, value := range map[string]metrix.SampleValue{
		"cpu_total_irq_percent":               1,
		"cpu_total_user_percent":              20,
		"cpu_total_system_percent":            10,
		"cpu_total_dpc_percent":               1,
		"cpu_total_idle_percent":              68,
		`cpu_core_irq_percent{cpu="cpu0"}`:    0,
		`cpu_core_user_percent{cpu="cpu0"}`:   50,
		`cpu_core_system_percent{cpu="cpu0"}`: 0,
		`cpu_core_dpc_percent{cpu="cpu0"}`:    0,
		`cpu_core_idle_percent{cpu="cpu0"}`:   50,
		`cpu_core_irq_percent{cpu="cpu1"}`:    1,
		`cpu_core_user_percent{cpu="cpu1"}`:   0,
		`cpu_core_system_percent{cpu="cpu1"}`: 4,
		`cpu_core_dpc_percent{cpu="cpu1"}`:    1,
		`cpu_core_idle_percent{cpu="cpu1"}`:   94,
	} {
		first[metric] = value
	}
	assert.Equal(t, first, recovered)

	// The disks' model and device ID are read once, when they first appear.
	for i, session := range sessions {
		want := []string{
			queryCPU,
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
			querySMBServer,
			querySMBShares,
		}
		if i == 0 {
			want = append(want, queryDiskDrives)
		}
		assert.Equal(t, want, metricQueries(session.queries))
		assert.Equal(t, 1, session.closed)
	}
	c.Cleanup(t.Context())
}

func TestCollector_CheckFailure(t *testing.T) {
	const secret = "permission denied: fixture-account fixture-secret"
	for name, tc := range map[string]struct {
		openErr   error
		queryErr  error
		wantError string
	}{
		"session rejected": {
			openErr: errors.New(secret), wantError: "failed to open WMI session",
		},
		"queries rejected": {
			queryErr: errors.New(secret), wantError: "CPU WMI query failed",
		},
		"no usable samples": {
			wantError: "CPU WMI query returned no usable observations",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := configuredCollector()
			// Every metric query answers without a usable sample: no rows from a
			// single-instance counter set, and named instances without values.
			results := map[string]queryResult{
				queryCPU:               {},
				queryMemory:            {},
				queryMemoryCounters:    {},
				queryPagingFiles:       fixtureRows(map[string]any{"Name": `\??\C:\pagefile.sys`}),
				queryNUMANodes:         fixtureRows(map[string]any{"Name": "0"}),
				querySystem:            {},
				queryTerminalServices:  {},
				queryTimeService:       {},
				queryNetworkInterfaces: fixtureRows(map[string]any{"Name": "Ethernet"}),
				queryTCPv4:             {},
				queryTCPv6:             {},
				queryUDPv4:             {},
				queryUDPv6:             {},
				queryDisk:              fixtureRows(map[string]any{"DeviceID": "C:"}),
				queryPhysicalDisks:     fixtureRows(map[string]any{"Name": "0 C:"}),
				querySMBServer:         {},
				querySMBShares:         fixtureRows(map[string]any{"Name": `\\*\C$`}),
			}
			for query, result := range results {
				if tc.queryErr != nil {
					result = queryResult{
						err: tc.queryErr,
					}
				}
				results[query] = result
			}
			results[querySystemUUID] = systemUUIDResult()
			session := &fakeSession{
				results: results,
			}
			c.newSession = func(_ context.Context) (querySession, error) {
				if tc.openErr != nil {
					return nil, tc.openErr
				}
				return session, nil
			}
			require.NoError(t, c.Init(t.Context()))
			err := c.Check(t.Context())
			require.ErrorContains(t, err, tc.wantError)
			assert.NotContains(t, err.Error(), "fixture-")
			if tc.openErr == nil {
				assert.Equal(t, 1, session.closed)
			}
		})
	}
}

type cancellableSession struct {
	t       *testing.T
	ctx     context.Context
	cancel  context.CancelFunc
	queries []string
	closed  bool
}

func (f *cancellableSession) Query(ctx context.Context, wql string) ([]map[string]any, error) {
	f.queries = append(f.queries, wql)
	assert.Same(f.t, f.ctx, ctx)
	if wql == querySystemUUID || wql == queryCPU {
		return validQueryResults()[wql].rows, nil
	}
	f.cancel()
	return nil, ctx.Err()
}

func (f *cancellableSession) Close() { f.closed = true }

func TestCollector_CancelDiscardsPartialCycle(t *testing.T) {
	c := configuredCollector()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	session := &cancellableSession{
		t:      t,
		cancel: cancel,
	}
	c.newSession = func(ctx context.Context) (querySession, error) {
		session.ctx = ctx
		return session, nil
	}

	require.NoError(t, c.Init(ctx))
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()

	assert.Equal(t, []string{querySystemUUID, queryCPU, queryMemory}, session.queries)
	assert.True(t, session.closed)
}

// WinRM connects and logs in with the first query: the identity query for a
// generated node, the first metric query for a configured one.
func TestCollector_SessionFailureStopsThePoll(t *testing.T) {
	for name, tc := range map[string]struct {
		vnode      string
		firstQuery string
	}{
		"generated vnode":  {firstQuery: querySystemUUID},
		"configured vnode": {vnode: "manual", firstQuery: queryCPU},
	} {
		t.Run(name, func(t *testing.T) {
			c := configuredCollector()
			c.Transport = transportWinRM
			c.Vnode = tc.vnode
			session := &fakeSession{
				results: validQueryResults(),
			}
			session.results[tc.firstQuery] = queryResult{
				err: sessionFailure{errors.New("fixture-secret rejected")},
			}
			c.newSession = func(context.Context) (querySession, error) { return session, nil }
			require.NoError(t, c.Init(t.Context()))

			err := c.Check(t.Context())
			require.EqualError(t, err, "failed to open WMI session")
			assert.Equal(t, []string{tc.firstQuery}, session.queries)
			assert.Equal(t, 1, session.closed)
		})
	}
}

func TestCollector_TimeoutNamesTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := configuredCollector()
		session := &stalledSession{}
		c.newSession = func(context.Context) (querySession, error) { return session, nil }
		require.NoError(t, c.Init(t.Context()))

		err := c.Check(t.Context())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.EqualError(t, err, "WMI collection did not finish within the timeout of 15s")
		assert.Equal(t, []string{querySystemUUID}, session.queries)
	})
}

func TestCollector_SessionLostMidPoll(t *testing.T) {
	lost := queryResult{
		err: sessionFailure{errors.New("connection reset")},
	}
	for name, tc := range map[string]struct {
		results     map[string]queryResult
		wantErr     string
		wantMetrics map[string]metrix.SampleValue
	}{
		"after a successful group, keep its samples and skip the inventory": {
			results: map[string]queryResult{
				querySystemUUID:        systemUUIDResult(),
				queryCPU:               validQueryResults()[queryCPU],
				queryMemory:            validQueryResults()[queryMemory],
				queryMemoryCounters:    lost,
				queryPagingFiles:       lost,
				queryNUMANodes:         lost,
				querySystem:            lost,
				queryTerminalServices:  lost,
				queryTimeService:       lost,
				queryNetworkInterfaces: lost,
				queryTCPv4:             lost,
				queryTCPv6:             lost,
				queryUDPv4:             lost,
				queryUDPv6:             lost,
				queryDisk:              lost,
				queryPhysicalDisks:     lost,
				querySMBServer:         lost,
				querySMBShares:         lost,
			},
			wantMetrics: withAnsweredPing(map[string]metrix.SampleValue{
				"memory_used_bytes":      6 * 1024 * 1024 * 1024,
				"memory_free_bytes":      2 * 1024 * 1024 * 1024,
				"memory_swap_used_bytes": 3 * 1024 * 1024 * 1024,
				"memory_swap_free_bytes": 9 * 1024 * 1024 * 1024,
			}),
		},
		"after a refused query, report the query failures": {
			results: map[string]queryResult{
				querySystemUUID:        systemUUIDResult(),
				queryCPU:               {err: errors.New("WS-Management fault")},
				queryMemory:            lost,
				queryMemoryCounters:    lost,
				queryPagingFiles:       lost,
				queryNUMANodes:         lost,
				querySystem:            lost,
				queryTerminalServices:  lost,
				queryTimeService:       lost,
				queryNetworkInterfaces: lost,
				queryTCPv4:             lost,
				queryTCPv6:             lost,
				queryUDPv4:             lost,
				queryUDPv6:             lost,
				queryDisk:              lost,
				queryPhysicalDisks:     lost,
				querySMBServer:         lost,
				querySMBShares:         lost,
			},
			wantErr: "no WMI query group succeeded",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := configuredCollector()
			session := &fakeSession{
				results: tc.results,
			}
			c.newSession = func(context.Context) (querySession, error) { return session, nil }
			require.NoError(t, c.Init(t.Context()))

			metrics, err := collecttest.CollectScalarSeries(c)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.wantMetrics, metrics)
			}
			// A lost interface query leaves no interface list, so the adapter query is skipped.
			assert.Equal(
				t,
				[]string{
					querySystemUUID,
					queryCPU,
					queryMemory,
					queryMemoryCounters,
					queryPagingFiles,
					queryNUMANodes,
					querySystem,
					queryTerminalServices,
					queryTimeService,
					queryNetworkInterfaces,
					queryTCPv4,
					queryTCPv6,
					queryUDPv4,
					queryUDPv6,
					queryDisk,
					queryPhysicalDisks,
					querySMBServer,
					querySMBShares,
				},
				session.queries,
			)
		})
	}
}

func TestCollector_DCOMAuthenticator(t *testing.T) {
	ntlm := configuredCollector()
	require.NoError(t, ntlm.Init(t.Context()))
	assert.Equal(t, wmiquery.NewNTLMAuth("fixture-account", "fixture-secret"), ntlm.dcomAuth)

	krb := configuredCollector()
	kerberos("monitor@example.com")(krb)
	require.NoError(t, krb.Init(t.Context()))
	assert.IsType(t, &wmiquery.KerberosAuth{}, krb.dcomAuth)
	krb.Cleanup(t.Context())
}

// TestCollector_FailedGroupWarnsOnceAnHour checks that a group the host keeps
// failing is still queried in every collection, while its warning repeats at
// most once an hour.
func TestCollector_FailedGroupWarnsOnceAnHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		c := configuredCollector()
		c.Logger = logger.NewWithWriter(&logs)
		results := validQueryResults()
		results[queryTimeService] = queryResult{
			err: errors.New("fixture failure"),
		}
		session := &fakeSession{
			results: results,
		}
		c.newSession = func(context.Context) (querySession, error) { return session, nil }
		require.NoError(t, c.Init(t.Context()))
		require.NoError(t, c.Check(t.Context()))

		warnings := func() int { return strings.Count(logs.String(), "time service WMI query failed") }
		// The startup check and a collection every 30 seconds for 59 minutes.
		for range 118 {
			time.Sleep(30 * time.Second)
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
		}
		assert.Equal(t, 1, warnings())
		time.Sleep(2 * time.Minute)
		_, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Equal(t, 2, warnings())
		var timeServiceQueries int
		for _, query := range session.queries {
			if query == queryTimeService {
				timeServiceQueries++
			}
		}
		assert.Equal(t, 1+118+1, timeServiceQueries)
	})
}

// missingClassFailure is the error the query transports report for a class the host
// does not have.
type missingClassFailure struct{ error }

func (missingClassFailure) MissingClass() bool { return true }

// TestCollector_PausesMissingClass checks that a metric group whose WMI class
// the host does not have is queried once an hour and logged once per check,
// and is queried in every collection again once the class answers.
func TestCollector_PausesMissingClass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		c := configuredCollector()
		c.Logger = logger.NewWithWriter(&logs)
		results := validQueryResults()
		results[queryTimeService] = queryResult{
			err: missingClassFailure{errors.New("fixture missing class")},
		}
		session := &fakeSession{
			results: results,
		}
		c.newSession = func(context.Context) (querySession, error) { return session, nil }
		require.NoError(t, c.Init(t.Context()))
		require.NoError(t, c.Check(t.Context()))

		timeServiceQueries := func() int {
			var n int
			for _, query := range session.queries {
				if query == queryTimeService {
					n++
				}
			}
			return n
		}
		warnings := func() int { return strings.Count(logs.String(), "time service WMI query failed") }
		collect := func(collections int) {
			t.Helper()
			for range collections {
				time.Sleep(30 * time.Second)
				_, err := collecttest.CollectScalarSeries(c)
				require.NoError(t, err)
			}
		}

		collect(119)
		assert.Equal(t, 1, timeServiceQueries(), "paused for the hour after the startup check")
		assert.Equal(t, 1, warnings())
		collect(1)
		assert.Equal(t, 2, timeServiceQueries(), "checked again after an hour")
		assert.Equal(t, 2, warnings())

		results[queryTimeService] = fixtureRows(timeServiceRow())
		collect(119)
		assert.Equal(t, 2, timeServiceQueries())
		collect(3)
		assert.Equal(t, 5, timeServiceQueries(), "queried in every collection once the class answers")
		assert.Equal(t, 2, warnings())
	})
}

// TestCollector_NoPauseWithoutSuccess checks that a poll in which no group
// succeeded pauses nothing: the host is queried in full again.
func TestCollector_NoPauseWithoutSuccess(t *testing.T) {
	results := validQueryResults()
	for query := range results {
		results[query] = queryResult{
			err: errors.New("fixture failure"),
		}
	}
	results[querySystemUUID] = systemUUIDResult()
	results[queryTimeService] = queryResult{
		err: missingClassFailure{errors.New("fixture missing class")},
	}
	session := &fakeSession{
		results: results,
	}
	c := configuredCollector()
	c.newSession = func(context.Context) (querySession, error) { return session, nil }
	require.NoError(t, c.Init(t.Context()))

	for range 2 {
		require.ErrorContains(t, c.Check(t.Context()), "no WMI query group succeeded")
	}
	assert.Equal(t, 2, strings.Count(strings.Join(session.queries, "\n"), queryTimeService))
}

// TestCollector_PausedGroupFailingOtherwise checks that a paused group whose
// re-check fails for another reason is queried in every collection again, its
// warning limited as for any other failure.
func TestCollector_PausedGroupFailingOtherwise(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		c := configuredCollector()
		c.Logger = logger.NewWithWriter(&logs)
		results := validQueryResults()
		results[queryTimeService] = queryResult{
			err: missingClassFailure{errors.New("fixture missing class")},
		}
		session := &fakeSession{
			results: results,
		}
		c.newSession = func(context.Context) (querySession, error) { return session, nil }
		require.NoError(t, c.Init(t.Context()))
		require.NoError(t, c.Check(t.Context()))

		results[queryTimeService] = queryResult{
			err: errors.New("fixture failure"),
		}
		time.Sleep(missingClassPause)
		for range 3 {
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			time.Sleep(30 * time.Second)
		}
		assert.Equal(t, 1+3, strings.Count(strings.Join(session.queries, "\n"), queryTimeService))
		assert.Equal(t, 2, strings.Count(logs.String(), "time service WMI query failed"))
	})
}
