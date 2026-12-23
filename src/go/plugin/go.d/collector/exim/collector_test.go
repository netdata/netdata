// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package exim

import (
	"context"
	"errors"
	"os"
	"strconv"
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
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,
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

	assert.Equal(t, &ndsudoExim{
		Logger:  c.Logger,
		timeout: 2 * time.Second,
	}, c.exim)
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
		exim    mockExim
		wantErr error
	}{
		"queued emails": {
			exim: mockExim{
				output: "99\n",
			},
		},
		"empty queue": {
			exim: mockExim{
				output: "0\n",
			},
		},
		"exim fails": {
			exim: mockExim{
				err: errExim,
			},
			wantErr: errExim,
		},
		"unexpected output": {
			exim: mockExim{
				output: "not a number\n",
			},
			wantErr: strconv.ErrSyntax,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exim = &test.exim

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
		output string
		want   map[string]metrix.SampleValue
	}{
		"queued emails": {
			output: "99\n",
			want:   map[string]metrix.SampleValue{"queued_emails": 99},
		},
		"empty queue": {
			output: "0\n",
			want:   map[string]metrix.SampleValue{"queued_emails": 0},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exim = &mockExim{
				output: test.output,
			}

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

// A failed collection leaves a gap: it reports neither zero nor the previous count.
func TestCollector_CollectFailure(t *testing.T) {
	tests := map[string]struct {
		exim    mockExim
		wantErr error
	}{
		"exim fails": {
			exim: mockExim{
				output: "5\n",
				err:    errExim,
			},
			wantErr: errExim,
		},
		"no output": {
			wantErr: strconv.ErrSyntax,
		},
		"unexpected output": {
			exim: mockExim{
				output: "not a number\n",
			},
			wantErr: strconv.ErrSyntax,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exim = &mockExim{
				output: "9\n",
			}
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			c.exim = &test.exim
			_, err = collecttest.CollectScalarSeries(c)

			assert.ErrorIs(t, err, test.wantErr)
			_, ok := c.MetricStore().Read().Value("queued_emails", nil)
			assert.False(t, ok, "a failed collection must not report a count")

			c.exim = &mockExim{
				output: "4\n",
			}
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, map[string]metrix.SampleValue{"queued_emails": 4}, got)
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
			c.exim = &mockExim{
				output: "9\n",
				onRun:  cancel,
			}

			assert.ErrorIs(t, run(c, ctx), context.Canceled)
		})
	}
}

var errExim = errors.New("exim failed")

type mockExim struct {
	output string
	err    error
	onRun  func()
}

func (m *mockExim) countQueuedEmails() ([]byte, error) {
	if m.onRun != nil {
		m.onRun()
	}
	return []byte(m.output), m.err
}
