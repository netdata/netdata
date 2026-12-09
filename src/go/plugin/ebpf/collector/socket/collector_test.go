// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestConfiguration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg, pidpublish.New())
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
	assert.Equal(t, 10, method.UpdateEvery)
	assert.False(t, method.RawRequest)

	c := creator.CreateV2().(*Collector)
	assert.Equal(t, Config{
		UpdateEvery: 10,
	}, c.Configuration())
	collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":10}`), []byte("update_every: 10\n"))
	require.NoError(t, yaml.Unmarshal([]byte("update_every: 3\ncollect_pids: true\n"), c))
	collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":3,"collect_pids":true}`), []byte("update_every: 3\ncollect_pids: true\n"))

	require.ErrorContains(t, yaml.Unmarshal([]byte("enabled: false\nvnode: remote-node\nupdate_every: 8\n"), c),
		"collects only from the local host")
	assert.Equal(t, Config{
		UpdateEvery: 3, CollectPIDs: true,
	}, c.Configuration())
	require.NoError(t, yaml.Unmarshal([]byte("vnode: ''\nupdate_every: 0\n"), c))
	require.ErrorContains(t, c.Init(t.Context()), "update_every must be between 1 and")
}

func TestSocketPIDUpdateEveryLimit(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("the wire limit exceeds the platform int range")
	}
	c := New(pidpublish.New())
	require.NoError(t, yaml.Unmarshal([]byte("update_every: 4294967296\n"), c))
	require.NoError(t, c.Init(t.Context()))
	c.CollectPIDs = true
	require.ErrorContains(t, c.Init(t.Context()), "4294967295")
	c.UpdateEvery--
	require.NoError(t, c.Init(t.Context()))
}

func TestManagedNetworkProtocols(t *testing.T) {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		c := New(pidpublish.New())
		require.ErrorContains(t, c.Run(t.Context(), func() { t.Fatal("job must not start") }), "requires Linux amd64 or arm64")
		return
	}
	tableFixture, err := os.ReadFile("testdata/network-protocols.json")
	require.NoError(t, err)
	prefix := t.TempDir()
	t.Setenv("NETDATA_HOST_PREFIX", prefix)
	writeTestMIB(t, prefix, 40, 4)

	synctest.Test(t, func(t *testing.T) {
		reg := collectorapi.Registry{}
		Register(reg, pidpublish.New())
		creator, _ := reg.Lookup("socket")
		c := creator.CreateV2().(*Collector)
		c.UpdateEvery = 10
		c.open = func() (native.Reader, error) {
			return nil, errors.New("host-only job tried to attach PID probes")
		}
		var output bytes.Buffer
		job := newTestJob(c, creator, &output)
		require.NoError(t, job.AutoDetectionManaged(t.Context()))
		handler := creator.MethodHandler(job)
		call := func() *funcapi.FunctionResponse {
			return handler.Handle(t.Context(), "network-protocols", nil)
		}
		require.Equal(t, 503, call().Status)
		run := jobruntime.NewManagedRun(t.Context(), nil)
		done := startTestJob(job, run)
		defer func() {
			run.Stop(nil)
			<-done
			job.Cleanup()
		}()
		<-run.StartupDone()
		require.NoError(t, run.StartupErr())
		synctest.Wait()
		assertFunctionRows(t, call(), `[["TCP","IPv4+IPv6",null,null,null,null,4,null,null,null,null,null],["UDP","IPv4+IPv6",null,null,null,null,null,null,null,null,null,null]]`)

		writeTestMIB(t, prefix, 41, 3)
		job.Tick(1)
		synctest.Wait()
		require.EqualValues(t, 4, *c.LatestSample().TCPEstablished, "requests and framework ticks use the cached sample")
		time.Sleep(10 * time.Second)
		synctest.Wait()
		assertProtocolTable(t, call(), tableFixture)

		netdir := filepath.Join(prefix, "proc/1/net")
		require.NoError(t, os.Rename(netdir, netdir+".offline"))
		time.Sleep(10 * time.Second)
		synctest.Wait()
		require.Equal(t, 503, call().Status)
		require.NoError(t, os.Rename(netdir+".offline", netdir))
		time.Sleep(10 * time.Second)
		synctest.Wait()
		require.Equal(t, 200, call().Status)
		run.Stop(nil)
		<-done
		c.Cleanup(t.Context())
		require.Equal(t, 503, call().Status)
		assert.Empty(t, output.String())
	})
}

// Vary each counter by a different known multiple so transposed columns fail.
func writeTestMIB(t *testing.T, prefix string, value, gauge int) {
	t.Helper()
	dir := filepath.Join(prefix, "proc/1/net")
	require.NoError(t, os.MkdirAll(dir, 0755))
	snmp := fmt.Sprintf("Tcp: InSegs OutSegs InErrs ActiveOpens CurrEstab PassiveOpens EstabResets RetransSegs\nTcp: %d %d %d %d %d %d %d %d\nUdp: InDatagrams OutDatagrams InErrors NoPorts\nUdp: %d %d %d %d\n",
		value, 2*value, 3*value, 4*value, gauge, 5*value, 6*value, 7*value, 8*value, 9*value, 10*value, 11*value)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "snmp"), []byte(snmp), 0600))
	const snmp6 = "Udp6InDatagrams 20\nUdp6OutDatagrams 20\nUdp6InErrors 20\nUdp6NoPorts 20\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "snmp6"), []byte(snmp6), 0600))
}

func TestSocketStartupFailure(t *testing.T) {
	for name, cancel := range map[string]bool{"attach fails": false, "canceled during attach": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reg := collectorapi.Registry{}
				Register(reg, pidpublish.New())
				creator, _ := reg.Lookup("socket")
				c := creator.CreateV2().(*Collector)
				c.CollectPIDs = true
				run := jobruntime.NewManagedRun(t.Context(), nil)
				reader := &pidReader{}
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

				if cancel {
					assert.Nil(t, run.Failure())
					assert.EqualValues(t, 1, reader.closes)
				} else {
					require.ErrorIs(t, run.StartupErr(), attachErr)
					require.ErrorContains(t, run.StartupErr(), "attach socket PID probes")
					assert.Zero(t, reader.closes)
				}
				job.Cleanup()
			})
		})
	}
}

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
	assert.Equal(t, 200, response.Status)
	data, err := json.Marshal(response.Data)
	require.NoError(t, err)
	assert.JSONEq(t, rows, string(data))
}

func assertProtocolTable(t *testing.T, response *funcapi.FunctionResponse, fixture []byte) {
	t.Helper()
	got, err := json.Marshal(map[string]any{
		"status":              response.Status,
		"help":                response.Help,
		"data":                response.Data,
		"columns":             response.Columns,
		"default_sort_column": response.DefaultSortColumn,
		"charts":              response.Charts,
		"default_charts":      response.DefaultCharts.Build(),
		"group_by":            response.GroupBy,
	})
	require.NoError(t, err)
	assert.JSONEq(t, string(fixture), string(got))
}
