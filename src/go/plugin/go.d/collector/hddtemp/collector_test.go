// SPDX-License-Identifier: GPL-3.0-or-later

package hddtemp

import (
	"context"
	"errors"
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
	assert.Equal(t, &hddtempClient{
		address: c.Address,
		timeout: c.Timeout.Duration(),
	}, c.conn)

	c = New()
	c.Address = ""
	assert.Error(t, c.Init(t.Context()))
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())

	c = New()
	c.conn = &mockHddTempConn{
		message: "|/dev/sda|A|30|C|",
	}
	require.NoError(t, c.Check(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())

	c = New()
	c.conn = &mockHddTempConn{
		message: "|/dev/sda|A|30|C|",
	}
	require.NoError(t, collectCycle(t.Context(), c))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	for name, conn := range map[string]mockHddTempConn{
		"query failed":           {err: errors.New("connection failed")},
		"empty response":         {},
		"unexpected response":    {message: "unexpected"},
		"incomplete second disk": {message: "|/dev/sda|A|10|C||/dev/sdb|B|"},
		"no disk id":             {message: "|sda|A|10|C||/dev/|B|NA|*|"},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.conn = &conn
			require.Error(t, c.Check(t.Context()))
			require.Error(t, collectCycle(t.Context(), c))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_CollectRecoversAfterError(t *testing.T) {
	conn := &mockHddTempConn{
		message: "|/dev/sda|A|30|C|",
	}
	c := New()
	c.conn = conn
	require.NoError(t, collectCycle(t.Context(), c))
	before := c.MetricStore().Read().CollectMeta().LastSuccessSeq
	conn.err = errors.New("connection failed")
	require.ErrorIs(t, collectCycle(t.Context(), c), conn.err)
	assert.Equal(t, before, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	conn.err = nil
	conn.message = "|/dev/sda|A|41|C|"
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, before+1, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	temp, ok := c.MetricStore().Read().MeasureSet("disk_temperature", metrix.Labels{
		"disk_id": "sda",
		"model":   "A",
	})
	require.True(t, ok)
	assert.Equal(t, []float64{41}, temp.Values)
}

func TestCollector_CanceledQuery(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := &mockHddTempConn{
		message: "|/dev/sda|A|30|C|",
		onQuery: cancel,
	}
	c := New()
	c.conn = conn
	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.Equal(t, 1, conn.queries)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

func TestCollector_Collect(t *testing.T) {
	for name, tc := range map[string]struct {
		message    string
		wantStatus map[string]string
		wantTemp   map[string]float64
	}{
		"Celsius and Fahrenheit": {
			message:    string(readFile(t, "testdata/hddtemp-all-ok.txt")),
			wantStatus: map[string]string{"sda": "ok", "sdb": "ok", "sdc": "ok", "sdd": "ok"},
			wantTemp:   map[string]float64{"sda": 50, "sdb": 49, "sdc": 27, "sdd": 29},
		},
		"all disks asleep": {
			message: string(readFile(t, "testdata/hddtemp-all-sleep.txt")),
			wantStatus: map[string]string{
				"ata-HUP722020APA330_BFJ0WS3F":            "slp",
				"ata-HUP722020APA330_BFGWU7WF":            "slp",
				"ata-WDC_WD10EARS-00Y5B1_WD-WCAV5R693922": "slp",
			},
			wantTemp: map[string]float64{},
		},
		"all status codes and unknown token": {
			message:    "|/dev/a|A|ERR|*||/dev/b|B|NA|*||/dev/c|C|UNK|*||/dev/d|D|NOS|*||/dev/e|E|SLP|*||/dev/f|F|bad|C|",
			wantStatus: map[string]string{"a": "err", "b": "na", "c": "unk", "d": "nos", "e": "slp", "f": "unk"},
			wantTemp:   map[string]float64{},
		},
		"skip invalid paths and truncate Fahrenheit towards zero": {
			message:    "|a|A|33|C||/dev/b|B|35|F||/dev/|C|42|C|| /dev/d | D | 29 | F ||/dev/e|E|0|C|",
			wantStatus: map[string]string{"b": "ok", "d": "ok", "e": "ok"},
			wantTemp:   map[string]float64{"b": 1, "d": -1, "e": 0},
		},
		"repeated id keeps last status and last numeric temperature": {
			message:    "|/dev/a|A|25|C||/dev/a|A|32|C||/dev/a|A|SLP|*|",
			wantStatus: map[string]string{"a": "slp"},
			wantTemp:   map[string]float64{"a": 32},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			conn := &mockHddTempConn{
				message: tc.message,
			}
			c.conn = conn
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			require.NoError(t, collectCycle(t.Context(), c))
			assert.Equal(t, 2, conn.queries)
			status := make(map[string]string)
			temps := make(map[string]float64)
			reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
			reader.ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
				id, ok := labels.Get("disk_id")
				require.True(t, ok)
				if name == "disk_temperature_celsius" {
					temps[id] = value
					return
				}
				field, ok := labels.Get(metrix.MeasureSetFieldLabel)
				require.True(t, ok)
				if value != 0 {
					require.Equal(t, 1.0, value)
					require.NotContains(t, status, id, "multiple active sensor states")
					status[id] = field
				}
			})
			assert.Equal(t, tc.wantStatus, status)
			assert.Equal(t, tc.wantTemp, temps)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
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

type mockHddTempConn struct {
	message string
	err     error
	onQuery func()
	queries int
}

func (m *mockHddTempConn) queryHddTemp() (string, error) {
	m.queries++
	if m.onQuery != nil {
		m.onQuery()
	}
	return m.message, m.err
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}
