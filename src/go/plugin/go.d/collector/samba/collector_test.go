// SPDX-License-Identifier: GPL-3.0-or-later

package samba

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON := readFile(t, "testdata/config.json")
	configYAML := readFile(t, "testdata/config.yaml")
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	c.Timeout = confopt.Duration(1500 * time.Millisecond)
	require.NoError(t, c.Init(t.Context()))
	assert.Equal(t, &smbStatusExec{timeout: 1500 * time.Millisecond}, c.exec)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_ChartCoverage(t *testing.T) {
	c := New()
	c.exec = &mockSmbStatusBinary{data: readFile(t, "testdata/smbstatus-profile.txt")}
	require.NoError(t, c.Check(t.Context()))
	assert.Empty(t, c.MetricStore().Read().HostScopes())

	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	// Selected counters from smbstatus -P on Samba 4.22.11 after a four-byte read.
	c := New()
	c.exec = &mockSmbStatusBinary{data: []byte(`
syscall_asys_pread_count: 1
syscall_asys_pread_bytes: 4
syscall_get_alloc_size_count: 7
smb2_read_count: 1
smb2_read_inbytes: 113
smb2_read_outbytes: 84
smb2_write_count: 0
smb2_write_inbytes: 0
smb2_write_outbytes: 0
`)}
	got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		`syscall_count{measure_field="count",syscall="asys_pread"}`:     1,
		`syscall_io_bytes{measure_field="bytes",syscall="asys_pread"}`:  4,
		`syscall_count{measure_field="count",syscall="get_alloc_size"}`: 7,
		`smb2_count{measure_field="count",smb2call="read"}`:             1,
		`smb2_inbytes{measure_field="inbytes",smb2call="read"}`:         113,
		`smb2_outbytes{measure_field="outbytes",smb2call="read"}`:       84,
		`smb2_count{measure_field="count",smb2call="write"}`:            0,
		`smb2_inbytes{measure_field="inbytes",smb2call="write"}`:        0,
		`smb2_outbytes{measure_field="outbytes",smb2call="write"}`:      0,
	}, got)
}

func TestCollector_ProfileDiscovery(t *testing.T) {
	cli := &mockSmbStatusBinary{data: []byte(`
syscall_open_count: 10
syscall_open_count: 11
syscall_pread_bytes: 12
smb2_read_count: 13
smb2_write_inbytes: 14
`)}
	c := New()
	c.exec = cli
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// A count admits both byte directions for an SMB2 call. New operations and syscall fields
	// are ignored. Missing or invalid readings remain gaps, even on the first scheduled poll.
	cli.data = []byte(`
syscall_open_count: 15
syscall_open_count: 0
syscall_open_count: invalid
syscall_pread_count: 16
smb2_write_count: 17
smb2_read_inbytes: 18
smb2_read_outbytes: invalid
`)
	// Poll beyond both the chart expiry and the store retention defaults.
	for i := range 12 {
		plan := collecttest.CollectPlan(t, c, engine)
		values, gaps := profileUpdates(t, plan, i == 0)
		assert.ElementsMatch(t, []int64{0, 18}, values)
		assert.Equal(t, 3, gaps, "pread bytes, read count and read outbytes")
	}

	cli.data = []byte(`
smb2_read_outbytes: 5
smb2_read_inbytes: 4
smb2_read_count: 3
syscall_pread_bytes: 2
syscall_open_count: 1
`)
	values, gaps := profileUpdates(t, collecttest.CollectPlan(t, c, engine), false)
	assert.Zero(t, gaps)
	assert.ElementsMatch(t, []int64{1, 2, 3, 4, 5}, values)
}

func profileUpdates(t *testing.T, plan chartengine.Plan, first bool) (values []int64, gaps int) {
	t.Helper()
	for _, action := range plan.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		if !ok {
			require.Truef(t, first, "unexpected chart change after discovery: %T", action)
			continue
		}
		for _, v := range update.Values {
			if v.IsEmpty {
				gaps++
			} else {
				values = append(values, v.Int64)
			}
		}
	}
	return values, gaps
}

func TestCollector_MalformedProfileDiagnostics(t *testing.T) {
	logger.Level.Set(slog.LevelDebug)
	t.Cleanup(func() { logger.Level.Set(slog.LevelInfo) })

	tests := map[string]string{
		"missing separator": "syscall_private_count",
		"invalid integer":   "smb2_read_count: private",
	}
	for name, row := range tests {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			c := New()
			c.Logger = logger.NewWithWriter(&logs)
			c.exec = &mockSmbStatusBinary{data: []byte("syscall_open_count: 7\n" + row)}
			for range 2 {
				c.ResetAllOnce()
				got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
				require.NoError(t, err)
				assert.Equal(t, map[string]float64{`syscall_count{measure_field="count",syscall="open"}`: 7}, got)
			}
			assert.Equal(t, 1, strings.Count(logs.String(), "\n"))
			assert.NotContains(t, logs.String(), "private")
		})
	}
}

func TestCollector_ProfileFailure(t *testing.T) {
	tests := map[string]struct {
		data string
		err  error
	}{
		"command failure":      {err: errors.New("command failed")},
		"empty response":       {},
		"unexpected response":  {data: "No profiling data available"},
		"unrelated statistics": {data: "connect_count: 1\nsyscall_open_time: 2\nsmb2_read_idle: 3"},
		"malformed statistics": {data: "syscall_open_count\nsmb2_read_count: bad\nsyscall_close_count: 9223372036854775808"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			cli := &mockSmbStatusBinary{data: []byte(test.data), err: test.err}
			c.exec = cli
			require.Error(t, c.Check(t.Context()))

			c.exec = &mockSmbStatusBinary{data: []byte("syscall_open_count: 7")}
			managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
			require.True(t, ok)
			cycle := managed.CycleController()
			cycle.BeginCycle()
			require.NoError(t, c.Collect(t.Context()))
			require.NoError(t, cycle.CommitCycleSuccess())

			c.exec = cli
			cycle.BeginCycle()
			err := c.Collect(t.Context())
			require.Error(t, err)
			cycle.AbortCycle()
			if test.err != nil {
				assert.ErrorIs(t, err, test.err)
			}
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.EqualValues(t, 1, meta.LastSuccessSeq)

			cli.err = nil
			cli.data = []byte("syscall_open_count: 9")
			got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
			require.NoError(t, err)
			assert.Equal(t, map[string]float64{
				`syscall_count{measure_field="count",syscall="open"}`: 9,
			}, got)
		})
	}
}

func TestCollector_ContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	c := New()
	c.exec = &mockSmbStatusBinary{data: []byte("syscall_open_count: 5"), onRun: cancel}
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.Empty(t, c.MetricStore().Read().HostScopes())
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

type mockSmbStatusBinary struct {
	data  []byte
	err   error
	onRun func()
}

func (m *mockSmbStatusBinary) profile() ([]byte, error) {
	if m.onRun != nil {
		m.onRun()
	}
	return m.data, m.err
}
