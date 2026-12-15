// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"regexp"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpaccept"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpretransmit"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

const acceptOverflowMethod = "network-tcp-accept-overflows"

func TestSocketAcceptOverflowConfiguration(t *testing.T) {
	tests := map[string]struct {
		input string
		on    bool
		bad   bool
	}{
		"omitted":  {input: `{}`},
		"disabled": {input: `{"collect_tcp_accept_overflows":false}`},
		"enabled":  {input: `{"collect_tcp_accept_overflows":true}`, on: true},
		"null":     {input: `{"collect_tcp_accept_overflows":null}`},
		"string":   {input: `{"collect_tcp_accept_overflows":"true"}`, bad: true},
		"number":   {input: `{"collect_tcp_accept_overflows":1}`, bad: true},
		"object":   {input: `{"collect_tcp_accept_overflows":{}}`, bad: true},
		"array":    {input: `{"collect_tcp_accept_overflows":[true]}`, bad: true},
	}
	for name, tc := range tests {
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
			want := Config{
				UpdateEvery:               defaultUpdateEvery,
				CollectTCPAcceptOverflows: tc.on,
			}
			assert.Equal(t, want, fromYAML.Config)
			assert.Equal(t, want, fromJSON.Config)
		})
	}
	c := New(pidpublish.New())
	require.ErrorContains(t, yaml.Unmarshal([]byte("function_only: true\ncollect_tcp_accept_overflows: true\n"), c),
		"collect_tcp_accept_overflows requires collection; remove function_only: true")
	assert.False(t, c.CollectTCPAcceptOverflows)
	require.NoError(t, yaml.Unmarshal([]byte("function_only: false\ncollect_tcp_accept_overflows: true\n"), c))
	collecttest.TestConfigurationSerialize(t, c,
		[]byte(`{"update_every":10,"collect_tcp_accept_overflows":true}`),
		[]byte("update_every: 10\ncollect_tcp_accept_overflows: true\n"))
}

func TestSocketAcceptOverflowReadFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(pidpublish.New())
		c.CollectTCPOutcomes, c.CollectTCPRetransmissions, c.CollectTCPAcceptOverflows, c.UpdateEvery = true, true, true, 1
		var outcomesErr error
		c.openOutcomes = func() (tcpoutcome.Reader, error) {
			return outcomeTestReader{
				read: func() (tcpoutcome.Counters, error) {
					return tcpoutcome.Counters{
						Started: 5,
					}, outcomesErr
				},
				close: func() {},
			}, nil
		}
		retransmissions := &retransmissionTestReader{
			counts: tcpretransmit.Counters{
				Grouped: 7,
			},
		}
		c.openRetransmissions = func() (tcpretransmit.Reader, error) { return retransmissions, nil }
		reader := &acceptOverflowTestReader{
			counts: tcpaccept.Counters{
				Grouped:      17,
				Unattributed: 4,
				Errors:       2,
			},
			groups:       []tcpaccept.Group{testAcceptOverflowGroup(3)},
			unattributed: 1,
		}
		c.openAcceptOverflows = func() (tcpaccept.Reader, error) { return reader, nil }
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

		clock := 0
		poll := func() string {
			out.Reset()
			time.Sleep(time.Second)
			clock++
			job.Tick(clock)
			synctest.Wait()
			return out.String()
		}
		wire := poll()
		volume := regexp.MustCompile(`(?m)^CHART '([^']+)'.*'events/s' 'inbound TCP connections' 'ebpf.tcp_accept_overflows' 'stacked'`).FindStringSubmatch(wire)
		observationErrors := regexp.MustCompile(`(?m)^CHART '([^']+)'.*'errors/s' 'inbound TCP connections' 'ebpf.tcp_accept_observation_errors'`).FindStringSubmatch(wire)
		require.Len(t, volume, 2, wire)
		require.Len(t, observationErrors, 2, wire)
		assert.Contains(t, wire, "BEGIN '"+volume[1]+"'")
		assert.Contains(t, wire, "BEGIN '"+observationErrors[1]+"'")
		assert.Contains(t, wire, "SET 'grouped' = 17\nSET 'unattributed' = 4\nEND ")
		assert.Contains(t, wire, "SET 'errors' = 2")
		assert.Contains(t, wire, "DIMENSION 'grouped' 'grouped' 'incremental'")
		assert.Contains(t, wire, "DIMENSION 'unattributed' 'unattributed' 'incremental'")
		assert.Contains(t, wire, "DIMENSION 'errors' 'errors' 'incremental'")
		assert.NotContains(t, wire, "store_first")
		assert.Equal(t, []string{"interval", "counters"}, reader.reads)
		firstView := c.acceptOverflowView.Load()
		require.NotNil(t, firstView)
		assert.EqualValues(t, 3, firstView.LatestGrouped)
		assert.EqualValues(t, 1, firstView.LatestUnattributed)
		assert.EqualValues(t, 2, firstView.ObservationErrors)
		collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

		unavailable := errors.New("counters unavailable")
		outcomesErr, retransmissions.countersErr = unavailable, unavailable
		reader.detailErr = tcpaccept.ErrBeforeSwitch
		reader.beforeSnapshot = func() {
			assert.Nil(t, c.acceptOverflowView.Load(), "a failed interval must invalidate the table before the counter read")
		}
		reader.counts.Grouped++
		wire = poll()
		assert.Contains(t, wire, "SET 'grouped' = 18")
		assert.Contains(t, wire, "SET 'success' = 1")
		assert.Nil(t, c.acceptOverflowView.Load())

		reader.beforeSnapshot = nil
		reader.detailErr = nil
		reader.groups = []tcpaccept.Group{testAcceptOverflowGroup(2)}
		reader.unattributed = 0
		reader.counts.Grouped++
		wire = poll()
		assert.Contains(t, wire, "SET 'grouped' = 19")
		view := c.acceptOverflowView.Load()
		require.NotNil(t, view)
		assert.EqualValues(t, 2, view.LatestGrouped)
		assert.EqualValues(t, 5, view.WindowGrouped)
		assert.Equal(t, 2*time.Second, view.Through.Sub(view.LatestFrom))
		assert.False(t, view.DetailGap)

		outcomesErr, retransmissions.countersErr = nil, nil
		reader.detailErr = errors.New("sealed accept overflow bank unavailable")
		reader.counts.Grouped++
		reader.counts.Errors++
		wire = poll()
		assert.Contains(t, wire, "SET 'grouped' = 20")
		assert.Contains(t, wire, "SET 'errors' = 3")
		assert.Contains(t, wire, "SET 'started' = 5")
		assert.Contains(t, wire, "SET 'success' = 1")
		assert.Nil(t, c.acceptOverflowView.Load())

		reader.detailErr = nil
		reader.groups = nil
		reader.unattributed = 2
		reader.counts.Unattributed += 2
		wire = poll()
		assert.Contains(t, wire, "SET 'unattributed' = 6")
		view = c.acceptOverflowView.Load()
		require.NotNil(t, view)
		assert.Empty(t, view.Rows)
		assert.Zero(t, view.WindowGrouped)
		assert.EqualValues(t, 2, view.WindowUnattributed)
		assert.EqualValues(t, 3, view.ObservationErrors)
		assert.True(t, view.DetailGap)

		reader.countersErr = unavailable
		for range 6 {
			wire = poll()
			assert.NotContains(t, wire, "BEGIN '"+volume[1]+"'")
			assert.NotContains(t, wire, "BEGIN '"+observationErrors[1]+"'")
			assert.Contains(t, wire, "SET 'started' = 5")
			assert.Contains(t, wire, "SET 'grouped' = 7")
			assert.Contains(t, wire, "SET 'success' = 1")
			assert.NotContains(t, wire, "obsolete")
			assert.Nil(t, c.acceptOverflowView.Load())
		}

		outcomesErr, retransmissions.countersErr = unavailable, unavailable
		wire = poll()
		assert.NotContains(t, wire, "BEGIN '"+volume[1]+"'")
		assert.NotContains(t, wire, "SET 'started'")
		assert.NotContains(t, wire, "SET 'grouped'")
		assert.Contains(t, wire, "SET 'failed' = 1")
		assert.Equal(t, metrix.CollectStatusFailed, c.MetricStore().Read().CollectMeta().LastAttemptStatus)
		assert.Nil(t, c.acceptOverflowView.Load())
	})
}

