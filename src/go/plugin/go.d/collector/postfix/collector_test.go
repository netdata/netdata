// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package postfix

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		New(),
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	// Any root-owned binary passes the checks. The shell stands in for postqueue.
	shell, err := exec.LookPath("sh")
	require.NoError(t, err)
	shellFile, err := filepath.EvalSymlinks(shell)
	require.NoError(t, err)

	// Every user can write to this file, so it is unsafe to run whoever owns it.
	unsafeFile := filepath.Join(t.TempDir(), "postqueue")
	require.NoError(t, os.WriteFile(unsafeFile, []byte("#!/bin/sh\n"), 0o755))
	require.NoError(t, os.Chmod(unsafeFile, 0o777))

	tests := map[string]struct {
		binaryPath  string
		wantBinPath string
		wantErr     bool
	}{
		"command name found in PATH": {
			binaryPath:  "sh",
			wantBinPath: shellFile,
		},
		"absolute path": {
			binaryPath:  shell,
			wantBinPath: shellFile,
		},
		"empty path": {
			wantErr: true,
		},
		"command name not in PATH": {
			binaryPath: "postqueue!!!",
			wantErr:    true,
		},
		"missing file": {
			binaryPath: filepath.Join(t.TempDir(), "postqueue"),
			wantErr:    true,
		},
		"file that every user can change": {
			binaryPath: unsafeFile,
			wantErr:    true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Logger = logger.New()
			c.BinaryPath = test.binaryPath

			err := c.Init(t.Context())

			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, &unprivilegedPostqueue{
				Logger:  c.Logger,
				binPath: test.wantBinPath,
				timeout: c.Timeout.Duration(),
			}, c.postqueue)
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	assert.NotPanics(t, func() { c.Cleanup(t.Context()) })

	c.BinaryPath = "sh"
	require.NoError(t, c.Init(t.Context()))
	assert.NotPanics(t, func() { c.Cleanup(t.Context()) })
	assert.NotPanics(t, func() { c.Cleanup(t.Context()) })
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		postqueue mockPostqueue
		wantErr   error
	}{
		"queued messages": {
			postqueue: mockPostqueue{
				output: "-- 30 Kbytes in 2 Requests.\n",
			},
		},
		"empty queue": {
			postqueue: mockPostqueue{
				output: "Mail queue is empty\n",
			},
		},
		"postqueue fails": {
			postqueue: mockPostqueue{
				err: errPostqueue,
			},
			wantErr: errPostqueue,
		},
		"unexpected output": {
			postqueue: mockPostqueue{
				output: "hello\n",
			},
			wantErr: errNoQueueSummary,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.postqueue = &test.postqueue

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
		"queued messages": {
			output: string(readFile(t, "testdata/postqueue.txt")),
			want: map[string]metrix.SampleValue{
				"queued_emails":  12991,
				"queue_size_kib": 132422,
			},
		},
		"empty queue": {
			output: "Mail queue is empty\n",
			want: map[string]metrix.SampleValue{
				"queued_emails":  0,
				"queue_size_kib": 0,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.postqueue = &mockPostqueue{
				output: test.output,
			}

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

// A failed collection leaves a gap: it reports neither zeros nor the previous readings.
func TestCollector_CollectFailure(t *testing.T) {
	tests := map[string]struct {
		postqueue mockPostqueue
		wantErr   error
	}{
		"postqueue fails after a summary": {
			postqueue: mockPostqueue{
				output: "Mail queue is empty\n",
				err:    errPostqueue,
			},
			wantErr: errPostqueue,
		},
		"unexpected output": {
			postqueue: mockPostqueue{
				output: "hello\n",
			},
			wantErr: errNoQueueSummary,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.postqueue = &mockPostqueue{
				output: "-- 30 Kbytes in 2 Requests.\n",
			}
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			c.postqueue = &test.postqueue
			_, err = collecttest.CollectScalarSeries(c)

			assert.ErrorIs(t, err, test.wantErr)
			for _, metric := range []string{"queued_emails", "queue_size_kib"} {
				_, ok := c.MetricStore().Read().Value(metric, nil)
				assert.False(t, ok, "a failed collection must not report %s", metric)
			}

			c.postqueue = &mockPostqueue{
				output: "-- 4 Kbytes in 1 Request.\n",
			}
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, map[string]metrix.SampleValue{
				"queued_emails":  1,
				"queue_size_kib": 4,
			}, got)
		})
	}
}

var errPostqueue = errors.New("postqueue failed")

type mockPostqueue struct {
	output string
	err    error
}

func (m *mockPostqueue) listQueue(context.Context) ([]byte, error) {
	return []byte(m.output), m.err
}
