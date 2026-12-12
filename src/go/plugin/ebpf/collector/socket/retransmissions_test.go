// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpaccept"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpretransmit"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestSocketRetransmissionConfiguration(t *testing.T) {
	cases := map[string]struct {
		input string
		on    bool
		bad   bool
	}{
		"omitted":  {input: `{}`},
		"disabled": {input: `{"collect_tcp_retransmissions":false}`},
		"enabled":  {input: `{"collect_tcp_retransmissions":true}`, on: true},
		"null":     {input: `{"collect_tcp_retransmissions":null}`},
		"string":   {input: `{"collect_tcp_retransmissions":"true"}`, bad: true},
		"number":   {input: `{"collect_tcp_retransmissions":1}`, bad: true},
		"object":   {input: `{"collect_tcp_retransmissions":{}}`, bad: true},
		"array":    {input: `{"collect_tcp_retransmissions":[true]}`, bad: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fromYAML, fromJSON := New(pidpublish.New()), New(pidpublish.New())
			yamlErr := yaml.Unmarshal([]byte(tc.input), fromYAML)
			jsonErr := json.Unmarshal([]byte(tc.input), fromJSON)
			if tc.bad {
				require.Error(t, yamlErr)
				require.Error(t, jsonErr)
				return
			}
			require.NoError(t, yamlErr)
			require.NoError(t, jsonErr)
			want := Config{UpdateEvery: defaultUpdateEvery, CollectTCPRetransmissions: tc.on}
			assert.Equal(t, want, fromYAML.Config)
			assert.Equal(t, want, fromJSON.Config)
		})
	}
	c := New(pidpublish.New())
	require.ErrorContains(t, yaml.Unmarshal([]byte("function_only: true\ncollect_tcp_retransmissions: true\n"), c),
		"remove function_only: true")
	require.False(t, c.CollectTCPRetransmissions)
	require.NoError(t, yaml.Unmarshal([]byte("function_only: true\ncollect_tcp_outcomes: true\n"), c))
	require.NoError(t, yaml.Unmarshal([]byte("function_only: false\ncollect_tcp_retransmissions: true\n"), c))
	c.CollectTCPOutcomes = false
	collecttest.TestConfigurationSerialize(t, c,
		[]byte(`{"update_every":10,"collect_tcp_retransmissions":true}`),
		[]byte("update_every: 10\ncollect_tcp_retransmissions: true\n"))
}

