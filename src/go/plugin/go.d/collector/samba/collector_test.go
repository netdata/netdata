// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package samba

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	// The report of Samba 4.24.5 after a client read a file.
	dataProfile, _ = os.ReadFile("testdata/smbstatus-profile.txt")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,
		"dataProfile":    dataProfile,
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

	assert.Equal(t, &ndsudoSmbstatus{
		Logger:  c.Logger,
		timeout: 2 * time.Second,
	}, c.smbstatus)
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
		smbstatus mockSmbstatus
		wantErr   error
	}{
		"profile": {
			smbstatus: mockSmbstatus{
				output: string(dataProfile),
			},
		},
		"smbstatus fails": {
			smbstatus: mockSmbstatus{
				err: errSmbstatus,
			},
			wantErr: errSmbstatus,
		},
		"no output": {
			wantErr: errNoCounters,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.smbstatus = &test.smbstatus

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
	c := New()
	c.smbstatus = &mockSmbstatus{
		output: `
syscall_openat_count: 6
syscall_asys_pread_count: 1
syscall_asys_pread_bytes: 4
smb2_read_count: 1
smb2_read_inbytes: 113
smb2_read_outbytes: 84
smb2_write_count: 0
smb2_write_inbytes: 0
smb2_write_outbytes: 0
`,
	}

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	assert.Equal(t, map[string]metrix.SampleValue{
		`syscall_calls{syscall="openat"}`:     6,
		`syscall_calls{syscall="asys_pread"}`: 1,
		`syscall_bytes{syscall="asys_pread"}`: 4,
		`smb2_calls{smb2call="read"}`:         1,
		`smb2_bytes_in{smb2call="read"}`:      113,
		`smb2_bytes_out{smb2call="read"}`:     84,
	}, got)
}

func TestCollector_CollectCompleteProfile(t *testing.T) {
	c := New()
	c.smbstatus = &mockSmbstatus{
		output: string(dataProfile),
	}

	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	series, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	var dimensions int
	for _, action := range plan.Actions {
		if _, ok := action.(chartengine.CreateDimensionAction); ok {
			dimensions++
		}
	}
	assert.NotEmpty(t, series)
	assert.Len(t, series, dimensions, "every metric must have a dimension")
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

// Samba reports only zeros while profiling is off. The job must run anyway, to show the first calls when they come.
func TestCollector_CollectBeforeFirstCall(t *testing.T) {
	var logs bytes.Buffer
	c := New()
	c.Logger = logger.NewWithWriter(&logs)
	c.smbstatus = &mockSmbstatus{
		output: "syscall_openat_count: 0\nsmb2_read_count: 0\nsmb2_read_inbytes: 0\n",
	}
	require.NoError(t, c.Check(t.Context()))

	for range 2 {
		got, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Empty(t, got)
	}
	assert.Equal(t, 1, strings.Count(logs.String(), "Samba has not counted any calls"))

	c.smbstatus = &mockSmbstatus{
		output: "syscall_openat_count: 3\nsmb2_read_count: 0\nsmb2_read_inbytes: 0\n",
	}
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	assert.Equal(t, map[string]metrix.SampleValue{`syscall_calls{syscall="openat"}`: 3}, got)
}

func TestCollector_CollectAfterSambaRestart(t *testing.T) {
	c := New()
	c.smbstatus = &mockSmbstatus{
		output: "smb2_read_count: 9\nsmb2_write_count: 0\n",
	}
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	c.smbstatus = &mockSmbstatus{
		output: "smb2_read_count: 0\nsmb2_write_count: 0\n",
	}
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	assert.Equal(t, map[string]metrix.SampleValue{`smb2_calls{smb2call="read"}`: 0}, got)
}

// An upgrade of Samba can add and remove calls while the job runs.
func TestCollector_CollectAfterSambaUpgrade(t *testing.T) {
	c := New()
	c.smbstatus = &mockSmbstatus{
		output: "syscall_seekdir_count: 3\nsyscall_openat_count: 6\n",
	}
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	c.smbstatus = &mockSmbstatus{
		output: "syscall_openat_count: 1\nsyscall_unlinkat_count: 2\n",
	}
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	assert.Equal(t, map[string]metrix.SampleValue{
		`syscall_calls{syscall="openat"}`:   1,
		`syscall_calls{syscall="unlinkat"}`: 2,
	}, got)
}

// A failed collection leaves a gap: it reports neither zeros nor the previous totals.
func TestCollector_CollectFailure(t *testing.T) {
	tests := map[string]struct {
		smbstatus mockSmbstatus
		wantErr   error
	}{
		"smbstatus fails": {
			smbstatus: mockSmbstatus{
				output: "syscall_openat_count: 8\n",
				err:    errSmbstatus,
			},
			wantErr: errSmbstatus,
		},
		"no output": {
			wantErr: errNoCounters,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			labels := metrix.Labels{
				"syscall": "openat",
			}
			c := New()
			c.smbstatus = &mockSmbstatus{
				output: "syscall_openat_count: 7\n",
			}
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			c.smbstatus = &test.smbstatus
			_, err = collecttest.CollectScalarSeries(c)

			assert.ErrorIs(t, err, test.wantErr)
			_, ok := c.MetricStore().Read().Value("syscall_calls", labels)
			assert.False(t, ok, "a failed collection must not report a total")

			c.smbstatus = &mockSmbstatus{
				output: "syscall_openat_count: 9\n",
			}
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, map[string]metrix.SampleValue{`syscall_calls{syscall="openat"}`: 9}, got)
		})
	}
}

func TestCollector_ContextCanceledBeforeCommand(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c := New()
	c.smbstatus = &mockSmbstatus{
		onRun: func() { t.Error("a canceled collection must not run smbstatus") },
	}

	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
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
			c.smbstatus = &mockSmbstatus{
				output: "syscall_openat_count: 7\n",
				onRun:  cancel,
			}

			assert.ErrorIs(t, run(c, ctx), context.Canceled)
		})
	}
}

var errSmbstatus = errors.New("smbstatus failed")

type mockSmbstatus struct {
	output string
	err    error
	onRun  func()
}

func (m *mockSmbstatus) profile() ([]byte, error) {
	if m.onRun != nil {
		m.onRun()
	}
	return []byte(m.output), m.err
}
