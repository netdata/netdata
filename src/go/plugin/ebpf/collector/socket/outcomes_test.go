// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSocketTCPOutcomeCharts(t *testing.T) {
	collecttest.AssertChartTemplateSchema(t, outcomeChartTemplate)
	reader := ebpftest.NewReader[tcpoutcome.Counters](t.Context())
	c := New(pidpublish.New())
	c.CollectTCPOutcomes = true
	c.open = func() (native.Reader, error) {
		t.Error("outcome-only job tried to attach PID probes")
		return nil, errors.New("unexpected PID probe attachment")
	}
	c.startPIDs = func(int) (pidOutput, error) {
		t.Error("outcome-only job tried to start PID publication")
		return nil, errors.New("unexpected PID publication")
	}
	c.openOutcomes = func() (tcpoutcome.Reader, error) {
		t.Error("preflight tried to attach TCP outcome probes")
		return nil, errors.New("unexpected TCP outcome probe attachment")
	}
	job := ebpftest.NewJob[tcpoutcome.Counters](t, "socket", c, c.UpdateEvery)
	acquiring, acquired := make(chan struct{}), make(chan struct{})
	c.openOutcomes = func() (tcpoutcome.Reader, error) {
		return ebpftest.WaitForAttach(t.Context(), outcomeTestReader{read: reader.Read, close: reader.Close}, acquiring, acquired)
	}
	job.Start()
	ebpftest.Receive(t, acquiring)
	select {
	case <-job.Run.StartupDone():
		t.Fatal("job became ready before it attached TCP outcome probes")
	default:
	}
	require.Empty(t, job.Output)
	close(acquired)
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())

	// Distinct cumulative totals catch swapped classifications. One pending
	// attempt can complete after the start was observed on an earlier cycle.
	baseline := tcpoutcome.Counters{
		Started:         50,
		Established:     13,
		Refused:         10,
		TimedOut:        4,
		Unreachable:     5,
		LocalError:      2,
		ClosedPending:   3,
		OtherError:      1,
		UnknownOutcomes: 6,
		OmittedDetails:  1,
	}
	wire := job.Collect(reader, ebpftest.ReadResult[tcpoutcome.Counters]{
		Snapshot: baseline,
	})
	attempts := assertOutcomeChart(t, wire, "ebpf.tcp_connect_attempts", "started")
	outcomes := assertOutcomeChart(t, wire, "ebpf.tcp_connect_outcomes",
		"established", "refused", "timed_out", "unreachable", "local_error", "closed_pending", "other_error")
	loss := assertOutcomeChart(t, wire, "ebpf.tcp_connect_observation_loss", "unknown_outcomes", "omitted_details")
	assert.Contains(t, wire, "BEGIN '"+attempts+"'\nSET 'started' = 50\nEND ")
	assert.Contains(t, wire, "BEGIN '"+outcomes+"'\nSET 'established' = 13\nSET 'refused' = 10\n"+
		"SET 'timed_out' = 4\nSET 'unreachable' = 5\nSET 'local_error' = 2\n"+
		"SET 'closed_pending' = 3\nSET 'other_error' = 1\nEND ")
	assert.Contains(t, wire, "BEGIN '"+loss+"'\nSET 'unknown_outcomes' = 6\nSET 'omitted_details' = 1\nEND ")
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	baseline.Established++
	for range 2 { // The second sample is idle and keeps every counter unchanged.
		wire = job.Collect(reader, ebpftest.ReadResult[tcpoutcome.Counters]{
			Snapshot: baseline,
		})
		assert.Contains(t, wire, "BEGIN '"+attempts+"'\nSET 'started' = 50\nEND ")
		assert.Contains(t, wire, "BEGIN '"+outcomes+"'\nSET 'established' = 14\nSET 'refused' = 10\n")
		assert.Contains(t, wire, "BEGIN '"+loss+"'\nSET 'unknown_outcomes' = 6\nSET 'omitted_details' = 1\nEND ")
	}

	before := c.MetricStore().Read().CollectMeta()
	wire = job.Collect(reader, ebpftest.ReadResult[tcpoutcome.Counters]{
		Snapshot: tcpoutcome.Counters{
			Started: 100,
		},
		Err: errors.New("map read failed"),
	})
	for _, chart := range []string{attempts, outcomes, loss} {
		assert.NotContains(t, wire, "BEGIN '"+chart+"'")
	}
	assert.Contains(t, wire, "SET 'failed' = 1")
	after := c.MetricStore().Read().CollectMeta()
	assert.Equal(t, metrix.CollectStatusFailed, after.LastAttemptStatus)
	assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)

	baseline.Started += 8
	baseline.Refused += 6
	wire = job.Collect(reader, ebpftest.ReadResult[tcpoutcome.Counters]{
		Snapshot: baseline,
	})
	assert.Contains(t, wire, "BEGIN '"+attempts+"'\nSET 'started' = 58\nEND ")
	assert.Contains(t, wire, "BEGIN '"+outcomes+"'\nSET 'established' = 14\nSET 'refused' = 16\n")
	assert.Contains(t, wire, "BEGIN '"+loss+"'\nSET 'unknown_outcomes' = 6\nSET 'omitted_details' = 1\nEND ")
	assert.Contains(t, wire, "SET 'success' = 1")

	job.BeginCollection(reader)
	job.Run.Stop(nil)
	assert.Zero(t, reader.CloseCount())
	reader.Respond(ebpftest.ReadResult[tcpoutcome.Counters]{
		Snapshot: baseline,
	})
	ebpftest.Receive(t, job.Done)
	assert.Nil(t, job.Run.Failure())
	wire = ebpftest.Receive(t, job.Output)
	for _, chart := range []string{attempts, outcomes, loss} {
		assert.NotContains(t, wire, "BEGIN '"+chart+"'")
	}
	job.Cleanup()
	c.Cleanup(t.Context())
	assert.EqualValues(t, 1, reader.CloseCount())
}