func TestSocketModeCombinations(t *testing.T) {
	for modes := range 16 {
		pids, outcomes, retransmissions, acceptOverflows := modes&1 != 0, modes&2 != 0, modes&4 != 0, modes&8 != 0
		name := fmt.Sprintf("pids=%t/outcomes=%t/retransmissions=%t/accept-overflows=%t",
			pids, outcomes, retransmissions, acceptOverflows)
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reg := collectorapi.Registry{}
				Register(reg, pidpublish.New())
				creator, _ := reg.Lookup("socket")
				c := creator.CreateV2().(*Collector)
				c.CollectPIDs, c.CollectTCPOutcomes = pids, outcomes
				c.CollectTCPRetransmissions, c.CollectTCPAcceptOverflows = retransmissions, acceptOverflows
				var attPIDs, attOutcomes, attRetransmissions, attAcceptOverflows, pidPublications, outcomeReads int
				c.open = func() (native.Reader, error) {
					attPIDs++
					return &pidReader{}, nil
				}
				c.startPIDs = func(int) (pidOutput, error) {
					pidPublications++
					return &pidTestOutput{}, nil
				}
				c.openOutcomes = func() (tcpoutcome.Reader, error) {
					attOutcomes++
					return outcomeTestReader{
						read: func() (tcpoutcome.Counters, error) {
							outcomeReads++
							return tcpoutcome.Counters{Started: 5}, nil
						},
						close: func() {},
					}, nil
				}
				reader := &retransmissionTestReader{counts: tcpretransmit.Counters{Grouped: 7}}
				c.openRetransmissions = func() (tcpretransmit.Reader, error) {
					attRetransmissions++
					return reader, nil
				}
				acceptReader := &acceptOverflowTestReader{
					counts: tcpaccept.Counters{
						Grouped: 11,
					},
				}
				c.openAcceptOverflows = func() (tcpaccept.Reader, error) {
					attAcceptOverflows++
					return acceptReader, nil
				}
				var out bytes.Buffer
				job := newTestJob(c, &out)
				run := jobruntime.NewManagedRun(t.Context(), nil)
				require.NoError(t, job.AutoDetectionManaged(t.Context()))
				assert.Zero(t, attPIDs+attOutcomes+attRetransmissions+attAcceptOverflows)
				var methods []string
				for _, method := range creator.InstanceFunctions(job) {
					methods = append(methods, method.FunctionName)
					assert.Equal(t, defaultUpdateEvery, method.UpdateEvery)
				}
				assert.Equal(t, outcomes, slices.Contains(methods, "network-connection-failures"))
				assert.Equal(t, retransmissions, slices.Contains(methods, "network-tcp-retransmissions"))
				assert.Equal(t, acceptOverflows, slices.Contains(methods, acceptOverflowMethod))
				handler := creator.MethodHandler(job).(funcapi.RawMethodHandler)
				query := func() *funcapi.FunctionResponse {
					return handler.HandleRaw(t.Context(), funcapi.RawMethodRequest{
						Method:      acceptOverflowMethod,
						Permissions: "0x0013",
					})
				}
				if acceptOverflows {
					assert.Equal(t, 503, query().Status)
				} else {
					assert.Equal(t, 404, query().Status)
				}

				done := startTestJob(job, run)
				defer func() {
					run.Stop(nil)
					<-done
					job.Cleanup()
				}()
				<-run.StartupDone()
				if modes == 0 {
					require.ErrorContains(t, run.StartupErr(), "enable at least one socket mode")
				} else {
					require.NoError(t, run.StartupErr())
					synctest.Wait()
					job.Tick(c.UpdateEvery)
				}
				synctest.Wait()
				if pids {
					assert.Equal(t, 1, attPIDs)
					assert.Equal(t, 1, pidPublications)
				} else {
					assert.Zero(t, attPIDs)
					assert.Zero(t, pidPublications)
				}
				if outcomes {
					assert.Equal(t, 1, attOutcomes)
					assert.Equal(t, 1, outcomeReads)
				} else {
					assert.Zero(t, attOutcomes)
					assert.Zero(t, outcomeReads)
				}
				assert.Equal(t, outcomes, strings.Contains(out.String(), "ebpf.tcp_connect_attempts"))
				assert.Equal(t, retransmissions, strings.Contains(out.String(), "ebpf.tcp_retransmissions"))
				if retransmissions {
					assert.Equal(t, 1, attRetransmissions)
					assert.Equal(t, []string{"interval", "counters"}, reader.reads)
				} else {
					assert.Zero(t, attRetransmissions)
					assert.Empty(t, reader.reads)
					assert.Nil(t, c.retransmissionView.Load())
				}
				assert.Equal(t, acceptOverflows, strings.Contains(out.String(), "ebpf.tcp_accept_overflows"))
				assert.Equal(t, acceptOverflows, strings.Contains(out.String(), "ebpf.tcp_accept_observation_errors"))
				if acceptOverflows {
					assert.Equal(t, 1, attAcceptOverflows)
					assert.Equal(t, []string{"interval", "counters"}, acceptReader.reads)
					assert.Equal(t, 200, query().RawResponse["status"])
				} else {
					assert.Zero(t, attAcceptOverflows)
					assert.Empty(t, acceptReader.reads)
					assert.Nil(t, c.acceptOverflowView.Load())
				}
			})
		})
	}
}

func TestSocketCombinedChartFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := collectorapi.Registry{}
		Register(reg, pidpublish.New())
		creator, _ := reg.Lookup("socket")
		c := creator.CreateV2().(*Collector)
		c.CollectTCPOutcomes, c.CollectTCPRetransmissions, c.UpdateEvery = true, true, 1
		var outcomesErr error
		c.openOutcomes = func() (tcpoutcome.Reader, error) {
			return outcomeTestReader{
				read:  func() (tcpoutcome.Counters, error) { return tcpoutcome.Counters{Started: 5}, outcomesErr },
				close: func() {},
			}, nil
		}
		reader := &retransmissionTestReader{
			counts: tcpretransmit.Counters{Grouped: 17, Unattributed: 4, Untracked: 2},
			groups: []tcpretransmit.Group{testRetransmissionGroup(3)},
		}
		c.openRetransmissions = func() (tcpretransmit.Reader, error) { return reader, nil }
		var out bytes.Buffer
		job := newTestJob(c, &out)
		run := jobruntime.NewManagedRun(t.Context(), nil)
		require.NoError(t, job.AutoDetectionManaged(t.Context()))
		done := startTestJob(job, run)
		defer func() {
			run.Stop(nil)
			<-done
			job.Cleanup()
			assert.Equal(t, 1, reader.closes)
		}()
		<-run.StartupDone()
		require.NoError(t, run.StartupErr())
		synctest.Wait()

		handler := creator.MethodHandler(job).(funcapi.RawMethodHandler)
		query := func() *funcapi.FunctionResponse {
			return handler.HandleRaw(t.Context(), funcapi.RawMethodRequest{
				Method:      "network-tcp-retransmissions",
				Permissions: "0x0013",
			})
		}
		assert.Equal(t, 503, query().Status)
		clock := 0
		poll := func() string {
			t.Helper()
			out.Reset()
			time.Sleep(time.Second)
			clock++
			job.Tick(clock)
			synctest.Wait()
			return out.String()
		}

		first := poll()
		assert.Regexp(t, `(?m)^CHART .*'segments/s' 'outbound TCP retransmissions' 'ebpf.tcp_retransmissions' 'stacked'`, first)
		assert.Regexp(t, `(?m)^CHART .*'attempts/s' 'outbound TCP retransmissions' 'ebpf.tcp_retransmission_tracking_loss'`, first)
		for _, dim := range []string{"grouped", "unattributed", "untracked"} {
			assert.Contains(t, first, "DIMENSION '"+dim+"' '"+dim+"' 'incremental'")
		}
		assert.Contains(t, first, "SET 'grouped' = 17\nSET 'unattributed' = 4\nEND ")
		assert.Contains(t, first, "SET 'untracked' = 2")
		assert.Contains(t, first, "SET 'started' = 5")
		assert.NotContains(t, first, "store_first")
		assert.Equal(t, []string{"interval", "counters"}, reader.reads)
		assert.Len(t, query().RawResponse["data"], 1)
		collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

		outcomesErr = errors.New("outcomes counters unavailable")
		// Six healthy sibling polls cross the default five-cycle chart expiry.
		reader.counts.Grouped += 3
		for range 6 {
			wire := poll()
			assert.Contains(t, wire, "SET 'grouped' = 20")
			assert.NotContains(t, wire, "SET 'started'")
			assert.NotContains(t, wire, "obsolete")
			assert.Contains(t, wire, "SET 'success' = 1")
			require.Len(t, query().RawResponse["data"], 1)
		}

		outcomesErr = nil
		reader.countersErr = errors.New("retransmission counters unavailable")
		for range 6 {
			wire := poll()
			assert.Contains(t, wire, "SET 'started' = 5")
			assert.NotContains(t, wire, "SET 'grouped'")
			assert.NotContains(t, wire, "SET 'unattributed'")
			assert.NotContains(t, wire, "SET 'untracked'")
			assert.NotContains(t, wire, "obsolete")
			assert.Contains(t, wire, "SET 'success' = 1")
			assert.Equal(t, 503, query().Status)
		}

		reader.countersErr = nil
		reader.groups = nil
		reader.counts.Grouped += 3
		reader.counts.Unattributed += 2
		reader.unattributed = 2
		wire := poll()
		assert.Contains(t, wire, "SET 'grouped' = 23")
		assertRetransmissionRecovery(t, query().RawResponse, 0, 2)

		reader.detailErr = errors.New("sealed generation could not be read")
		reader.counts.Grouped += 2
		wire = poll()
		assert.Contains(t, wire, "SET 'started' = 5")
		assert.Contains(t, wire, "SET 'grouped' = 25")
		assert.Contains(t, wire, "SET 'success' = 1")
		assert.Equal(t, 503, query().Status)

		reader.detailErr, reader.unattributed = nil, 0
		reader.groups = []tcpretransmit.Group{testRetransmissionGroup(1)}
		reader.counts.Grouped++
		wire = poll()
		assert.Contains(t, wire, "SET 'grouped' = 26")
		assertRetransmissionRecovery(t, query().RawResponse, 1, 0)

		reader.detailErr = tcpretransmit.ErrBeforeSwitch
		reader.counts.Grouped++
		wire = poll()
		assert.Contains(t, wire, "SET 'grouped' = 27")
		assert.Equal(t, 503, query().Status)

		reader.detailErr = nil
		reader.groups = []tcpretransmit.Group{testRetransmissionGroup(2)}
		reader.counts.Grouped++
		wire = poll()
		assert.Contains(t, wire, "SET 'grouped' = 28")
		response := query().RawResponse
		require.NotNil(t, response)
		coverage := response["tcp_retransmission_coverage"].(map[string]any)
		assert.Equal(t, uint64(2), coverage["latest_grouped"])
		assert.Equal(t, uint64(3), coverage["window_grouped"])
		assert.Equal(t, (2 * time.Second).Microseconds(), coverage["through"].(int64)-coverage["latest_from"].(int64))

		outcomesErr = errors.New("outcomes counters unavailable")
		reader.countersErr = errors.New("retransmission counters unavailable")
		wire = poll()
		assert.NotContains(t, wire, "SET 'started'")
		assert.NotContains(t, wire, "SET 'grouped'")
		assert.Contains(t, wire, "SET 'failed' = 1")
		assert.Equal(t, metrix.CollectStatusFailed, c.MetricStore().Read().CollectMeta().LastAttemptStatus)
		assert.Equal(t, 503, query().Status)
	})
}

