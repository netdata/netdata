// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestConfiguration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg)
	creator, ok := reg.Lookup("socket")
	require.True(t, ok)
	assert.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)
	assert.Equal(t, 10, creator.UpdateEvery)
	assert.True(t, creator.Disabled)
	assert.True(t, creator.FunctionOnly)
	require.NotNil(t, creator.CreateV2)

	methods := creator.SharedFunctions()
	require.Len(t, methods, 1)
	method := methods[0]
	assert.Equal(t, "network-protocols", funcapi.FunctionName("socket", method))
	assert.True(t, method.RequireSameSpace)
	assert.False(t, method.RequireCloud || method.RequireCommercial)
	assert.Equal(t, "top", method.Tags)
	assert.Equal(t, 10, method.TimeoutSeconds)
	assert.EqualValues(t, 1, method.Version)
	assert.True(t, method.RawRequest)
	assert.False(t, method.ManagedInfo)

	c := creator.CreateV2().(*Collector)
	assert.Equal(t, Config{
		UpdateEvery: 10,
	}, c.Configuration())
	collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":10}`), []byte("update_every: 10\n"))
	require.NoError(t, yaml.Unmarshal([]byte("update_every: 3\n"), c))
	collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":3}`), []byte("update_every: 3\n"))

	require.ErrorContains(t, yaml.Unmarshal([]byte("enabled: false\nvnode: remote-node\nupdate_every: 8\n"), c),
		"collects only from the local host")
	assert.Equal(t, Config{
		UpdateEvery: 3,
	}, c.Configuration())
	require.NoError(t, yaml.Unmarshal([]byte("vnode: ''\nupdate_every: 0\n"), c))
	require.ErrorContains(t, c.Init(t.Context()), "update_every must be between 1 and")
}