func assertOutcomeChart(t *testing.T, wire, context string, names ...string) string {
	t.Helper()
	definition := regexp.MustCompile(fmt.Sprintf(
		`(?m)^CHART '([^']+)' '' '[^']+' 'attempts/s' '[^']+' '%s' [^\n]*\n(?:CLABEL[^\n]*\n)*(?:DIMENSION[^\n]*\n)+`,
		regexp.QuoteMeta(context),
	)).FindStringSubmatch(wire)
	require.Len(t, definition, 2, "missing chart %s in %s", context, wire)
	var dimensions []string
	for _, line := range strings.Split(definition[0], "\n") {
		if strings.HasPrefix(line, "DIMENSION ") {
			dimensions = append(dimensions, line)
		}
	}
	var want []string
	for _, name := range names {
		want = append(want, fmt.Sprintf("DIMENSION '%[1]s' '%[1]s' 'incremental' '1' '1' 'type=int'", name))
	}
	assert.Equal(t, want, dimensions)
	return definition[1]
}

func TestSocketCombinedStartupAndPIDRecovery(t *testing.T) {
	unsupported := errors.New("required hook unavailable")
	publisher := pidpublish.New()
	var previous *pidTestOutput
	for _, stage := range []struct {
		name      string
		outcomes  bool
		attachErr error
		cancel    bool
	}{
		{name: "PID only"},
		{name: "combined attach failure", outcomes: true, attachErr: unsupported},
		{name: "PID only after failed combined startup"},
		{name: "combined", outcomes: true},
		{name: "combined cancellation during outcome attach", outcomes: true, cancel: true},
	} {
		t.Run(stage.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New(publisher)
				c.CollectPIDs = true
				c.CollectTCPOutcomes = stage.outcomes
				reader := &pidReader{samples: make(chan pidRead, 1)}
				reader.samples <- pidRead{}
				c.open = func() (native.Reader, error) { return reader, nil }
				output := &pidTestOutput{}
				c.startPIDs = func(int) (pidOutput, error) {
					if previous != nil && previous.closes == 0 {
						return nil, errors.New("previous PID publication still active")
					}
					previous = output
					return output, nil
				}
				c.pidSources = pidtracker.Sources{
					Task: func(uint32) taskidentity.Stat {
						return taskidentity.Stat{
							Start:   10,
							Comm:    "worker",
							Present: true,
						}
					},
					PublicationTime: func() (uint64, error) { return 100, nil },
				}
				var outcomesClosed int
				var snapshotErr error
				var out bytes.Buffer
				job := newTestJob(c, &out)
				run := jobruntime.NewManagedRun(t.Context(), nil)
				if stage.outcomes {
					c.openOutcomes = func() (tcpoutcome.Reader, error) {
						if stage.attachErr != nil {
							return nil, stage.attachErr
						}
						if stage.cancel {
							run.Stop(nil)
						}
						return outcomeTestReader{
							read: func() (tcpoutcome.Counters, error) {
								return tcpoutcome.Counters{
									Started: 5,
								}, snapshotErr
							},
							close: func() { outcomesClosed++ },
						}, nil
					}
				}
				require.NoError(t, job.AutoDetectionManaged(t.Context()))
				done := startTestJob(job, run)
				defer func() {
					run.Stop(nil)
					<-done
					job.Cleanup()
					assert.Equal(t, 1, reader.closes)
					assert.Equal(t, 1, output.closes)
					if stage.outcomes && stage.attachErr == nil {
						assert.Equal(t, 1, outcomesClosed)
					}
				}()
				<-run.StartupDone()
				if stage.attachErr != nil {
					<-done
					require.ErrorIs(t, run.StartupErr(), stage.attachErr)
					require.ErrorContains(t, run.StartupErr(), "attach TCP outcome probes")
					assert.Empty(t, out.String())
					return
				}
				if stage.cancel {
					<-done
					require.ErrorIs(t, run.StartupErr(), context.Canceled)
					assert.Empty(t, out.String())
					assert.Equal(t, 1, outcomesClosed)
					return
				}

				require.NoError(t, run.StartupErr())
				synctest.Wait()
				require.Len(t, output.rows, 1)
				job.Tick(c.UpdateEvery)
				synctest.Wait()
				require.Contains(t, out.String(), "SET 'success' = 1")
				if !stage.outcomes {
					assert.NotContains(t, out.String(), "ebpf.tcp_connect_")
					return
				}
				require.Contains(t, out.String(), "SET 'started' = 5")

				// PID map failure leaves healthy outcome samples available.
				reader.samples <- pidRead{pidErr: errors.New("PID map unavailable")}
				time.Sleep(time.Duration(c.UpdateEvery) * time.Second)
				synctest.Wait()
				assert.Equal(t, 1, output.invalidations)
				out.Reset()
				job.Tick(2 * c.UpdateEvery)
				synctest.Wait()
				require.Contains(t, out.String(), "SET 'started' = 5")

				// Outcome sampling failure leaves the independent PID loop running.
				reader.samples <- pidRead{counts: native.PIDSnapshot{BytesSent: 10}}
				snapshotErr = errors.New("TCP outcome map unavailable")
				out.Reset()
				job.Tick(3 * c.UpdateEvery)
				time.Sleep(time.Duration(c.UpdateEvery) * time.Second)
				synctest.Wait()
				assert.Contains(t, out.String(), "SET 'failed' = 1")
				assert.NotContains(t, out.String(), "SET 'started'")
				assert.Equal(t, 1, output.invalidations)
				require.Len(t, output.rows, 1)
				assert.EqualValues(t, 10, output.rows[0].BytesSent)
			})
		})
	}
}

func TestSocketFailureViewLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := collectorapi.Registry{}
		Register(reg, pidpublish.New())
		creator, _ := reg.Lookup("socket")
		c := creator.CreateV2().(*Collector)
		c.CollectTCPOutcomes = true
		c.UpdateEvery = 1

		var countsErr, detailsErr error
		var retention = 15 * time.Minute
		var last tcpoutcome.View
		c.openOutcomes = func() (tcpoutcome.Reader, error) {
			return outcomeTestReader{
				read: func() (tcpoutcome.Counters, error) {
					now := time.Now()
					last = tcpoutcome.View{
						From: now.Add(-time.Minute), ScanStart: now.Add(-time.Millisecond), Through: now, Expires: now.Add(retention),
						Pending: 3, UnknownOutcomes: 1,
						Rows: []tcpoutcome.Row{{
							CgroupID: 8,
							Address:  netip.MustParseAddr("198.51.100.10"),
							Outcome:  "closed_pending",
							Count:    1,
							First:    now,
							Last:     now,
						}},
					}
					return tcpoutcome.Counters{Started: 5, ClosedPending: 1, UnknownOutcomes: 1}, countsErr
				},
				close:  func() {},
				recent: func() (*tcpoutcome.View, error) { return &last, detailsErr },
			}, nil
		}
		var out bytes.Buffer
		job := newTestJob(c, &out)
		var logs bytes.Buffer
		c.Logger = logger.NewWithWriter(&logs)
		run := jobruntime.NewManagedRun(t.Context(), nil)
		require.NoError(t, job.AutoDetectionManaged(t.Context()))
		handler := creator.MethodHandler(job).(funcapi.RawMethodHandler)
		query := func() *funcapi.FunctionResponse {
			return handler.HandleRaw(t.Context(), funcapi.RawMethodRequest{
				Method: "network-connection-failures", Permissions: "0x0013",
			})
		}
		unavailable := func() {
			t.Helper()
			resp := query()
			require.Equal(t, 503, resp.Status)
			require.Nil(t, resp.RawResponse)
		}
		unavailable()

		done := startTestJob(job, run)
		t.Cleanup(func() {
			run.Stop(nil)
			<-done
			job.Cleanup()
		})
		<-run.StartupDone()
		require.NoError(t, run.StartupErr())
		synctest.Wait()
		unavailable()

		doPoll := func(clock int) {
			t.Helper()
			out.Reset()
			job.Tick(clock)
			synctest.Wait()
		}
		doPoll(1)
		raw := query().RawResponse
		require.NotNil(t, raw)
		require.Len(t, raw["data"], 1)
		require.Equal(t, true, raw["partial"])
		coverage := raw["tcp_failure_coverage"].(map[string]any)
		require.Equal(t, uint64(3), coverage["pending"])
		require.Equal(t, time.Now().Add(2*time.Second).UnixMicro(), coverage["expires"])
		time.Sleep(2 * time.Second)
		unavailable()

		retention = 50 * time.Millisecond
		doPoll(2)
		raw = query().RawResponse
		require.NotNil(t, raw)
		coverage = raw["tcp_failure_coverage"].(map[string]any)
		require.Equal(t, time.Now().Add(retention).UnixMicro(), coverage["expires"])
		time.Sleep(retention)
		unavailable()
		retention = 15 * time.Minute

		doPoll(3)
		require.NotNil(t, query().RawResponse)
		detailsErr = errors.New("detail map unavailable")
		for _, tick := range []int{4, 5} {
			doPoll(tick)
			require.Contains(t, out.String(), "SET 'success' = 1")
			unavailable()
		}
		require.Equal(t, 1, strings.Count(logs.String(), detailsErr.Error()), logs.String())
		detailsErr = nil

		doPoll(6)
		require.NotNil(t, query().RawResponse)
		countsErr = errors.New("counter map unavailable")
		doPoll(7)
		require.Contains(t, out.String(), "SET 'failed' = 1")
		unavailable()
		countsErr = nil

		doPoll(8)
		require.NotNil(t, query().RawResponse)
		run.Stop(nil)
		<-done
		unavailable()
	})
}

type outcomeTestReader struct {
	read   func() (tcpoutcome.Counters, error)
	close  func()
	recent func() (*tcpoutcome.View, error)
}

func (r outcomeTestReader) Snapshot() (tcpoutcome.Counters, error) { return r.read() }
func (r outcomeTestReader) Close()                                 { r.close() }

func (r outcomeTestReader) Recent() (*tcpoutcome.View, error) {
	if r.recent == nil {
		return nil, errors.New("no test detail reader")
	}
	return r.recent()
}