func assertRetransmissionRecovery(t *testing.T, response map[string]any, grouped, unattributed uint64) {
	t.Helper()
	require.NotNil(t, response)
	coverage := response["tcp_retransmission_coverage"].(map[string]any)
	assert.Equal(t, grouped, coverage["latest_grouped"])
	assert.Equal(t, grouped, coverage["window_grouped"])
	assert.Equal(t, unattributed, coverage["latest_unattributed"])
	assert.Equal(t, unattributed, coverage["window_unattributed"])
	assert.Equal(t, uint64(2), coverage["untracked"])
	assert.Equal(t, true, coverage["detail_gap"])
}

func TestSocketRetransmissionStartupUnwind(t *testing.T) {
	for name, canceled := range map[string]bool{"attachment failed": false, "attachment canceled": true} {
		t.Run(name, func(t *testing.T) {
			c := New(pidpublish.New())
			c.CollectPIDs, c.CollectTCPOutcomes, c.CollectTCPRetransmissions = true, true, true
			pid, output, retrans := &pidReader{}, &pidTestOutput{}, &retransmissionTestReader{}
			c.open = func() (native.Reader, error) { return pid, nil }
			c.startPIDs = func(int) (pidOutput, error) { return output, nil }
			var outcomeCloses int
			c.openOutcomes = func() (tcpoutcome.Reader, error) {
				return outcomeTestReader{close: func() { outcomeCloses++ }}, nil
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			attachErr := errors.New("required retransmission hook unavailable")
			c.openRetransmissions = func() (tcpretransmit.Reader, error) {
				if canceled {
					cancel()
					return retrans, nil
				}
				return nil, attachErr
			}
			err := c.Run(ctx, func() { t.Fatal("job announced readiness during failed startup") })
			if canceled {
				require.ErrorIs(t, err, context.Canceled)
				assert.Equal(t, 1, retrans.closes)
			} else {
				require.ErrorIs(t, err, attachErr)
				require.ErrorContains(t, err, "attach TCP retransmission probes")
				assert.Zero(t, retrans.closes)
			}
			assert.Equal(t, 1, outcomeCloses)
			assert.Equal(t, 1, pid.closes)
			assert.Equal(t, 1, output.closes)
		})
	}
}

func TestSocketRetransmissionUnrecoverableHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(pidpublish.New())
		c.CollectPIDs, c.CollectTCPOutcomes, c.CollectTCPRetransmissions, c.UpdateEvery = true, true, true, 1
		c.CollectTCPAcceptOverflows = true
		listener := &acceptOverflowTestReader{groups: []tcpaccept.Group{testAcceptOverflowGroup(1)}}
		c.openAcceptOverflows = func() (tcpaccept.Reader, error) { return listener, nil }
		pidReads := make(chan pidRead, 1)
		pid, output, retrans := &pidReader{samples: pidReads}, &pidTestOutput{}, &retransmissionTestReader{}
		c.open = func() (native.Reader, error) { return pid, nil }
		c.startPIDs = func(int) (pidOutput, error) { return output, nil }
		c.openRetransmissions = func() (tcpretransmit.Reader, error) { return retrans, nil }
		c.openOutcomes = func() (tcpoutcome.Reader, error) {
			return outcomeTestReader{
				read: func() (tcpoutcome.Counters, error) { return tcpoutcome.Counters{}, nil },
				recent: func() (*tcpoutcome.View, error) {
					now := time.Now()
					return &tcpoutcome.View{
						From: now.Add(-time.Minute), ScanStart: now, Through: now, Expires: now.Add(time.Minute),
						Rows: []tcpoutcome.Row{{
							Address: netip.MustParseAddr("192.0.2.1"), Port: 443, Outcome: "refused",
							Count: 1, First: now, Last: now,
						}},
					}, nil
				},
				close: func() {},
			}, nil
		}
		job := newTestJob(c, io.Discard)
		handler := methodHandler(job).(funcapi.RawMethodHandler)
		table := func(method string) *funcapi.FunctionResponse {
			return handler.HandleRaw(t.Context(), funcapi.RawMethodRequest{
				Method: method, Permissions: "0x0013",
			})
		}
		run := jobruntime.NewManagedRun(t.Context(), nil)
		require.NoError(t, job.AutoDetectionManaged(t.Context()))
		done := startTestJob(job, run)
		defer func() {
			run.Stop(nil)
			close(pidReads)
			<-done
			job.Cleanup()
			assert.Equal(t, 1, retrans.closes)
		}()
		<-run.StartupDone()
		require.NoError(t, run.StartupErr())
		synctest.Wait()
		job.Tick(1)
		synctest.Wait()
		require.NotNil(t, c.retransmissionView.Load())
		require.Len(t, table("network-connection-failures").RawResponse["data"], 1)
		require.Len(t, table(acceptOverflowMethod).RawResponse["data"], 1)
		retrans.detailErr = tcpretransmit.ErrUnrecoverable
		job.Tick(2)
		synctest.Wait()
		assert.Nil(t, c.retransmissionView.Load())
		require.True(t, job.IsRunning(), "PID read still blocks runner settlement")
		assert.Equal(t, 503, table("network-connection-failures").Status, "shutdown must hide failure rows before the PID reader returns")
		assert.Equal(t, 503, table(acceptOverflowMethod).Status, "shutdown must hide listener rows before the PID reader returns")
		retrans.detailErr = nil
		job.Tick(3)
		synctest.Wait()
		assert.Equal(t, []string{"interval", "counters", "interval"}, retrans.reads)
		assert.Nil(t, c.retransmissionView.Load())
		pidReads <- pidRead{}
		<-done
		require.ErrorIs(t, run.Failure(), tcpretransmit.ErrUnrecoverable)
		assert.True(t, run.Failure().AfterReady())
		assert.False(t, run.Failure().Retryable())
		assert.False(t, job.IsRunning())
		assert.Nil(t, c.retransmissionView.Load())
		assert.Equal(t, 1, pid.closes)
		assert.Equal(t, 1, output.closes)
		assert.Zero(t, retrans.closes, "cleanup owns the reader after running")
	})
}

func TestSocketStopDuringRetransmissionRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(pidpublish.New())
		c.CollectTCPRetransmissions, c.UpdateEvery = true, 1
		reader := &retransmissionTestReader{}
		c.openRetransmissions = func() (tcpretransmit.Reader, error) { return reader, nil }
		var out bytes.Buffer
		job := newTestJob(c, &out)
		run := jobruntime.NewManagedRun(t.Context(), nil)
		require.NoError(t, job.AutoDetectionManaged(t.Context()))
		done := startTestJob(job, run)
		blocked, release := make(chan struct{}), make(chan struct{}, 1)
		defer func() {
			run.Stop(nil)
			close(release)
			<-done
			job.Cleanup()
			assert.Equal(t, 1, reader.closes)
		}()
		<-run.StartupDone()
		require.NoError(t, run.StartupErr())
		synctest.Wait()
		job.Tick(1)
		synctest.Wait()
		require.NotNil(t, c.retransmissionView.Load())
		out.Reset()

		reader.beforeRecent = func(ctx context.Context) {
			close(blocked)
			<-ctx.Done()
			// Simulate a map syscall which cannot return as soon as its caller cancels.
			<-release
		}
		job.Tick(2)
		<-blocked
		run.Stop(nil)
		synctest.Wait()
		assert.Nil(t, c.retransmissionView.Load())
		assert.Zero(t, reader.closes)
		select {
		case <-done:
			t.Fatal("job finished before the in-flight map read returned")
		default:
		}
		release <- struct{}{}
		<-done
		assert.Nil(t, run.Failure())
		assert.Nil(t, c.retransmissionView.Load())
		assert.NotContains(t, out.String(), "SET 'grouped'")
		assert.Equal(t, []string{"interval", "counters", "interval"}, reader.reads)
	})
}