func TestSocketAcceptOverflowStartupUnwind(t *testing.T) {
	for name, canceled := range map[string]bool{"attachment failed": false, "attachment canceled": true} {
		t.Run(name, func(t *testing.T) {
			c := New(pidpublish.New())
			c.CollectPIDs, c.CollectTCPOutcomes, c.CollectTCPRetransmissions, c.CollectTCPAcceptOverflows = true, true, true, true
			pid, output, retrans, accept := &pidReader{}, &pidTestOutput{}, &retransmissionTestReader{}, &acceptOverflowTestReader{}
			c.open = func() (native.Reader, error) { return pid, nil }
			c.startPIDs = func(int) (pidOutput, error) { return output, nil }
			var outcomeCloses int
			c.openOutcomes = func() (tcpoutcome.Reader, error) {
				return outcomeTestReader{
					close: func() { outcomeCloses++ },
				}, nil
			}
			c.openRetransmissions = func() (tcpretransmit.Reader, error) { return retrans, nil }
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			attachErr := errors.New("required accept overflow hook unavailable")
			c.openAcceptOverflows = func() (tcpaccept.Reader, error) {
				if canceled {
					cancel()
					return accept, nil
				}
				return nil, attachErr
			}
			job := newTestJob(c, io.Discard)
			run := jobruntime.NewManagedRun(ctx, nil)
			require.NoError(t, job.AutoDetectionManaged(t.Context()))
			<-startTestJob(job, run)
			if canceled {
				require.ErrorIs(t, run.StartupErr(), context.Canceled)
				assert.Nil(t, run.Failure())
				assert.Equal(t, 1, accept.closes)
			} else {
				require.ErrorIs(t, run.StartupErr(), attachErr)
				require.ErrorContains(t, run.StartupErr(), "attach TCP accept overflow probes")
				assert.True(t, run.Failure().Retryable())
				assert.Zero(t, accept.closes)
			}
			job.Cleanup()
			assert.False(t, job.IsRunning())
			assert.Equal(t, 1, outcomeCloses)
			assert.Equal(t, 1, retrans.closes)
			assert.Equal(t, 1, pid.closes)
			assert.Equal(t, 1, output.closes)
		})
	}
}

func TestSocketAcceptOverflowUncertainHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(pidpublish.New())
		c.CollectPIDs, c.CollectTCPRetransmissions, c.CollectTCPAcceptOverflows, c.UpdateEvery = true, true, true, 120
		pidReads := make(chan pidRead, 1)
		pid, output := &pidReader{
			samples: pidReads,
		}, &pidTestOutput{}
		retrans, accept := &retransmissionTestReader{}, &acceptOverflowTestReader{}
		c.open = func() (native.Reader, error) { return pid, nil }
		c.startPIDs = func(int) (pidOutput, error) { return output, nil }
		c.openRetransmissions = func() (tcpretransmit.Reader, error) { return retrans, nil }
		c.openAcceptOverflows = func() (tcpaccept.Reader, error) { return accept, nil }
		var wire bytes.Buffer
		job := newTestJob(c, &wire)
		run := jobruntime.NewManagedRun(t.Context(), nil)
		require.NoError(t, job.AutoDetectionManaged(t.Context()))
		done := startTestJob(job, run)
		defer func() {
			run.Stop(nil)
			close(pidReads)
			<-done
			job.Cleanup()
			assert.Equal(t, 1, accept.closes)
			assert.Equal(t, 1, retrans.closes)
		}()
		<-run.StartupDone()
		require.NoError(t, run.StartupErr())
		synctest.Wait()
		poll := func(number int) {
			time.Sleep(time.Duration(c.UpdateEvery) * time.Second)
			job.Tick(number * c.UpdateEvery)
			synctest.Wait()
		}
		poll(1)
		require.NotNil(t, c.acceptOverflowView.Load())
		require.NotNil(t, c.retransmissionView.Load())

		accept.detailErr = tcpaccept.ErrUncertain
		accept.counts.Grouped = 37
		wire.Reset()
		poll(2)
		assert.Nil(t, c.acceptOverflowView.Load())
		require.NotNil(t, c.retransmissionView.Load())
		assert.Contains(t, wire.String(), "SET 'grouped' = 37")
		assert.Contains(t, wire.String(), "SET 'success' = 1")

		// The native reader only resumes publishing at a known clean boundary.
		accept.detailErr = nil
		accept.groups = []tcpaccept.Group{testAcceptOverflowGroup(2)}
		accept.counts.Grouped += 2
		poll(3)
		require.True(t, job.IsRunning())
		view := c.acceptOverflowView.Load()
		require.NotNil(t, view)
		assert.True(t, view.DetailGap)
		assert.EqualValues(t, 2, view.WindowGrouped)
		assert.NotNil(t, c.retransmissionView.Load())
		assert.Len(t, retrans.reads, 6)
		assert.Zero(t, pid.closes)
		assert.Zero(t, output.closes)

		poll(4)
		view = c.acceptOverflowView.Load()
		require.NotNil(t, view)
		assert.False(t, view.DetailGap)
	})
}

func TestSocketStopDuringAcceptOverflowRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(pidpublish.New())
		c.CollectTCPAcceptOverflows, c.UpdateEvery = true, 1
		reader := &acceptOverflowTestReader{}
		c.openAcceptOverflows = func() (tcpaccept.Reader, error) { return reader, nil }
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
		require.NotNil(t, c.acceptOverflowView.Load())
		out.Reset()

		reader.beforeRecent = func(ctx context.Context) {
			close(blocked)
			<-ctx.Done()
			<-release
		}
		job.Tick(2)
		<-blocked
		run.Stop(nil)
		synctest.Wait()
		assert.Nil(t, c.acceptOverflowView.Load())
		assert.Zero(t, reader.closes)
		select {
		case <-done:
			t.Fatal("job finished before the in-flight map read returned")
		default:
		}
		release <- struct{}{}
		<-done
		assert.Nil(t, run.Failure())
		assert.Nil(t, c.acceptOverflowView.Load())
		assert.NotContains(t, out.String(), "SET 'grouped'")
		assert.Equal(t, []string{"interval", "counters", "interval"}, reader.reads)
	})
}

type acceptOverflowTestReader struct {
	counts                 tcpaccept.Counters
	countersErr, detailErr error
	groups                 []tcpaccept.Group
	unattributed           uint64
	prior                  time.Time
	reads                  []string
	closes                 int
	beforeRecent           func(context.Context)
	beforeSnapshot         func()
}

func (r *acceptOverflowTestReader) Recent(ctx context.Context) (tcpaccept.Interval, error) {
	r.reads = append(r.reads, "interval")
	if r.beforeRecent != nil {
		r.beforeRecent(ctx)
	}
	now := time.Now()
	from := r.prior
	if from.IsZero() {
		from = now.Add(-time.Second)
	}
	if !errors.Is(r.detailErr, tcpaccept.ErrBeforeSwitch) {
		r.prior = now
	}
	return tcpaccept.Interval{
		From:         from,
		Through:      now,
		ScanStart:    now,
		ScanEnd:      now,
		Groups:       r.groups,
		Unattributed: r.unattributed,
	}, r.detailErr
}

func (r *acceptOverflowTestReader) Snapshot() (tcpaccept.Counters, error) {
	if r.beforeSnapshot != nil {
		r.beforeSnapshot()
	}
	r.reads = append(r.reads, "counters")
	return r.counts, r.countersErr
}

func (r *acceptOverflowTestReader) Close() { r.closes++ }

func testAcceptOverflowGroup(count uint64) tcpaccept.Group {
	return tcpaccept.Group{
		Key: tcpaccept.Key{
			NetNS:    98765,
			Listener: 9007199254740995,
		},
		CgroupID: 9007199254740993,
		Workload: "listener.service",
		Address:  netip.MustParseAddr("fe80::21"),
		Scope:    13,
		Port:     8443,
		Count:    count,
	}
}
