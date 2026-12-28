// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package nsd

import (
	"context"
	"errors"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataStats, _ = os.ReadFile("testdata/stats.txt")
	// NSD 4.12.0 after a few queries. It leaves out many of the types, opcodes, classes and response codes at zero.
	dataStats412, _ = os.ReadFile("testdata/v4.12/stats.txt")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,
		"dataStats":      dataStats,
		"dataStats412":   dataStats412,
	} {
		require.NotEmpty(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(), dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	c := New()

	require.NoError(t, c.Init(t.Context()))

	assert.Equal(t, &ndsudoNSDControl{Logger: c.Logger, timeout: 2 * time.Second}, c.nsdControl)
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	assert.NotPanics(t, func() { c.Cleanup(t.Context()) })

	require.NoError(t, c.Init(t.Context()))
	assert.NotPanics(t, func() { c.Cleanup(t.Context()) })
	assert.NotPanics(t, func() { c.Cleanup(t.Context()) })
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		nsdControl mockNSDControl
		wantErr    error
	}{
		"NSD 4.12": {
			nsdControl: mockNSDControl{
				output: dataStats412,
			},
		},
		"nsd-control fails": {
			nsdControl: mockNSDControl{
				err: errNSDControl,
			},
			wantErr: errNSDControl,
		},
		"no known statistics": {
			nsdControl: mockNSDControl{
				output: []byte("server0.queries=1\n"),
			},
			wantErr: errNoStats,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.nsdControl = &test.nsdControl

			err := c.Check(t.Context())

			if test.wantErr != nil {
				assert.ErrorIs(t, err, test.wantErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq, "Check must not write metrics")
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		output []byte
		want   map[string]float64
	}{
		"NSD 4.12": {
			output: dataStats412,
			want: map[string]float64{
				"server_num_queries":    17,
				"server_num_udp":        14,
				"server_num_udp6":       0,
				"server_num_tcp":        3,
				"server_num_tcp6":       0,
				"server_num_tls":        0,
				"server_num_tls6":       0,
				"server_num_rxerr":      0,
				"server_num_txerr":      0,
				"server_num_dropped":    0,
				"server_num_raxfr":      1,
				"server_num_rixfr":      1,
				"server_zone_master":    1,
				"server_zone_slave":     0,
				"server_size_db_disk":   0,
				"server_size_db_mem":    2376,
				"server_size_xfrd_mem":  1162744,
				"server_time_boot":      1.493552,
				"query_type_A":          5,
				"query_type_AAAA":       3,
				"query_type_MX":         1,
				"query_type_NS":         1,
				"query_type_SOA":        2,
				"query_type_TXT":        1,
				"query_type_TYPE252":    1,
				"query_type_TYPE255":    1,
				"query_opcode_QUERY":    16,
				"query_opcode_NOTIFY":   1,
				"query_class_IN":        16,
				"query_class_CH":        1,
				"answer_rcode_NOERROR":  14,
				"answer_rcode_NXDOMAIN": 1,
				"answer_rcode_REFUSED":  2,
			},
		},
		// The server fields that the reply does not have are gaps, not zeros.
		"partial reply": {
			output: []byte("num.queries=17\nnum.type.A=17\n"),
			want: map[string]float64{
				"server_num_queries": 17,
				"query_type_A":       17,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.nsdControl = &mockNSDControl{
				output: test.output,
			}

			got, err := collectValues(c)
			require.NoError(t, err)

			assert.Equal(t, test.want, got)
		})
	}
}

func TestCollector_ChartCoverage(t *testing.T) {
	c := New()
	c.nsdControl = &mockNSDControl{
		output: dataStats,
	}
	_, err := collectValues(c)
	require.NoError(t, err)

	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

// NSD stops printing some counters when they are zero, for example after `nsd-control stats` resets them.
func TestCollector_CounterMissingAfterReset(t *testing.T) {
	c := New()
	c.nsdControl = &mockNSDControl{
		output: []byte("num.queries=5\nnum.opcode.NOTIFY=5\n"),
	}
	got, err := collectValues(c)
	require.NoError(t, err)
	require.Equal(t, 5.0, got["query_opcode_NOTIFY"])

	c.nsdControl = &mockNSDControl{
		output: []byte("num.queries=0\n"),
	}
	_, err = collectValues(c)
	require.NoError(t, err)

	value, ok := c.MetricStore().Read(metrix.ReadFlatten()).Value("query_opcode_NOTIFY", metrix.Labels{
		metrix.MeasureSetFieldLabel: "NOTIFY",
	})
	assert.True(t, ok)
	assert.Zero(t, value)
}

func TestCollector_CollectFailure(t *testing.T) {
	tests := map[string]struct {
		nsdControl mockNSDControl
		wantErr    error
	}{
		"nsd-control fails": {
			nsdControl: mockNSDControl{
				err: errNSDControl,
			},
			wantErr: errNSDControl,
		},
		"no known statistics": {
			nsdControl: mockNSDControl{
				output: []byte("num.queries=invalid\n"),
			},
			wantErr: errNoStats,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.nsdControl = &mockNSDControl{
				output: dataStats412,
			}
			_, err := collectValues(c)
			require.NoError(t, err)

			c.nsdControl = &test.nsdControl
			_, err = collectValues(c)

			assert.ErrorIs(t, err, test.wantErr)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.EqualValues(t, 1, meta.LastSuccessSeq)

			c.nsdControl = &mockNSDControl{
				output: []byte("num.queries=42\n"),
			}
			got, err := collectValues(c)
			require.NoError(t, err)
			assert.Equal(t, 42.0, got["server_num_queries"])
		})
	}
}

func TestCollector_ContextCanceledDuringCommand(t *testing.T) {
	tests := map[string]func(*Collector, context.Context) error{
		"check":   (*Collector).Check,
		"collect": (*Collector).Collect,
	}

	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := New()
			c.nsdControl = &mockNSDControl{
				output: dataStats412,
				onRun:  cancel,
			}

			assert.ErrorIs(t, run(c, ctx), context.Canceled)
		})
	}
}

// collectValues runs one collection and returns the stored values by metric name. It leaves out gaps and the zeros of
// the types, opcodes, classes and response codes.
func collectValues(c *Collector) (map[string]float64, error) {
	if _, err := collecttest.CollectScalarSeries(c); err != nil {
		return nil, err
	}
	values := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, value float64) {
		if math.IsNaN(value) || (value == 0 && !strings.HasPrefix(name, "server_")) {
			return
		}
		values[name] = value
	})
	return values, nil
}

var errNSDControl = errors.New("nsd-control failed")

type mockNSDControl struct {
	output []byte
	err    error
	onRun  func()
}

func (m *mockNSDControl) stats() ([]byte, error) {
	if m.onRun != nil {
		m.onRun()
	}
	return m.output, m.err
}