type retransmissionTestReader struct {
	counts                 tcpretransmit.Counters
	countersErr, detailErr error
	groups                 []tcpretransmit.Group
	unattributed           uint64
	prior                  time.Time
	reads                  []string
	closes                 int
	beforeRecent           func(context.Context)
}

func (r *retransmissionTestReader) Recent(ctx context.Context) (tcpretransmit.Interval, error) {
	r.reads = append(r.reads, "interval")
	if r.beforeRecent != nil {
		r.beforeRecent(ctx)
	}
	now := time.Now()
	from := r.prior
	if from.IsZero() {
		from = now.Add(-time.Second)
	}
	if !errors.Is(r.detailErr, tcpretransmit.ErrBeforeSwitch) {
		r.prior = now
	}
	return tcpretransmit.Interval{
		From:         from,
		Through:      now,
		ScanStart:    now,
		ScanEnd:      now,
		Groups:       r.groups,
		Unattributed: r.unattributed,
	}, r.detailErr
}

func (r *retransmissionTestReader) Snapshot() (tcpretransmit.Counters, error) {
	r.reads = append(r.reads, "counters")
	return r.counts, r.countersErr
}

func (r *retransmissionTestReader) Close() { r.closes++ }

func testRetransmissionGroup(count uint64) tcpretransmit.Group {
	return tcpretransmit.Group{
		Key: tcpretransmit.Key{
			CgroupID: 9007199254740993,
			NetNS:    98765,
			Address:  netip.MustParseAddr("fe80::21"),
			Port:     8443,
			Scope:    13,
		},
		Workload: "worker.service",
		Count:    count,
	}
}