func TestManagedNetworkProtocols(t *testing.T) {
	// Captured from the shipped buildNetworkProtocolsJSON with the per-counter
	// deltas exercised below and the configured three-second sampling interval.
	shipped, err := os.ReadFile("testdata/network-protocols.json")
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		reg := collectorapi.Registry{}
		Register(reg)
		creator, ok := reg.Lookup("socket")
		require.True(t, ok)
		c := creator.CreateV2().(*Collector)
		require.NoError(t, yaml.Unmarshal([]byte("update_every: 3\n"), c))

		c.open = func() (native.Reader, error) {
			return nil, errors.New("preflight tried to attach socket probes")
		}

		var output bytes.Buffer
		job := newTestJob(c, creator, &output)
		require.NoError(t, job.AutoDetectionManaged(t.Context()))
		handler, ok := creator.MethodHandler(job).(funcapi.RawMethodHandler)
		require.True(t, ok)
		reader := &socketReader{
			results:    make(chan socketRead),
			refreshErr: errors.New("late IPv6 attach failed"),
		}
		acquiring, acquired := make(chan struct{}), make(chan struct{})
		c.open = func() (native.Reader, error) {
			return ebpftest.WaitForAttach[native.Reader](t.Context(), reader, acquiring, acquired)
		}

		run := jobruntime.NewManagedRun(t.Context(), nil)
		done := startTestJob(job, run)
		defer func() {
			run.Stop(nil)
			// A failing assertion may leave the fake syscall in flight.
			select {
			case <-acquired:
			default:
				close(acquired)
			}
			close(reader.results)
			<-done
			job.Cleanup()
		}()

		<-acquiring
		synctest.Wait()
		assert.False(t, job.IsRunning())

		close(acquired)
		<-run.StartupDone()
		require.NoError(t, run.StartupErr())
		require.True(t, job.IsRunning())
		synctest.Wait()
		require.EqualValues(t, 1, reader.reads.Load())

		call := func(info bool) *funcapi.FunctionResponse {
			t.Helper()
			req := funcapi.RawMethodRequest{
				Method: "network-protocols",
				Info:   info,
			}
			if info {
				req.Args = []string{"info"}
			}
			return handler.HandleRaw(t.Context(), req)
		}
		unavailable := map[string]any{"status": 503, "message": "network-protocols: data not yet available"}
		for _, info := range []bool{false, true} {
			response := call(info)
			assert.Equal(t, unavailable, response.RawResponse)
			assert.Zero(t, response.Expiry)
		}

		reader.results <- socketRead{
			Err: errors.New("initial socket map read failed"),
		}
		synctest.Wait()
		assert.Equal(t, unavailable, call(false).RawResponse)

		const interval = 3 * time.Second
		first := native.Snapshot{
			TCPReceived:    100,
			TCPSent:        201,
			TCPErrors:      9,
			TCPClose:       40,
			TCPRetransmits: 40,
			TCPConnectIPv4: 5,
			TCPConnectIPv6: 70,
			TCPAccepted:    100,
			UDPReceived:    100,
			UDPSent:        200,
			UDPErrors:      10,
			UDPAccepted:    20,
		}
		time.Sleep(interval - time.Second)
		synctest.Wait()
		assert.EqualValues(t, 1, reader.reads.Load())
		advance := func(elapsed time.Duration, input socketRead) {
			t.Helper()
			before := reader.reads.Load()
			time.Sleep(elapsed)
			synctest.Wait()
			require.Equal(t, before+1, reader.reads.Load(), "the runner must sample on schedule without Function calls")
			reader.results <- input
			synctest.Wait()
		}

		advance(time.Second, socketRead{
			Snapshot: first,
		})
		baseline := call(false)
		assertFunctionRows(
			t,
			baseline,
			`[["TCP","IPv4+IPv6",0,0,0,0,0,0,0,0,0,0],["UDP","IPv4+IPv6",0,0,0,0,0,0,0,0,0,0]]`,
		)
		assert.Equal(t, baseline, call(true))

		second := native.Snapshot{
			TCPReceived:    102,
			TCPSent:        214,
			TCPErrors:      14,
			TCPClose:       49,
			TCPRetransmits: 51,
			TCPConnectIPv4: 9,
			TCPConnectIPv6: 74,
			TCPAccepted:    119,
			UDPReceived:    101,
			UDPSent:        220,
			UDPErrors:      12,
			UDPAccepted:    28,
		}
		// A failed late attachment must still publish current counters from working probes.
		previousRefreshes := reader.refreshes.Load()
		advance(interval, socketRead{
			Snapshot: second,
		})
		assert.Equal(t, previousRefreshes+1, reader.refreshes.Load())
		assertShippedTable(t, call(false), shipped)
		assertShippedTable(t, call(true), shipped)

		advance(
			interval,
			socketRead{
				Snapshot: native.Snapshot{
					TCPSent: 999,
				},
				Err: errors.New("socket map read failed"),
			},
		)
		for _, info := range []bool{false, true} {
			response := call(info)
			assert.Equal(t, unavailable, response.RawResponse)
			assert.Zero(t, response.Expiry)
		}

		third := native.Snapshot{
			TCPReceived:    4,
			TCPSent:        220,
			TCPErrors:      3,
			TCPClose:       54,
			TCPRetransmits: 52,
			TCPConnectIPv4: 1,
			TCPConnectIPv6: 79,
			TCPAccepted:    122,
			UDPReceived:    106,
			UDPSent:        1,
			UDPErrors:      12,
			UDPAccepted:    30,
		}
		advance(interval, socketRead{
			Snapshot: third,
		})
		assertFunctionRows(
			t,
			call(false),
			`[["TCP","IPv4+IPv6",0,1,0,1,0,1,0,2,0,0],["UDP","IPv4+IPv6",1,0,0,0,0,0,0,0,0,0]]`,
		)

		third.TCPReceived += 2
		advance(interval, socketRead{
			Snapshot: third,
		})
		assertFunctionRows(
			t,
			call(false),
			`[["TCP","IPv4+IPv6",1,0,0,0,0,0,0,1,0,0],["UDP","IPv4+IPv6",0,0,0,0,0,0,0,0,0,0]]`,
		)

		reads := reader.reads.Load()
		job.Tick(15)
		synctest.Wait()
		assert.Equal(t, reads, reader.reads.Load(), "ticks and Function calls must not poll the probes")

		time.Sleep(interval)
		synctest.Wait()
		require.Equal(t, reads+1, reader.reads.Load())
		run.Stop(nil)
		synctest.Wait()
		assert.Zero(t, reader.closes.Load(), "the native reader is still in use")
		reader.results <- socketRead{
			Snapshot: native.Snapshot{
				TCPSent: 999,
			},
		}
		<-done
		assert.Nil(t, run.Failure())
		assert.EqualValues(t, 1, reader.closes.Load())
		assert.Nil(t, c.MetricStore())
		c.Cleanup(t.Context())
		assert.Empty(t, output.String(), "a Function-only job must emit no chart or metric frames")
		assert.Equal(t, unavailable, call(false).RawResponse)
		assert.EqualValues(t, 1, reader.closes.Load())
	})
}

