// SPDX-License-Identifier: GPL-3.0-or-later

package fd

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/fd"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

const (
	callsContext  = "filesystem.file_descriptor"
	errorsContext = "filesystem.file_error"
)

type readResult = ebpftest.ReadResult[native.Snapshot]

func TestConfiguration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg, pidpublish.New())
	creator, ok := reg.Lookup("fd")
	require.True(t, ok)
	assert.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)
	assert.Equal(t, 10, creator.UpdateEvery)
	assert.True(t, creator.Disabled)

	c, ok := creator.CreateV2().(*Collector)
	require.True(t, ok)
	assert.Equal(t, Config{UpdateEvery: 10}, c.Configuration())
	collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":10}`), []byte("update_every: 10\n"))
	require.NoError(t, yaml.Unmarshal([]byte("update_every: 3\ncollect_pids: true\nreport_errors: true\n"), c))
	collecttest.TestConfigurationSerialize(t, c,
		[]byte(`{"update_every":3,"collect_pids":true,"report_errors":true}`),
		[]byte("update_every: 3\ncollect_pids: true\nreport_errors: true\n"),
	)
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())

	require.ErrorContains(t, yaml.Unmarshal([]byte("vnode: remote-node\nupdate_every: 8\n"), c),
		"collects only from the local host")
	assert.Equal(t, Config{UpdateEvery: 3, CollectPIDs: true, ReportErrors: true}, c.Configuration())
	require.NoError(t, yaml.Unmarshal([]byte("vnode: ''\nupdate_every: 0\n"), c))
	require.ErrorContains(t, c.Init(t.Context()), "update_every must be positive")
}

func TestManagedFD(t *testing.T) {
	for name, reportErrors := range map[string]bool{"default visibility": false, "show errors": true} {
		t.Run(name, func(t *testing.T) {
			reader := ebpftest.NewReader[native.Snapshot](t.Context())
			acquiring, acquired := make(chan struct{}), make(chan struct{})
			c := New(pidpublish.New())
			c.ReportErrors = reportErrors
			c.open = func(bool) (native.Reader, error) {
				t.Fatal("preflight attached file descriptor probes")
				return nil, nil
			}
			job := ebpftest.NewJob[native.Snapshot](t, "fd", c, c.UpdateEvery)
			c.open = func(collectPIDs bool) (native.Reader, error) {
				assert.False(t, collectPIDs)
				return ebpftest.WaitForAttach(t.Context(), reader, acquiring, acquired)
			}
			c.startPIDs = func(int, bool) (pidOutput, error) {
				t.Error("host-only job started PID publication")
				return nil, errors.New("unexpected PID publication")
			}
			job.Start()
			ebpftest.Receive(t, acquiring)
			select {
			case <-job.Run.StartupDone():
				t.Fatal("job became ready before it acquired file descriptor probes")
			default:
			}
			assert.Empty(t, job.Output)
			close(acquired)
			ebpftest.Receive(t, job.Run.StartupDone())
			require.NoError(t, job.Run.StartupErr())

			first := native.Snapshot{Open: 120, OpenErrors: 11, Close: 80, CloseErrors: 3}
			wire := job.Collect(reader, readResult{Snapshot: first})
			callsID := assertChartDefinition(t, wire, callsContext, "Open and close calls", 2195, c.UpdateEvery)
			var errorsID string
			if reportErrors {
				errorsID = assertChartDefinition(t, wire, errorsContext, "Failed open and close calls", 2196, c.UpdateEvery)
			}
			assertSnapshot(t, wire, callsID, errorsID, first)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

			wire = job.Collect(reader, readResult{
				Snapshot: native.Snapshot{Open: 900, Close: 800, OpenErrors: 90, CloseErrors: 80},
				Err:      errors.New("file descriptor map read failed"),
			})
			assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", callsID))
			if errorsID != "" {
				assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", errorsID))
			}
			assert.Contains(t, wire, "SET 'failed' = 1")
			assert.Zero(t, reader.CloseCount())

			// A repeated total, growth after a gap, and a reset must all go to
			// the Agent as cumulative values so it can calculate the rates.
			for _, snapshot := range []native.Snapshot{
				first,
				{Open: 134, OpenErrors: 17, Close: 95, CloseErrors: 4},
				{Open: 3, OpenErrors: 0, Close: 1, CloseErrors: 0},
				{Open: 12, OpenErrors: 2, Close: 5, CloseErrors: 1},
			} {
				wire = job.Collect(reader, readResult{Snapshot: snapshot})
				assertSnapshot(t, wire, callsID, errorsID, snapshot)
			}

			job.BeginCollection(reader)
			job.Run.Stop(nil)
			assert.Zero(t, reader.CloseCount(), "the native reader is still in use")
			reader.Respond(readResult{Snapshot: native.Snapshot{Open: 500}})
			ebpftest.Receive(t, job.Done)
			assert.Nil(t, job.Run.Failure())
			wire = ebpftest.Receive(t, job.Output)
			assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", callsID))
			if errorsID != "" {
				assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", errorsID))
			}
			job.Cleanup()
			c.Cleanup(t.Context())
			assert.EqualValues(t, 1, reader.CloseCount())
		})
	}
}

