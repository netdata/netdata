// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"testing"
	"testing/synctest"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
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
	require.NotNil(t, creator.CreateV2)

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

func TestTCPOutcomeOptInConfiguration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg, pidpublish.New())
	creator, _ := reg.Lookup("socket")
	for _, test := range []struct {
		name, yaml, json string
		enabled          bool
		invalid          bool
	}{
		{name: "omitted", yaml: "collect_pids: true", json: `{"collect_pids":true}`},
		{name: "false", yaml: "collect_tcp_outcomes: false", json: `{"collect_tcp_outcomes":false}`},
		{name: "true", yaml: "collect_tcp_outcomes: true", json: `{"collect_tcp_outcomes":true}`, enabled: true},
		{name: "null", yaml: "collect_tcp_outcomes: null", json: `{"collect_tcp_outcomes":null}`},
		{name: "invalid", yaml: "collect_tcp_outcomes: unknown", json: `{"collect_tcp_outcomes":"unknown"}`, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fromYAML := New(pidpublish.New())
			yamlErr := yaml.Unmarshal([]byte(test.yaml), fromYAML)
			fromJSON := New(pidpublish.New())
			jsonErr := json.Unmarshal([]byte(test.json), fromJSON)
			if test.invalid {
				require.Error(t, yamlErr)
				require.Error(t, jsonErr)
				return
			}
			require.NoError(t, yamlErr)
			require.NoError(t, jsonErr)
			assert.Equal(t, test.enabled, fromYAML.CollectTCPOutcomes)
			assert.Equal(t, test.enabled, fromJSON.CollectTCPOutcomes)
			methods := creator.InstanceFunctions(newTestJob(fromYAML, io.Discard))
			if test.enabled {
				require.Len(t, methods, 1)
				assert.Equal(t, "network-connection-failures", methods[0].FunctionName)
				collecttest.TestConfigurationSerialize(t, fromYAML,
					[]byte(`{"update_every":10,"collect_tcp_outcomes":true}`),
					[]byte("update_every: 10\ncollect_tcp_outcomes: true\n"))
			} else {
				assert.Empty(t, methods)
			}
		})
	}
}

func TestSocketPIDUpdateEveryLimit(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("the wire limit exceeds the platform int range")
	}
	c := New(pidpublish.New())
	require.NoError(t, yaml.Unmarshal([]byte("update_every: 4294967296\n"), c))
	require.ErrorContains(t, c.Init(t.Context()), "4294967295")
	c.UpdateEvery--
	require.NoError(t, c.Init(t.Context()))
}

func TestSocketRequiresEitherOptIn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(pidpublish.New())
		c.open = func() (native.Reader, error) {
			return nil, errors.New("job tried to attach PID probes without opt-in")
		}
		c.openOutcomes = func() (tcpoutcome.Reader, error) {
			return nil, errors.New("job tried to attach TCP outcome probes without opt-in")
		}
		job := newTestJob(c, io.Discard)
		require.NoError(t, job.AutoDetectionManaged(t.Context()))
		run := jobruntime.NewManagedRun(t.Context(), nil)
		<-startTestJob(job, run)
		require.ErrorContains(t, run.StartupErr(), "set collect_pids: true or collect_tcp_outcomes: true")
		assert.False(t, job.IsRunning())
		job.Cleanup()
	})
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
				job := newTestJob(c, io.Discard)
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

func newTestJob(c *Collector, out io.Writer) *jobruntime.JobV2 {
	return jobruntime.NewJobV2(jobruntime.JobV2Config{
		PluginName:  "ebpf-dev",
		Name:        "socket",
		ModuleName:  "socket",
		FullName:    "socket",
		Module:      c,
		Out:         out,
		UpdateEvery: c.UpdateEvery,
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