func TestSocketStartupFailure(t *testing.T) {
	for name, cancel := range map[string]bool{"attach fails": false, "canceled during attach": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reg := collectorapi.Registry{}
				Register(reg)
				creator, _ := reg.Lookup("socket")
				c := creator.CreateV2().(*Collector)
				run := jobruntime.NewManagedRun(t.Context(), nil)
				reader := &socketReader{}
				attachErr := errors.New("probe attachment failed")
				c.open = func() (native.Reader, error) {
					if cancel {
						run.Stop(nil)
						return reader, nil
					}
					return nil, attachErr
				}
				job := newTestJob(c, creator, io.Discard)
				require.NoError(t, job.AutoDetectionManaged(t.Context()))
				<-startTestJob(job, run)
				assert.False(t, job.IsRunning())
				assert.Zero(t, reader.reads.Load())

				if cancel {
					assert.Nil(t, run.Failure())
					assert.EqualValues(t, 1, reader.closes.Load())
				} else {
					require.ErrorIs(t, run.StartupErr(), attachErr)
					require.ErrorContains(t, run.StartupErr(), "attach socket probes")
					assert.Zero(t, reader.closes.Load())
				}
				job.Cleanup()
			})
		})
	}
}

type socketRead = ebpftest.ReadResult[native.Snapshot]

type socketReader struct {
	refreshErr error
	refreshes  atomic.Int32
	results    chan socketRead
	reads      atomic.Int32
	closes     atomic.Int32
}

func (r *socketReader) RefreshTargets() error {
	r.refreshes.Add(1)
	return r.refreshErr
}

func (r *socketReader) Read() (native.Snapshot, error) {
	r.reads.Add(1)
	input := <-r.results
	return input.Snapshot, input.Err
}

func (r *socketReader) Close() { r.closes.Add(1) }

func newTestJob(c *Collector, creator collectorapi.Creator, out io.Writer) *jobruntime.JobV2 {
	return jobruntime.NewJobV2(jobruntime.JobV2Config{
		PluginName:   "ebpf-dev",
		Name:         "socket",
		ModuleName:   "socket",
		FullName:     "socket",
		Module:       c,
		Out:          out,
		UpdateEvery:  c.UpdateEvery,
		FunctionOnly: creator.FunctionOnly,
	})
}

func startTestJob(job *jobruntime.JobV2, run *jobruntime.ManagedRun) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		job.StartManaged(run)
	}()
	return done
}

func assertFunctionRows(t *testing.T, response *funcapi.FunctionResponse, rows string) {
	t.Helper()
	assert.Equal(t, 200, response.RawResponse["status"])
	data, err := json.Marshal(response.RawResponse["data"])
	require.NoError(t, err)
	assert.JSONEq(t, rows, string(data))
}

func assertShippedTable(t *testing.T, response *funcapi.FunctionResponse, shipped []byte) {
	t.Helper()
	assert.Equal(t, time.Now().Unix()+3, response.Expiry)
	assert.Equal(t, response.Expiry, response.RawResponse["expires"])

	var want map[string]any
	require.NoError(t, json.Unmarshal(shipped, &want))
	want["expires"] = response.Expiry
	wantJSON, err := json.Marshal(want)
	require.NoError(t, err)
	gotJSON, err := json.Marshal(response.RawResponse)
	require.NoError(t, err)
	assert.JSONEq(t, string(wantJSON), string(gotJSON))
}
