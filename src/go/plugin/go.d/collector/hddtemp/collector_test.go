// SPDX-License-Identifier: GPL-3.0-or-later

package hddtemp

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		New(),
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(t.Context()))

	c = New()
	c.Address = ""
	assert.EqualError(t, c.Init(t.Context()), "config validation: address is not set")
}

func TestCollector_CollectFromDaemon(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			// Like the daemon, send the response at once, without a line break.
			_, _ = conn.Write([]byte("|/dev/sda|A|30|C|"))
			_ = conn.Close()
		}
	}()

	c := New()
	c.Address = listener.Addr().String()
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, map[string]diskValues{
		"sda": {status: "ok", temperature: new(30.0)},
	}, collectedDisks(t, c))
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	for name, tc := range map[string]struct {
		response string
		want     map[string]diskValues
	}{
		"temperatures": {
			response: string(readFile(t, "testdata/hddtemp-all-ok.txt")),
			want: map[string]diskValues{
				"sda": {status: "ok", temperature: new(50.0)}, // 122 F
				"sdb": {status: "ok", temperature: new(49.0)},
				"sdc": {status: "ok", temperature: new(27.0)},
				"sdd": {status: "ok", temperature: new(29.0)},
			},
		},
		"sleeping disks": {
			response: string(readFile(t, "testdata/hddtemp-all-sleep.txt")),
			want: map[string]diskValues{
				"ata-HUP722020APA330_BFJ0WS3F":            {status: "slp"},
				"ata-HUP722020APA330_BFGWU7WF":            {status: "slp"},
				"ata-WDC_WD10EARS-00Y5B1_WD-WCAV5R693922": {status: "slp"},
			},
		},
		"status codes": {
			response: "|/dev/a|A|ERR|*||/dev/b|B|NA|*||/dev/c|C|UNK|*||/dev/d|D|NOS|*||/dev/e|E|SLP|*|",
			want: map[string]diskValues{
				"a": {status: "err"},
				"b": {status: "na"},
				"c": {status: "unk"},
				"d": {status: "nos"},
				"e": {status: "slp"},
			},
		},
		"value that is neither a temperature nor a status code": {
			response: "|/dev/a|A|bad|C|",
			want: map[string]diskValues{
				"a": {status: "unk"},
			},
		},
		"Fahrenheit is truncated to whole degrees Celsius": {
			response: "|/dev/a|A|35|F||/dev/b|B|29|F|",
			want: map[string]diskValues{
				"a": {status: "ok", temperature: new(1.0)},
				"b": {status: "ok", temperature: new(-1.0)},
			},
		},
		"zero and blanks around fields": {
			response: "| /dev/a | A | 0 | C |",
			want: map[string]diskValues{
				"a": {status: "ok", temperature: new(0.0)},
			},
		},
		"disks without a name in their path are skipped": {
			response: "|sda|A|30|C||/dev/|B|30|C||/dev/c|C|30|C|",
			want: map[string]diskValues{
				"c": {status: "ok", temperature: new(30.0)},
			},
		},
		"a disk listed twice keeps its last status and last temperature": {
			response: "|/dev/a|A|25|C||/dev/a|A|32|C||/dev/a|A|SLP|*|",
			want: map[string]diskValues{
				"a": {status: "slp", temperature: new(32.0)},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(&fakeDaemon{
				response: tc.response,
			})

			require.NoError(t, c.Check(t.Context()))
			require.NoError(t, collectCycle(t.Context(), c))
			assert.Equal(t, tc.want, collectedDisks(t, c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		daemon  fakeDaemon
		wantErr string
	}{
		"connection fails": {
			daemon: fakeDaemon{
				err: errors.New("connection refused"),
			},
			wantErr: "read from the hddtemp daemon: connection refused",
		},
		"empty response": {
			wantErr: "the hddtemp daemon reports no disks",
		},
		"response of another service": {
			daemon: fakeDaemon{
				response: "220 ready",
			},
			wantErr: "invalid response from the hddtemp daemon",
		},
		"incomplete second disk": {
			daemon: fakeDaemon{
				response: "|/dev/sda|A|10|C||/dev/sdb|B|",
			},
			wantErr: "invalid response from the hddtemp daemon",
		},
		"no disk with a name in its path": {
			daemon: fakeDaemon{
				response: "|sda|A|10|C||/dev/|B|NA|*|",
			},
			wantErr: "the hddtemp daemon reports no disks with a device path",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(&tc.daemon)

			assert.EqualError(t, c.Check(t.Context()), tc.wantErr)
			assert.EqualError(t, collectCycle(t.Context(), c), tc.wantErr)
			assert.Empty(t, collectedDisks(t, c))
		})
	}
}

func TestCollector_CollectRecoversAfterFailure(t *testing.T) {
	daemon := &fakeDaemon{
		response: "|/dev/sda|A|30|C|",
	}
	c := newTestCollector(daemon)
	require.NoError(t, collectCycle(t.Context(), c))

	daemon.err = errors.New("connection refused")
	require.ErrorIs(t, collectCycle(t.Context(), c), daemon.err)

	daemon.err = nil
	daemon.response = "|/dev/sda|A|41|C|"
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, map[string]diskValues{
		"sda": {status: "ok", temperature: new(41.0)},
	}, collectedDisks(t, c))
}

func TestCollector_CollectStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	daemon := &fakeDaemon{
		response: "|/dev/sda|A|30|C|",
		onRead:   cancel,
	}
	c := newTestCollector(daemon)

	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
	assert.Equal(t, 1, daemon.reads)
	assert.Empty(t, c.disks, "a response that arrives after the cancellation is not used")

	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
	assert.Equal(t, 1, daemon.reads, "no connection with a canceled context")
}

func newTestCollector(daemon daemonClient) *Collector {
	c := New()
	c.daemon = daemon
	return c
}

type fakeDaemon struct {
	response string
	err      error

	onRead func()
	reads  int
}

func (f *fakeDaemon) readResponse() (string, error) {
	f.reads++
	if f.onRead != nil {
		f.onRead()
	}
	return f.response, f.err
}

func collectCycle(ctx context.Context, c *Collector) error {
	store, _ := metrix.AsCycleManagedStore(c.MetricStore())
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

type diskValues struct {
	status      string
	temperature *float64
}

// collectedDisks returns the values of the last successful collection by disk ID.
func collectedDisks(t *testing.T, c *Collector) map[string]diskValues {
	t.Helper()
	disks := make(map[string]diskValues)
	reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
	reader.ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		id, ok := labels.Get("disk_id")
		require.True(t, ok, name)
		field, ok := labels.Get(metrix.MeasureSetFieldLabel)
		require.True(t, ok, name)

		disk := disks[id]
		switch {
		case field == "celsius":
			disk.temperature = new(value)
		case value == 1:
			require.Empty(t, disk.status, "disk %s has more than one status", id)
			disk.status = field
		default:
			require.Zero(t, value, name)
		}
		disks[id] = disk
	})
	return disks
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}
