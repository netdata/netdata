// SPDX-License-Identifier: GPL-3.0-or-later

package ebpftest

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/stretchr/testify/require"
)

// ScopeLossReader lets a test advance the kernel counters without a ring drain.
type ScopeLossReader[S any] struct {
	*Reader[S]
	loss process.ScopeLoss
	err  error
}

func (r *ScopeLossReader[S]) ReadScopeLoss() (process.ScopeLoss, error) { return r.loss, r.err }
func (r *ScopeLossReader[S]) Drain() (process.Batch, error)             { return process.Batch{}, nil }
func (r *ScopeLossReader[S]) SetWitnessReader(process.ProcReader) error { return nil }

// CheckScopeLoss drives the installed job's chart path with controlled native samples.
func CheckScopeLoss[S any](t *testing.T, name string, build func(*ScopeLossReader[S]) collectorapi.CollectorV2) {
	t.Helper()
	t.Setenv("NETDATA_RUN_DIR", t.TempDir())
	r := &ScopeLossReader[S]{Reader: NewReader[S](t.Context())}
	job := NewJob[S](t, name, build(r), 1)
	job.Start()
	Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())

	collect := func() string { return job.Collect(r.Reader, ReadResult[S]{}) }
	wire := collect()
	chart := name + ".ebpf_scope_capture_failures"
	var header string
	for line := range strings.SplitSeq(wire, "\n") {
		if strings.HasPrefix(line, "CHART '"+chart+"' ") {
			header = line
			break
		}
	}
	require.Contains(t, header, "'events/s' 'capture quality' 'ebpf.scope_capture_failures'")
	for _, dim := range []string{"activity", "app_identity"} {
		require.Contains(t, wire, "DIMENSION '"+dim+"' '"+dim+"' 'incremental'")
	}
	block := func(activity, identity uint64) string {
		return fmt.Sprintf("BEGIN '%s'\nSET 'activity' = %d\nSET 'app_identity' = %d\nEND ", chart, activity, identity)
	}
	require.Contains(t, wire, block(0, 0))

	// A loss read can fail while host metrics are still available.
	r.loss = process.ScopeLoss{Activity: 17, AppIdentity: 3}
	require.Contains(t, collect(), block(17, 3))
	require.Contains(t, collect(), block(17, 3))
	r.err = errors.New("scoped map unavailable")
	wire = collect()
	require.NotContains(t, wire, "BEGIN '"+chart+"'")
	require.Contains(t, wire, "BEGIN '"+name+".system_")
	r.err = nil
	r.loss.AppIdentity += 5
	require.Contains(t, collect(), block(17, 8))
	r.loss.Activity += 11
	require.Contains(t, collect(), block(28, 8))

	wire = job.Collect(r.Reader, ReadResult[S]{Err: errors.New("host map unavailable")})
	require.NotContains(t, wire, "BEGIN '"+chart+"'")
}