func TestManagedFDStartupFailure(t *testing.T) {
	c := New(pidpublish.New())
	attachErr := errors.New("native attach failed")
	c.open = func(bool) (native.Reader, error) { return nil, attachErr }
	job := ebpftest.NewJob[native.Snapshot](t, "fd", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, job.Done)

	require.ErrorIs(t, job.Run.StartupErr(), attachErr)
	require.ErrorContains(t, job.Run.StartupErr(), "attach file descriptor probes")
	require.NotNil(t, job.Run.Failure())
	assert.False(t, job.Run.Failure().AfterReady())
	assert.Empty(t, job.Output)
}

func TestManagedFDCanceledDuringAttach(t *testing.T) {
	reader := ebpftest.NewReader[native.Snapshot](t.Context())
	acquiring, acquired := make(chan struct{}), make(chan struct{})
	c := New(pidpublish.New())
	c.open = func(bool) (native.Reader, error) {
		return ebpftest.WaitForAttach(t.Context(), reader, acquiring, acquired)
	}
	job := ebpftest.NewJob[native.Snapshot](t, "fd", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, acquiring)
	job.Run.Stop(nil)
	close(acquired)
	ebpftest.Receive(t, job.Done)

	require.ErrorIs(t, job.Run.StartupErr(), context.Canceled)
	assert.Nil(t, job.Run.Failure())
	job.Cleanup()
	assert.EqualValues(t, 1, reader.CloseCount())
	assert.Empty(t, job.Output)
}

// Contexts, units, dimensions and priorities come from the shipped fd charts.
// Discover chart IDs from the emitted headers because the framework owns them.
func assertChartDefinition(t *testing.T, wire, chartContext, title string, priority, updateEvery int) string {
	t.Helper()
	header := regexp.MustCompile(fmt.Sprintf(
		`(?m)^CHART '([^']+)' '' '%s' 'calls/s' 'file_access' '%s' 'line' '%d' '%d'[^\n]*\n(?:CLABEL[^\n]*\n)*(?:DIMENSION[^\n]*\n)+`,
		regexp.QuoteMeta(title), regexp.QuoteMeta(chartContext), priority, updateEvery,
	))
	match := header.FindStringSubmatch(wire)
	require.Len(t, match, 2, "missing chart %s in %s", chartContext, wire)
	dimensions := regexp.MustCompile(`(?m)^DIMENSION [^\n]*$`).FindAllString(match[0], -1)
	assert.ElementsMatch(t, []string{
		"DIMENSION 'open' 'open' 'incremental' '1' '1' 'type=int'",
		"DIMENSION 'close' 'close' 'incremental' '1' '1' 'type=int'",
	}, dimensions)
	return match[1]
}

func assertSnapshot(t *testing.T, wire, callsID, errorsID string, snapshot native.Snapshot) {
	t.Helper()
	assert.Contains(t, wire, fmt.Sprintf("BEGIN '%s'\nSET 'open' = %d\nSET 'close' = %d\nEND ",
		callsID, snapshot.Open, snapshot.Close))
	if errorsID == "" {
		assert.NotContains(t, wire, errorsContext)
		assert.Equal(t, 1, strings.Count(wire, "\nSET 'open' = "))
		assert.Equal(t, 1, strings.Count(wire, "\nSET 'close' = "))
		return
	}
	assert.Contains(t, wire, fmt.Sprintf("BEGIN '%s'\nSET 'open' = %d\nSET 'close' = %d\nEND ",
		errorsID, snapshot.OpenErrors, snapshot.CloseErrors))
}
